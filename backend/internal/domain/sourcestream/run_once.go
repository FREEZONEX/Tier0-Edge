package sourcestream

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"backend/internal/contextx"
	"backend/internal/repo"
)

// Only the Stream execution action may start an automatic entry on demand.
// Published Request/API contracts keep their original input and entry rules.
func (s *Service) RunEntry(ctx context.Context, id, versionID int64, entryID, key string, input any, timeoutMs int) (map[string]any, error) {
	if entryID == "" {
		return s.InvokeEntry(ctx, id, versionID, entryID, key, input, timeoutMs)
	}
	subject, ok := contextx.SubjectFrom(ctx)
	if !ok || !contextx.HasResource(subject, "uns.write") || repo.StreamHidden(ctx, id) {
		return nil, ErrForbidden
	}
	r := repo.NewSourceStreamRepo(ctx)
	stream, err := r.Stream(ctx, id)
	if err != nil {
		return nil, err
	}
	if stream.ActiveVersion != versionID || stream.Status != "enabled" {
		return nil, repo.ErrConflict
	}
	version, err := r.Version(ctx, id, versionID)
	if err != nil {
		return nil, err
	}
	manifest, err := version.ProgramV2Manifest()
	if err != nil {
		return nil, err
	}
	for _, entry := range manifest.Entries {
		if entry.ID == entryID && entry.Kind == "request" {
			return s.InvokeEntry(ctx, id, versionID, entryID, key, input, timeoutMs)
		}
	}
	if !contextx.HasResource(subject, "uns.stream.execute") {
		return nil, ErrForbidden
	}
	if strings.TrimSpace(key) == "" || len(key) > 128 || timeoutMs < 100 || timeoutMs > 30000 {
		return nil, repo.ErrInvalidArgument
	}
	if input != nil {
		payload, ok := input.(map[string]any)
		if !ok || len(payload) > 0 {
			return nil, invalid("input", "unsupportedField")
		}
	}
	view, err := s.programV2View(ctx, stream)
	if err != nil {
		return nil, err
	}
	if view["executionState"] != "ready" {
		return nil, repo.ErrConflict
	}
	plans, err := s.Plans(ctx)
	if err != nil {
		return nil, err
	}
	for _, plan := range plans {
		if plan.StreamID != id || plan.VersionID != versionID || plan.EntryID != entryID || plan.Entry == nil {
			continue
		}
		if plan.Entry.Kind != "interval" && plan.Entry.Kind != "source-event" {
			break
		}
		var source SourceDefinition
		var credential Credential
		if plan.Entry.Kind == "source-event" {
			def, cred, snapshot, err := s.connectionSnapshot(ctx, plan.SourceID, nil)
			if err != nil {
				return nil, err
			}
			if snapshot.ConfigRevision != plan.SourceRevision {
				return nil, repo.ErrConflict
			}
			if !plan.isPollingSource(def) {
				break
			}
			source, err = plan.programWatchSource(def)
			if err != nil {
				return nil, err
			}
			credential = cred
		}
		principal := ""
		if task := subject.FleetTask; task != nil {
			principal = fmt.Sprintf("%q:%q", task.NodeID, task.GrantID)
		}
		digest := sha256.Sum256([]byte(fmt.Sprintf("stream-once:%d:%d:%s:%d:%d:%q:%q", subject.UserID, subject.APIKeyID, principal, id, versionID, entryID, key)))
		identity := hex.EncodeToString(digest[:])
		jobs := repo.NewAsyncJobRepo(ctx)
		job, claimed, err := jobs.ClaimStreamRound(ctx, identity, subject.UserID)
		if err != nil {
			return nil, err
		}
		if !claimed {
			if job.Status == repo.AsyncJobStatusSucceeded {
				var result map[string]any
				if err = json.Unmarshal(job.ResultJSON, &result); err != nil {
					return nil, err
				}
				return result, nil
			}
			if job.Status == repo.AsyncJobStatusFailed {
				return nil, ErrExecutionFailed
			}
			return nil, ErrUnknownResult
		}
		op, cancel := context.WithTimeout(ctx, time.Duration(timeoutMs)*time.Millisecond)
		defer cancel()
		result, err := s.executeRound(op, plan, identity, source, credential)
		finish, stop := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer stop()
		if err != nil {
			if saveErr := jobs.MarkAsyncJobFailed(finish, identity, "SourceStream.executionFailed", nil); saveErr != nil {
				return nil, saveErr
			}
			return nil, err
		}
		return result, jobs.MarkAsyncJobSucceeded(finish, identity, result)
	}
	return nil, invalid("entryId", "unsupported")
}

func (p ExecutionPlan) isPollingSource(source SourceDefinition) bool {
	if p.Entry == nil || p.Entry.Kind != "source-event" || source.ConnectionRole() != ClientRole {
		return false
	}
	if source.Protocol == OPCUA {
		acquisition := p.programSourceBinding().Acquisition
		method := string(acquisition["method"])
		return method == `"poll"` || method == "" && len(acquisition["discovery"]) > 0
	}
	return source.SupportsPollingRound()
}

func (source SourceDefinition) SupportsPollingRound() bool {
	if source.ConnectionRole() != ClientRole {
		return false
	}
	switch source.Protocol {
	case ModbusTCP, S7, KNXnet, BACnet, SNMP:
		return true
	case OPCUA:
		return source.WatchMethod == "poll" || source.WatchMethod == "" && source.WatchDiscovery != nil
	default:
		return source.usesIndustrialDriver()
	}
}

func (s *Service) executeRound(ctx context.Context, p ExecutionPlan, identity string, source SourceDefinition, credential Credential) (map[string]any, error) {
	if s.programSink == nil {
		return nil, ErrUnavailable
	}
	now := time.Now().UnixMilli()
	result := map[string]any{"entryId": p.EntryID}
	if p.Entry.Kind == "interval" {
		task, _, err := s.prepareProgramV2Task(ctx, identity, p.ExecutionRef, map[string]any{"timestamp": now}, now, "interval", 0, true, nil)
		if err != nil {
			return nil, err
		}
		if _, err = s.commitProgramV2Task(ctx, task, nil, s.programSink, false); err != nil {
			return nil, err
		}
		result["runId"] = task.ID
		return result, nil
	}
	runtime, ok := s.runtime.(interface {
		PollOnce(context.Context, int64, RuntimeSource, Credential, func(SourceInput) error) error
	})
	if !ok {
		return nil, ErrUnavailable
	}
	ctx = context.WithValue(ctx, watchConfigRevisionKey{}, p.SourceRevision)
	refs := []ExecutionRef{p.ExecutionRef}
	ctx, stop := recordOPCUAWatch(ctx, p.SourceID, p.SourceRevision, source, refs)
	defer stop()
	count := 0
	window := make([]RawInput, 0, MaxRawSampleWindowSize)
	flush := func() error {
		if len(window) > 0 && !s.ProcessRawSampleWindow(ctx, window, s.programSink) {
			for _, raw := range window {
				if err := s.ProcessRaw(ctx, raw, s.programSink); err != nil {
					return err
				}
			}
		}
		clear(window)
		window = window[:0]
		return nil
	}
	var processingErr error
	output := p.NewPointOutput()
	err := runtime.PollOnce(ctx, p.SourceID, source, credential, func(input SourceInput) error {
		if !p.MatchesSourceInput(p.SourceID, input.ResourceRef) {
			return repo.ErrInvalidArgument
		}
		// Run once is a snapshot. Decode the same engineering values without
		// consuming or changing the continuous watch's baseline or windows.
		events := []SourceInput{input}
		if output != nil {
			events = output.process(input, time.UnixMilli(input.ReceivedAt), true)
		}
		for _, event := range events {
			window = append(window, RawInput{MessageID: fmt.Sprintf("%s-%d", identity, count), SourceID: p.SourceID, Input: event, Trigger: SourceTrigger, Plans: refs})
			count++
			if len(window) == cap(window) {
				if processingErr = flush(); processingErr != nil {
					return processingErr
				}
			}
		}
		return processingErr
	})
	if err != nil {
		if processingErr == nil && !errors.Is(err, context.Canceled) {
			writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			defer cancel()
			if recordErr := repo.NewSourceStreamRepo(writeCtx).RecordAcquisitionFailure(writeCtx, []int64{p.StreamID}, []int64{p.VersionID}, acquisitionFailureReason(err), time.Now()); recordErr != nil {
				return nil, errors.Join(err, recordErr)
			}
		}
		return nil, err
	}
	if err := flush(); err != nil {
		return nil, err
	}
	result["inputs"] = count
	return result, nil
}
