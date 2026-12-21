package sourcestream

import (
	"context"
	"encoding/json"
	"strconv"
	"time"

	"backend/internal/repo"
	"backend/internal/streamexec"
	"github.com/google/uuid"
)

// Only pin the identifiers and the resources actually observed. Never enqueue
// a whole point table or retain its execution plan for each input window.
type pointMQTTBatch struct {
	ref            ExecutionRef
	owner, alias   string
	targetRevision int64
	resources      []string
	openedAt       int64
	cold           map[int]repo.SampleKey
}

// EnqueuePointMQTT captures the selected point payloads before RAW submission.
// Admission is best effort and never waits for database or broker I/O.
func (s *Service) EnqueuePointMQTT(ctx context.Context, plan ExecutionPlan, inputs []SourceInput) {
	if s == nil || ctx == nil || ctx.Err() != nil || len(inputs) == 0 || plan.Candidate || plan.Entry == nil {
		return
	}
	alias, resource, ok := plan.PointMQTTTarget()
	if !ok {
		return
	}
	var target ProgramSourceBinding
	for _, binding := range plan.Definition.programBindings() {
		if binding.Alias == alias {
			target = binding
			break
		}
	}
	if target.SourceID == "" || target.Target != nil || target.ConfigRevision <= 0 || target.SourceID == strconv.FormatInt(plan.SourceID, 10) {
		return
	}
	if len(inputs) > deferredMQTTQueueMaxItems {
		s.recordDeferredMQTTCaptureDrops(len(inputs))
		return
	}
	ctx, owner, release, err := s.acquireProgramExecution(ctx)
	if err != nil {
		s.recordDeferredMQTTCaptureDrops(len(inputs))
		return
	}
	defer release()
	if plan.resourceIndex == nil && len(inputs) > 1 {
		plan.resourceIndex = newSourceResourceIndex(plan.Entry.ResourceRefs)
	}
	batch := &pointMQTTBatch{ref: plan.ExecutionRef, owner: owner, alias: alias, targetRevision: target.ConfigRevision, resources: make([]string, 0, len(inputs))}
	job := deferredMQTTJob{
		streamID: plan.StreamID, versionID: plan.VersionID, inputSourceID: plan.SourceID,
		entryID: plan.EntryID, orderKey: target.SourceID, point: batch,
		calls: make([]streamexec.ProgramCall, 0, len(inputs)),
	}
	size := 0
	for _, input := range inputs {
		if !plan.MatchesSourceInput(plan.SourceID, input.ResourceRef) {
			continue
		}
		payload, err := json.Marshal(input.Data)
		if err != nil || len(payload) > streamexec.MaxProgramDataBytes {
			continue
		}
		size += len(payload) + len(input.ResourceRef)
		if size > deferredMQTTQueueMaxBytes {
			s.recordDeferredMQTTCaptureDrops(len(inputs))
			return
		}
		job.calls = append(job.calls, streamexec.ProgramCall{
			ID: len(job.calls) + 1, Kind: "source.publish", SourceID: target.SourceID, ResourceRef: resource, Input: payload,
		})
		batch.resources = append(batch.resources, input.ResourceRef)
		batch.rememberColdWindow(plan.pointMQTT, input, len(job.calls)-1)
	}
	s.recordDeferredMQTTCaptureDrops(len(inputs) - len(job.calls))
	if len(job.calls) > 0 {
		s.enqueueDeferredMQTT(ctx, job)
	}
}

func (b *pointMQTTBatch) rememberColdWindow(sub *pointMQTTSubscription, input SourceInput, position int) {
	data, _ := input.Data.(map[string]any)
	if sub == nil || data["reason"] != "window" {
		return
	}
	at, ok := pointFloat(data["sampleTime"])
	if !ok || at <= 0 || int64(at) >= sub.openedAt {
		return
	}
	uri, _ := data["namespaceUri"].(string)
	node, _ := data["nodeId"].(string)
	id, _ := data["recordId"].(string)
	index, ok := sub.program.fixedOutput(uri, node)
	if !ok || id == "" {
		return
	}
	if b.cold == nil {
		b.cold = make(map[int]repo.SampleKey)
		b.openedAt = sub.openedAt
	}
	b.cold[position] = repo.SampleKey{CollectionID: sub.program.outputs[index], RecordID: id, Millis: int64(at)}
}

// A dispatch fence needs an execution identity, but does not admit a run,
// consume a receipt or require a prior sample commit.
func (s *Service) sendPointMQTT(ctx context.Context, job deferredMQTTJob) error {
	batch := job.point
	ref := batch.ref
	if job.claim != nil || len(batch.resources) != len(job.calls) || ref.StreamID != job.streamID ||
		ref.VersionID != job.versionID || ref.SourceID != job.inputSourceID || ref.EntryID != job.entryID {
		return ErrForbidden
	}
	var version repo.StreamVersion
	var pin *repo.CollectorDeployment
	if live := s.pointSubscription(ref); live != nil && live.pin != nil && live.sole.Load() && ref.RolloutBindingIdentity == "" {
		version, pin = live.version, live.pin
	} else {
		var err error
		version, err = repo.NewSourceStreamRepo(ctx).CollectorVersion(ctx, ref.StreamID, ref.VersionID)
		if err != nil {
			return err
		}
	}
	// Only an automatic non-request entry can own a point subscription.
	if hasRequestExecutionGuard(ctx) || ctx.Value(controlExecutionGuardKey{}) != nil {
		return ErrForbidden
	}
	if len(batch.cold) > 0 {
		// Only a server's pre-start values can replay a stored aggregate.
		// Never wait for storage to acknowledge a live observation.
		job = excludePriorWindows(ctx, job)
		if len(job.calls) == 0 {
			return nil
		}
	}
	job.claim = &repo.ProgramSourceSampleClaim{
		OwnerID: batch.owner, Version: version, Deployment: pin,
		Run: repo.StreamRun{
			ID: uuid.NewString(), Model: "program", Summary: "{}", StreamID: ref.StreamID,
			VersionID: ref.VersionID, SourceID: ref.SourceID, EntryID: ref.EntryID, RolloutBindingIdentity: ref.RolloutBindingIdentity,
		},
	}
	return s.sendDeferredMQTTGroup(ctx, job)
}

func excludePriorWindows(ctx context.Context, job deferredMQTTJob) deferredMQTTJob {
	batch := *job.point
	keys := make([]repo.SampleKey, 0, len(batch.cold))
	for _, key := range batch.cold {
		keys = append(keys, key)
	}
	probe, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	prior, err := repo.NewUnsMetaRepo(ctx).PriorSampleKeys(probe, keys, batch.openedAt)
	if err != nil || len(prior) == 0 {
		return job
	}
	// Leave the original queue entry and its byte accounting unchanged.
	calls := make([]streamexec.ProgramCall, 0, len(job.calls))
	refs := make([]string, 0, len(job.calls))
	for i, call := range job.calls {
		if !prior[batch.cold[i]] {
			calls = append(calls, call)
			refs = append(refs, batch.resources[i])
		}
	}
	batch.resources = refs
	job.calls, job.point = calls, &batch
	return job
}

// Unlike durable RAW consumption, an independent live publication must still
// belong to the active version and rollout under the dispatch fence.
func (s *Service) checkPointMQTTTarget(ctx context.Context, version repo.StreamVersion, manifest streamexec.ProgramManifest, batch *pointMQTTBatch, call streamexec.ProgramCall) error {
	ref := batch.ref
	r := repo.NewSourceStreamRepo(ctx)
	stream, err := r.CollectorStream(ctx, ref.StreamID)
	if err != nil || stream.Status != "enabled" || stream.ActiveVersion != ref.VersionID {
		return ErrForbidden
	}
	bindings, err := r.ActiveStreamRolloutBindings(ctx)
	if err != nil {
		return err
	}
	identity := ""
	if binding, ok := bindings[ref.StreamID]; ok && binding.VersionID == ref.VersionID && binding.SourceID == ref.SourceID && binding.EntryID == ref.EntryID {
		identity = binding.Identity
	}
	if identity != ref.RolloutBindingIdentity {
		return ErrForbidden
	}
	plan := ExecutionPlan{ExecutionRef: ref, Manifest: &manifest, Entry: &manifest.Entries[0]}
	if sub := s.pointSubscription(ref); sub != nil && sub.version == version {
		plan.Definition, plan.pointMQTT, plan.resourceIndex = sub.definition, sub, sub.resources
	} else {
		plan.Definition, err = s.collectorDefinition.resolve(stream, version, ref)
		if err != nil {
			return err
		}
		plan.resourceIndex = newSourceResourceIndex(plan.Entry.ResourceRefs)
	}
	alias, resource, ok := plan.PointMQTTTarget()
	target := plan.Definition.programSourceBinding(call.SourceID, batch.alias)
	if !ok || alias != batch.alias || resource != call.ResourceRef || target.Target != nil || target.ConfigRevision != batch.targetRevision || target.SourceID == "" {
		return streamexec.ErrSourceDenied
	}
	for _, resource := range batch.resources {
		if !plan.MatchesSourceInput(ref.SourceID, resource) {
			return streamexec.ErrSourceDenied
		}
	}
	return nil
}
