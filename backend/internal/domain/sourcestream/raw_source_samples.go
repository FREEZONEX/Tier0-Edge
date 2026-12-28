package sourcestream

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"time"

	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
	"backend/internal/streamexec"
)

type rawSourceSampleKey struct{}

const RawSampleWindowSize = 16

// A proven pure Sample workload may pull more envelopes when RAW is backlogged.
const MaxRawSampleWindowSize = repo.MaxProgramSourceSampleBatch

var errRawSampleProbe = errors.New("RAW requires normal execution")

// Only a Stream's single entry in this RAW can defer its commit. Multiple
// entries of one Stream may depend on checkpoint or earlier writes and stay
// in execution order. The RAW is still waiting for this batch when we commit.
type rawSourceSamples struct {
	eligible     map[int64]bool
	probeOnly    bool
	probeLane    int
	batchCapture *rawProbeBatchCapture
	mu           sync.Mutex
	commits      []unsmeta.SourceSampleCommit
}

func collectRawSourceSamples(ctx context.Context, raw RawInput, probeOnly bool) (context.Context, *rawSourceSamples) {
	minimum := 2
	if probeOnly {
		minimum = 1
	}
	if raw.SourceID <= 0 || raw.Trigger != "" && raw.Trigger != SourceTrigger || len(raw.Plans) < minimum || len(raw.Plans) > 16 {
		return ctx, nil
	}
	eligible := make(map[int64]bool, len(raw.Plans))
	for _, ref := range raw.Plans {
		_, exists := eligible[ref.StreamID]
		eligible[ref.StreamID] = !exists
	}
	group := &rawSourceSamples{eligible: eligible, probeOnly: probeOnly}
	return context.WithValue(ctx, rawSourceSampleKey{}, group), group
}

// ProcessRawSampleWindow combines consecutive envelopes of the same frozen
// Source plans. The probe accepts pure Sample outputs or local single-row creates. Any other work
// returns the whole window to the worker for normal ordered processing.
func (s *Service) ProcessRawSampleWindow(ctx context.Context, raws []RawInput, sink StreamSink) bool {
	commit := s.PrepareRawSampleWindow(ctx, raws, sink)
	return commit != nil && commit(ctx)
}

// PrepareRawSampleWindow computes and validates a window without committing
// output or dispatching host operations. The caller commits windows in order.
func (s *Service) PrepareRawSampleWindow(ctx context.Context, raws []RawInput, sink StreamSink) func(context.Context) bool {
	if len(raws) < 2 || len(raws) > MaxRawSampleWindowSize || s.rawSampleProbeCachedUnsupported(raws) {
		return nil
	}
	first := raws[0]
	size := len(first.Plans)
	if size == 0 || size*len(raws) > repo.MaxProgramSourceSampleBatch {
		return nil
	}
	// Bound speculative execution separately from the durable transaction.
	// A slow fsync must not spend the probe budget and cancel a commit that
	// PostgreSQL may already have persisted. The caller's operation/expiry
	// deadline still bounds commit and after-commit notification handling.
	probeCtx, cancelProbe := context.WithTimeout(ctx, 3*time.Second)
	defer cancelProbe()
	type probe struct {
		ctx        context.Context
		samples    *rawSourceSamples
		candidates map[ExecutionRef]rawSourcePreparation
	}
	probes := make([]probe, len(raws))
	inputs := make([]repo.ProgramSourceInput, 0, size*len(raws))
	refs := make([]ExecutionRef, 0, cap(inputs))
	seen := make(map[string]bool, len(raws))
	for i, raw := range raws {
		if deadline := repo.StreamRawExpiry(raw.MessageID); deadline > 0 && time.Now().UnixMilli() >= deadline {
			return nil // Normal delivery acknowledges this expired input.
		}
		if seen[raw.MessageID] || raw.SourceID != first.SourceID ||
			!slices.Equal(raw.Plans, first.Plans) ||
			validateRaw(raw, sink) != nil {
			return nil
		}
		seen[raw.MessageID] = true
		runCtx, group := collectRawSourceSamples(probeCtx, raw, true)
		if group == nil {
			return nil
		}
		invocations, candidates := group.inputs(raw)
		if len(invocations) != size {
			return nil
		}
		inputs = append(inputs, invocations...)
		refs = append(refs, raw.Plans...)
		probes[i] = probe{ctx: runCtx, samples: group, candidates: candidates}
	}
	started := time.Now()
	prepared, err := repo.NewSourceStreamRepo(probeCtx).PrepareProgramSourceInputs(probeCtx, inputs)
	streamexec.ObservePhase(ctx, "sample-prepare", started, len(inputs))
	if err != nil {
		return nil
	}
	plans := make(map[ExecutionRef]*rawSourceFrozenPlan, size)
	alreadyCommitted := 0
	for i, raw := range raws {
		candidates := mapPreparedSourceInputs(raw.MessageID, probes[i].candidates, prepared)
		if len(candidates) != size {
			return nil
		}
		for ref, candidate := range candidates {
			if candidate.stored.Err != nil {
				// A failed preparation is not a committed input: retry the window.
				return nil
			}
			if candidate.stored.Committed {
				alreadyCommitted++
				continue
			}
			plan := plans[ref]
			if plan == nil {
				var err error
				plan, err = prepareRawSourceFrozenPlan(candidate.stored.Execution, ref)
				if err != nil {
					return nil
				}
				plans[ref] = plan
			}
			if !rawSamplePlanProbeSupported(plan) {
				s.markRawSampleProbeUnsupported(ref)
				return nil
			}
			candidate.plan = plan
			candidates[ref] = candidate
		}
	}
	run := func(i int) error {
		p := probes[i/size]
		return s.processRawRef(p.ctx, raws[i/size], sink, p.samples, p.candidates, refs[i])
	}
	slots := s.rawExecutionSlots()
	if size == 1 && slots > 1 {
		// A probe cannot dispatch a host call. Keep results by input index
		// and commit them in order only if the entire window is pure.
		lanes := min(slots, len(raws))
		failures := make([]error, len(raws))
		batchExecutor, canBatch := s.executor.(pureBatchExecutor)
		groups := make([]*rawSourceSamples, len(probes))
		for i := range probes {
			groups[i] = probes[i].samples
		}
		var executions sync.WaitGroup
		for lane := range lanes {
			executions.Go(func() {
				for i := lane; i < len(raws); {
					if probeCtx.Err() != nil {
						failures[i] = probeCtx.Err()
						return
					}
					probes[i].samples.probeLane = lane + 1
					if !canBatch {
						failures[i] = run(i)
						i += lanes
						continue
					}
					indexes := make([]int, 0, streamexec.MaxPureProgramBatch)
					for i < len(raws) && len(indexes) < streamexec.MaxPureProgramBatch {
						probes[i].samples.probeLane = lane + 1
						indexes = append(indexes, i)
						i += lanes
					}
					executeRawProbeBatch(probeCtx, batchExecutor, indexes, groups, run, failures)
				}
			})
		}
		executions.Wait()
		if errors.Join(failures...) != nil {
			return nil
		}
	} else if err := dispatchRawStreamRefs(probeCtx, refs, slots, run); err != nil {
		return nil
	}
	var commits []unsmeta.SourceSampleCommit
	for _, p := range probes {
		commits = append(commits, p.samples.commits...)
	}
	if len(commits) == 0 {
		// A window may only acknowledge everything when every input was already
		// committed by an earlier delivery. Producing nothing is a failure, never
		// an implicit acknowledgement: otherwise the window is acked and lost.
		if alreadyCommitted != len(refs) {
			return nil
		}
		return func(context.Context) bool { return true }
	}
	if len(commits) == 1 {
		return nil
	}
	commit, err := unsmeta.PrepareSourceSampleCommit(commits)
	if err != nil {
		return nil
	}
	return func(commitCtx context.Context) bool {
		started := time.Now()
		ok := commit(commitCtx) == nil
		streamexec.ObservePhase(commitCtx, "sample-batch-commit", started, len(commits))
		return ok
	}
}

func (g *rawSourceSamples) stage(commit unsmeta.SourceSampleCommit) bool {
	batch := commit.Batch
	if !g.eligible[batch.StreamID] || batch.Checkpoint != nil {
		return false
	}
	for _, write := range batch.Writes {
		if g.probeOnly && len(g.eligible) == 1 && len(batch.Writes) == 1 && write.IsRecordCreate() {
			continue
		}
		if write.TopicID != "" || write.CloudTarget != nil || write.Value.Sample == nil {
			return false
		}
		// The collector emits a Record upsert alongside its Sample. Preserve
		// conditional writes and other modes on the ordered path.
		if write.Value.Record != nil && (write.Mode != "upsert" || write.ExpectedRevision != nil) {
			return false
		}
	}
	g.mu.Lock()
	g.commits = append(g.commits, commit)
	g.mu.Unlock()
	return true
}

func (g *rawSourceSamples) flush(ctx context.Context, service *Service) error {
	if g == nil || len(g.commits) == 0 {
		return nil
	}
	if len(g.commits) > 1 {
		if err := unsmeta.CommitSourceSamples(ctx, g.commits); err == nil {
			return nil
		}
	}
	// An invalid sibling must not withhold valid sample writes. Receipts also
	// cover fallback after a lost response to an already-committed batch.
	var failures []error
	for _, commit := range g.commits {
		committed, err := unsmeta.CommitSourceProgram(ctx, commit.Batch, commit.Fingerprint, commit.Guard)
		service.observeSourceProgramCommit(commit.Claim.Run, commit.Batch, committed, err)
		if errors.Is(err, repo.ErrProgramSourceAdmitted) {
			// The next RAW delivery follows the already-admitted frozen path.
			err = ErrUnavailable
		}
		if errors.Is(err, repo.ErrStreamDependencyDeleted) {
			stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			err = errors.Join(err, repo.NewSourceStreamRepo(stopCtx).FailProgramV2DependencyDeleted(stopCtx,
				commit.Claim.Run.StreamID, commit.Claim.Run.VersionID, "", "", "", 0))
			cancel()
		}
		if err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

type rawSourcePreparation struct {
	input       json.RawMessage
	fingerprint string
	stored      repo.ProgramSourcePreparation
	plan        *rawSourceFrozenPlan
}

type rawSourceFrozenPlan struct {
	recordProgram *opcuaRecordProgram
	tagCreate     string
	definition    StreamDefinition
	manifest      streamexec.ProgramManifest
	bindings      []repo.ProgramUNSBinding
}

func prepareRawSourceFrozenPlan(execution repo.StreamExecution, ref ExecutionRef) (*rawSourceFrozenPlan, error) {
	version := execution.Version
	definition, err := resolveFrozenProgramV2Plan(execution.Stream, version, ref)
	if err != nil {
		return nil, err
	}
	manifest, err := version.ProgramV2Manifest()
	if err != nil {
		return nil, err
	}
	bindings, err := version.ProgramV2Bindings()
	if err != nil {
		return nil, err
	}
	return &rawSourceFrozenPlan{tagCreate: tagCreateCollection(definition, manifest), recordProgram: compileOPCUARecordProgram(definition, manifest), definition: definition, manifest: manifest, bindings: bindings}, nil
}

func rawSourcePlan(ctx context.Context, version repo.StreamVersion) *rawSourceFrozenPlan {
	if prepared, ok := ctx.Value(rawSourcePreparationKey{}).(rawSourcePreparation); ok &&
		prepared.stored.Execution.Version.ID == version.ID && prepared.stored.Execution.Version.StreamID == version.StreamID {
		return prepared.plan
	}
	return nil
}

type rawSourcePreparationKey struct{}

func (g *rawSourceSamples) prepare(ctx context.Context, raw RawInput) map[ExecutionRef]rawSourcePreparation {
	if g == nil {
		return nil
	}
	inputs, candidates := g.inputs(raw)
	prepared, err := repo.NewSourceStreamRepo(ctx).PrepareProgramSourceInputs(ctx, inputs)
	if err != nil {
		return nil
	}
	return mapPreparedSourceInputs(raw.MessageID, candidates, prepared)
}

func (g *rawSourceSamples) inputs(raw RawInput) ([]repo.ProgramSourceInput, map[ExecutionRef]rawSourcePreparation) {
	inputs := make([]repo.ProgramSourceInput, 0, len(raw.Plans))
	byRef := make(map[ExecutionRef]rawSourcePreparation, len(raw.Plans))
	for _, ref := range raw.Plans {
		if !g.eligible[ref.StreamID] || ref.SourceID != raw.SourceID || ref.EntryID == "" {
			continue
		}
		input, fingerprint, err := programSourceFingerprint(raw, ref)
		if err != nil {
			return nil, nil
		}
		runID := repo.ProgramRunIdentity(raw.MessageID, ref.StreamID, ref.VersionID, ref.EntryID)
		inputs = append(inputs, repo.ProgramSourceInput{StreamID: ref.StreamID, VersionID: ref.VersionID, RunID: runID, Fingerprint: fingerprint})
		byRef[ref] = rawSourcePreparation{input: input, fingerprint: fingerprint}
	}
	return inputs, byRef
}

func mapPreparedSourceInputs(messageID string, byRef map[ExecutionRef]rawSourcePreparation, prepared map[string]repo.ProgramSourcePreparation) map[ExecutionRef]rawSourcePreparation {
	for ref, candidate := range byRef {
		runID := repo.ProgramRunIdentity(messageID, ref.StreamID, ref.VersionID, ref.EntryID)
		stored, ok := prepared[runID]
		if !ok {
			delete(byRef, ref)
			continue
		}
		candidate.stored = stored
		byRef[ref] = candidate
	}
	return byRef
}

func rawSamplePlanProbeSupported(plan *rawSourceFrozenPlan) bool {
	if plan == nil || len(plan.manifest.Topics) == 0 || len(plan.manifest.Sources) > 1 {
		return false
	}
	for _, topic := range plan.manifest.Topics {
		if !topic.Canonical() {
			return false
		}
	}
	return true
}

func (s *Service) rawSampleProbeCachedUnsupported(raws []RawInput) bool {
	s.rawProbeMu.Lock()
	defer s.rawProbeMu.Unlock()
	if len(s.rawProbeUnsupported) == 0 {
		return false
	}
	for _, raw := range raws {
		for _, ref := range raw.Plans {
			if _, ok := s.rawProbeUnsupported[ref]; ok {
				return true
			}
		}
	}
	return false
}

func (s *Service) markRawSampleProbeUnsupported(ref ExecutionRef) {
	s.rawProbeMu.Lock()
	defer s.rawProbeMu.Unlock()
	if s.rawProbeUnsupported == nil {
		s.rawProbeUnsupported = map[ExecutionRef]struct{}{}
	}
	if len(s.rawProbeUnsupported) >= 4096 {
		clear(s.rawProbeUnsupported)
	}
	s.rawProbeUnsupported[ref] = struct{}{}
}
