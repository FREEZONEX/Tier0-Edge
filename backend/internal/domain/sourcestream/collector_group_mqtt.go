package sourcestream

import (
	"context"
	"encoding/json"
	"reflect"

	"backend/internal/contextx"
	"backend/internal/repo"
	"backend/internal/streamexec"
)

type collectorDeferredJob struct {
	ctx context.Context
	job deferredMQTTJob
}

func validCollectorDeferredJob(item collectorDeferredJob) bool {
	job := item.job
	if item.ctx == nil || item.ctx.Err() != nil || job.claim == nil || len(job.calls) == 0 {
		return false
	}
	run := job.claim.Run
	if run.ID == "" || len(run.ID) > 64 || run.Model != "program" || len(run.EntryID) > 128 || len(run.Summary) > 1024*1024 || !json.Valid([]byte(run.Summary)) ||
		run.StreamID != job.streamID || run.VersionID != job.versionID || run.SourceID != job.inputSourceID || run.EntryID != job.entryID {
		return false
	}
	for _, call := range job.calls {
		if call.ID <= 0 || call.Kind != "source.publish" || len(call.Input) == 0 || len(call.Input) > streamexec.MaxProgramDataBytes || !json.Valid(call.Input) {
			return false
		}
	}
	return true
}

func compatibleCollectorDeferredJobs(a, b collectorDeferredJob) bool {
	x, y := a.job, b.job
	if !validCollectorDeferredJob(a) || !validCollectorDeferredJob(b) ||
		hasRequestExecutionGuard(a.ctx) || hasRequestExecutionGuard(b.ctx) ||
		a.ctx.Value(controlExecutionGuardKey{}) != nil || b.ctx.Value(controlExecutionGuardKey{}) != nil ||
		x.streamID != y.streamID || x.versionID != y.versionID || x.inputSourceID != y.inputSourceID || x.entryID != y.entryID || x.orderKey != y.orderKey ||
		x.claim.OwnerID != y.claim.OwnerID || x.claim.Version != y.claim.Version || x.claim.Run.RolloutBindingIdentity != y.claim.Run.RolloutBindingIdentity {
		return false
	}
	groupA, okA := a.ctx.Value(collectorGroupContextKey{}).(*collectorPreparedGroup)
	groupB, okB := b.ctx.Value(collectorGroupContextKey{}).(*collectorPreparedGroup)
	epochA, epochOKA := a.ctx.Value(programExecutionEpochKey{}).(*programExecutionEpoch)
	epochB, epochOKB := b.ctx.Value(programExecutionEpochKey{}).(*programExecutionEpoch)
	if !okA || !okB || groupA == nil || groupA != groupB || epochOKA != epochOKB || epochA != epochB {
		return false
	}
	subjectA, okA := contextx.SubjectFrom(a.ctx)
	subjectB, okB := contextx.SubjectFrom(b.ctx)
	if okA != okB || okA && !reflect.DeepEqual(subjectA, subjectB) {
		return false
	}
	first := x.calls[0]
	for _, calls := range [][]streamexec.ProgramCall{x.calls, y.calls} {
		for _, call := range calls {
			if call.Kind != first.Kind || call.SourceID != first.SourceID || call.SourceAlias != first.SourceAlias || call.ResourceRef != first.ResourceRef || len(call.Options) != 0 {
				return false
			}
		}
	}
	return true
}

// Share authorization only for consecutive, compatible jobs. Each call remains
// an individual QoS 0 publish in its original order.
func (s *Service) dispatchCollectorGroupJobs(jobs []collectorDeferredJob) {
	for i := 0; i < len(jobs); {
		first := jobs[i]
		combined := first.job
		combined.calls = append([]streamexec.ProgramCall(nil), first.job.calls...)
		j := i + 1
		for j < len(jobs) && len(combined.calls)+len(jobs[j].job.calls) <= repo.MaxProgramSourceSampleBatch && compatibleCollectorDeferredJobs(first, jobs[j]) {
			combined.calls = append(combined.calls, jobs[j].job.calls...)
			j++
		}
		if j == i+1 {
			s.enqueueDeferredMQTT(first.ctx, combined)
		} else {
			s.enqueueCollectorDeferredGroup(jobs[i:j], combined)
		}
		i = j
	}
}

func (s *Service) enqueueCollectorDeferredGroup(jobs []collectorDeferredJob, combined deferredMQTTJob) {
	if s == nil || len(jobs) == 0 || jobs[0].ctx == nil || jobs[0].ctx.Err() != nil {
		return
	}
	combined.authority = context.WithoutCancel(jobs[0].ctx)
	s.deferredMQTTMu.Lock()
	defer s.deferredMQTTMu.Unlock()
	q := s.deferredMQTTQueueLocked()
	if q == nil || q.offerWithRejection(combined, false) {
		return
	}
	for _, item := range jobs {
		if item.ctx == nil || item.ctx.Err() != nil {
			continue
		}
		item.job.authority = context.WithoutCancel(item.ctx)
		q.offer(item.job)
	}
}
