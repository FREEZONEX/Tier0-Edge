package lineage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"time"

	"backend/internal/openlineage"
	"backend/internal/repo"

	"gorm.io/gorm"
)

const (
	// DeliveryEventType is consumed only by the lineage outbox worker.
	DeliveryEventType = "datacatalog.openlineage.deliver"
	aggregateType     = "openlineage-job"
	// A declaration whose delivery was abandoned is retried after this pause.
	deadRetryAfter = time.Hour
	// Lock key of the synchronization pass shared by all backend replicas.
	reconcileLockKey = "datacatalog.openlineage.reconcile"
)

// deliveryPayload is self-contained: the handler sends exactly what was
// planned, so a retry never mixes two versions of a declaration.
type deliveryPayload struct {
	Scope       string                 `json:"scope"`
	Job         string                 `json:"job"`
	Fingerprint string                 `json:"fingerprint"`
	RunID       string                 `json:"runId"`
	Removed     bool                   `json:"removed,omitempty"`
	Events      []openlineage.RunEvent `json:"events"`
}

// Reconcile compares the deployed definitions with what the target was last
// told and enqueues a declaration for every job that changed or disappeared.
// full resends every job.
func (s *Service) Reconcile(ctx context.Context, full bool) (Summary, error) {
	settings, err := loadSettings(ctx, ctx)
	if err != nil {
		return Summary{}, err
	}
	if !settings.Enabled {
		return Summary{}, nil
	}
	plan, planErr := s.plan(ctx, settings)
	summary := Summary{Full: full}
	err = repo.GetCommonConn(ctx).WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var acquired bool
		if err := tx.Raw("SELECT pg_try_advisory_xact_lock(hashtextextended(?, 0))", reconcileLockKey).Scan(&acquired).Error; err != nil {
			return err
		}
		if !acquired {
			return ErrBusy
		}
		// Settings may have changed while the plan was built.
		current, err := loadSettings(ctx, tx)
		if err != nil {
			return err
		}
		if !current.Enabled || current.Scope() != settings.Scope() {
			return nil
		}
		value, err := loadState(ctx, tx)
		if err != nil {
			return err
		}
		value.LastRunAt = s.now().UnixMilli()
		if planErr != nil {
			value.LastError = planErr.Error()
			return saveState(ctx, tx, value)
		}
		scope := settings.Scope()
		if value.Scope != scope || full || value.Epoch == "" {
			value = state{Scope: scope, Epoch: nextEpoch(value.Epoch, s.now()), Jobs: map[string]jobState{}, LastRunAt: value.LastRunAt}
		}
		dead, err := s.deadEvents(ctx, tx, value)
		if err != nil {
			return err
		}
		events := make([]repo.OutboxEvent, 0)
		seen := make(map[string]bool, len(plan))
		for _, job := range plan {
			seen[job.Name] = true
			fingerprint := openlineage.Fingerprint(scope, job)
			previous, known := value.Jobs[job.Name]
			retry := known && !previous.Removed && previous.Fingerprint == fingerprint && dead[previous.EventID]
			if known && !previous.Removed && previous.Fingerprint == fingerprint && !retry {
				continue
			}
			generation := 0
			if known && previous.Fingerprint == fingerprint {
				generation = previous.Generation + 1
			}
			event, err := s.declaration(settings, scope, value.Epoch, job, fingerprint, generation, false)
			if err != nil {
				return err
			}
			events = append(events, event)
			value.Jobs[job.Name] = jobState{Fingerprint: fingerprint, EventID: event.EventID, JobType: job.JobType,
				Processing: job.ProcessingType, Generation: generation}
			if retry {
				summary.Retried++
			} else {
				summary.Enqueued++
			}
		}
		names := make([]string, 0, len(value.Jobs))
		for name := range value.Jobs {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			previous := value.Jobs[name]
			if seen[name] || (previous.Removed && !dead[previous.EventID]) {
				continue
			}
			job := openlineage.JobSpec{Name: name, JobType: previous.JobType, ProcessingType: previous.Processing}
			fingerprint := openlineage.Fingerprint(scope, job)
			generation := 0
			if previous.Removed && previous.Fingerprint == fingerprint {
				generation = previous.Generation + 1
			}
			event, err := s.declaration(settings, scope, value.Epoch, job, fingerprint, generation, true)
			if err != nil {
				return err
			}
			events = append(events, event)
			previous.Fingerprint, previous.EventID, previous.Generation, previous.Removed = fingerprint, event.EventID, generation, true
			value.Jobs[name] = previous
			summary.Removed++
		}
		summary.Jobs = len(plan)
		value.LastSummary = summary
		value.LastError = ""
		if len(events) > 0 {
			if err := repo.NewOutboxRepo(tx).EnqueueOutboxBatch(ctx, events); err != nil {
				return err
			}
		}
		return saveState(ctx, tx, value)
	})
	if err != nil {
		return Summary{}, err
	}
	if planErr != nil {
		return Summary{}, planErr
	}
	return summary, nil
}

func (s *Service) declaration(settings Settings, scope, epoch string, job openlineage.JobSpec, fingerprint string, generation int, removed bool) (repo.OutboxEvent, error) {
	runID := openlineage.RunID(scope, job.Name, fingerprint)
	payload := deliveryPayload{Scope: scope, Job: job.Name, Fingerprint: fingerprint, RunID: runID, Removed: removed,
		Events: openlineage.Events(job, openlineage.BuildOptions{JobNamespace: settings.JobNamespace, Profile: settings.Profile,
			RunID: runID, EventTime: s.now(), EngineName: s.engineName, EngineVersion: s.engineVersion})}
	raw, err := json.Marshal(payload)
	if err != nil {
		return repo.OutboxEvent{}, err
	}
	return repo.OutboxEvent{
		EventID:       fmt.Sprintf("ol:%s:%s:%d", runID, epoch, generation),
		EventType:     DeliveryEventType,
		AggregateType: aggregateType,
		AggregateID:   aggregateID(job.Name),
		Payload:       raw,
	}, nil
}

// nextEpoch increases strictly, even for two resets within one millisecond.
func nextEpoch(previous string, now time.Time) string {
	next := now.UnixMilli()
	if last, err := strconv.ParseInt(previous, 36, 64); err == nil && last >= next {
		next = last + 1
	}
	return strconv.FormatInt(next, 36)
}

// aggregateID fits job names into the outbox column without losing identity.
func aggregateID(job string) string {
	if len(job) <= 128 {
		return job
	}
	sum := sha256.Sum256([]byte(job))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// deadEvents lists abandoned deliveries old enough to try again.
func (s *Service) deadEvents(ctx context.Context, tx *gorm.DB, value state) (map[string]bool, error) {
	ids := make([]string, 0, len(value.Jobs))
	for _, job := range value.Jobs {
		ids = append(ids, job.EventID)
	}
	statuses, err := repo.NewOutboxRepo(tx).EventStatuses(ctx, ids)
	if err != nil {
		return nil, err
	}
	dead := map[string]bool{}
	cutoff := s.now().Add(-deadRetryAfter)
	for id, status := range statuses {
		if status.Status == "dead" && status.UpdatedTime.Before(cutoff) {
			dead[id] = true
		}
	}
	return dead, nil
}
