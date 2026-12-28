package sourcestream

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"time"

	"backend/internal/repo"
)

func programV2Plans(item repo.StreamExecution, candidate bool) ([]ExecutionPlan, error) {
	if !candidate && item.Version.ActivatedAt <= 0 {
		return nil, errInactivePlan
	}
	manifest, err := item.Version.ProgramV2Manifest()
	if err != nil {
		return nil, err
	}
	snapshots, err := item.Version.Sources()
	if err != nil || len(snapshots) != len(manifest.Sources) {
		return nil, repo.ErrInvalidArgument
	}
	byID := map[string]repo.StreamSourceSnapshot{}
	for i, source := range manifest.Sources {
		frozen := snapshots[i]
		if strconv.FormatInt(frozen.SourceID, 10) != source.ID || frozen.Alias != source.Key() || frozen.ConfigRevision <= 0 || !reflect.DeepEqual(frozen.Resources, source.Resources) {
			return nil, repo.ErrInvalidArgument
		}
		byID[source.Key()] = frozen
	}
	var def StreamDefinition
	if decodeStoredProgram([]byte(item.Version.Document), &def) != nil || !def.IsCompleteProgram() || def.ValidateDraft() != nil {
		return nil, repo.ErrInvalidArgument
	}
	plans := make([]ExecutionPlan, 0, len(manifest.Entries))
	for _, entry := range manifest.Entries {
		entry := entry
		ref := ExecutionRef{EntryID: entry.ID, StreamID: item.Stream.ID, VersionID: item.Version.ID}
		if entry.Kind == "source-event" || entry.Kind == "http-request" {
			frozen, ok := byID[entry.SourceKey()]
			if !ok {
				return nil, repo.ErrInvalidArgument
			}
			ref.SourceID, ref.SourceRevision = frozen.SourceID, frozen.ConfigRevision
		}
		plans = append(plans, ExecutionPlan{ExecutionRef: ref, Definition: def, Manifest: &manifest, Entry: &entry, Candidate: candidate})
	}
	return plans, nil
}

// WatchPlans includes staged candidates only to establish protocol readiness.
// Callbacks and schedulers must use Plans, which exposes activated versions only.
func (s *Service) WatchPlans(ctx context.Context) ([]ExecutionPlan, error) {
	plans, err := s.Plans(ctx)
	if err != nil {
		return nil, err
	}
	return s.watchPlansWithActive(ctx, plans)
}

func (s *Service) watchPlansWithActive(ctx context.Context, plans []ExecutionPlan) ([]ExecutionPlan, error) {
	items, err := repo.NewSourceStreamRepo(ctx).PendingProgramV2Executions(ctx)
	if err != nil {
		return nil, err
	}
	for _, item := range items {
		candidate, err := programV2Plans(item, true)
		if err != nil {
			return nil, err
		}
		plans = append(plans, candidate...)
	}
	return plans, nil
}

// Source-backed entries all require actual SUBACK/MonitoredItem/first-read
// confirmation. Probe health or a candidate's existence is never readiness.
func ProgramV2WatchQueries(version repo.StreamVersion) ([]WatchQuery, error) {
	plans, err := programV2Plans(repo.StreamExecution{Stream: repo.Stream{ID: version.StreamID}, Version: version}, true)
	if err != nil {
		return nil, err
	}
	queries := []WatchQuery{}
	for _, plan := range plans {
		if plan.Entry.Kind == "source-event" {
			queries = append(queries, plan.ProgramWatchQuery())
		}
	}
	return queries, nil
}

func (s *Service) ActivateReadyProgramV2(ctx context.Context) error {
	if s.asyncReady == nil || !s.asyncReady() {
		return nil
	}
	r := repo.NewSourceStreamRepo(ctx)
	items, err := r.PendingProgramV2Executions(ctx)
	if err != nil {
		return err
	}
	var firstErr error
	for _, item := range items {
		queries, err := ProgramV2WatchQueries(item.Version)
		if err != nil {
			return err
		}
		ready := true
		for _, query := range queries {
			ready = ready && s.watchState != nil && s.watchState(query) == "ready"
		}
		if !ready {
			continue
		}
		if _, err = r.ActivateStagedProgramV2(ctx, item.Stream.ID, item.Stream.Revision, item.Version.ID); err != nil && !errors.Is(err, repo.ErrConflict) && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (p ExecutionPlan) SourceEventScope() ([]string, int, bool) {
	if p.Entry != nil {
		return p.Entry.ResourceRefs, p.Entry.QoS, p.Entry.Kind == "source-event" && p.SourceID > 0
	}
	return nil, 0, false
}

func (p ExecutionPlan) MatchesSourceInput(sourceID int64, ref string) bool {
	_, _, watched := p.SourceEventScope()
	if !watched || p.Candidate || p.SourceID != sourceID {
		return false
	}

	if p.resourceIndex != nil {
		return p.resourceIndex.matches(ref)
	}
	for _, selected := range p.Entry.ResourceRefs {
		if selected == ref || strings.HasPrefix(ref, "mqtt:") && isMQTTWildcardRef(selected) && mqttFilterMatches(selected[len("mqtt:"):], ref[len("mqtt:"):]) {
			return true
		}
	}
	return false
}

type sourceResourceIndex struct {
	exact       map[string]struct{}
	mqttFilters []string
}

func isMQTTWildcardRef(ref string) bool {
	return strings.HasPrefix(ref, "mqtt:") && strings.ContainsAny(ref, "+#")
}

func newSourceResourceIndex(refs []string) *sourceResourceIndex {
	index := &sourceResourceIndex{exact: make(map[string]struct{}, len(refs))}
	for _, ref := range refs {
		index.exact[ref] = struct{}{}
		if isMQTTWildcardRef(ref) {
			index.mqttFilters = append(index.mqttFilters, ref[len("mqtt:"):])
		}
	}
	return index
}

func (index *sourceResourceIndex) matches(ref string) bool {
	if _, ok := index.exact[ref]; ok {
		return true
	}
	if topic, ok := strings.CutPrefix(ref, "mqtt:"); ok {
		for _, filter := range index.mqttFilters {
			if mqttFilterMatches(filter, topic) {
				return true
			}
		}
	}
	return false
}

// Preserve lookup indexes and window timestamps for immutable entries.
func (s *Service) indexActiveSourcePlans(plans []ExecutionPlan) {
	s.sourceIndexMu.Lock()
	defer s.sourceIndexMu.Unlock()
	var active map[ExecutionRef]*sourceResourceIndex
	var subscribers map[ExecutionRef]*pointMQTTSubscription
	counts := make(map[int64]int)
	for i := range plans {
		p := &plans[i]
		counts[p.SourceID]++
		if p.pointMQTT != nil {
			if subscribers == nil {
				subscribers = make(map[ExecutionRef]*pointMQTTSubscription)
			}
			if old := s.pointSubscribers[p.ExecutionRef]; old != nil && old.version == p.pointMQTT.version &&
				(p.pointMQTT.pin == nil || old.pin != nil && *old.pin == *p.pointMQTT.pin) {
				p.pointMQTT = old
			}
			subscribers[p.ExecutionRef] = p.pointMQTT
		}
		refs, _, watched := p.SourceEventScope()
		const minIndexedRefs = 16
		if !watched || (len(refs) < minIndexedRefs && p.pointMQTT == nil) {
			continue
		}
		if active == nil {
			active = make(map[ExecutionRef]*sourceResourceIndex)
		}
		index := s.sourceIndexes[p.ExecutionRef]
		if index == nil || p.pointMQTT != nil && p.pointMQTT != s.pointSubscribers[p.ExecutionRef] {
			index = newSourceResourceIndex(refs)
		}
		p.resourceIndex = index
		if sub := p.pointMQTT; sub != nil && sub.resources == nil {
			// The reader, durable writer and publisher validate against the
			// same immutable point list. Build its index only on activation.
			sub.resources = index
		}
		active[p.ExecutionRef] = index
	}
	for ref, sub := range subscribers {
		sub.sole.Store(counts[ref.SourceID] == 1)
	}
	s.sourceIndexes = active
	s.pointSubscribers = subscribers
}

func (s *Service) loadProgramV2Plan(ctx context.Context, stream repo.Stream, version repo.StreamVersion, ref ExecutionRef) (StreamDefinition, error) {
	if stream.Status != "enabled" || version.ActivatedAt <= 0 {
		return StreamDefinition{}, errInactivePlan
	}
	if err := repo.NewSourceStreamRepo(ctx).ValidateProgramVersionSources(ctx, version); err != nil {
		if errors.Is(err, repo.ErrStreamDependencyDeleted) {
			stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			stopErr := repo.NewSourceStreamRepo(stopCtx).FailProgramV2DependencyDeleted(stopCtx, stream.ID, version.ID, "", "", "", 0)
			cancel()
			return StreamDefinition{}, errors.Join(err, stopErr)
		}
		return StreamDefinition{}, errInactivePlan
	}
	return resolveFrozenProgramV2Plan(stream, version, ref)
}

func resolveFrozenProgramV2Plan(stream repo.Stream, version repo.StreamVersion, ref ExecutionRef) (StreamDefinition, error) {
	plans, err := programV2Plans(repo.StreamExecution{Stream: stream, Version: version}, false)
	if err != nil {
		return StreamDefinition{}, err
	}
	for _, plan := range plans {
		if plan.EntryID == ref.EntryID {
			if plan.SourceID != ref.SourceID || plan.SourceRevision != ref.SourceRevision {
				return StreamDefinition{}, repo.ErrInvalidArgument
			}
			return plan.Definition, nil
		}
	}
	return StreamDefinition{}, repo.ErrInvalidArgument
}
