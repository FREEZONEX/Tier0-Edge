package sourcestream

import (
	"context"
	"strconv"
	"testing"
	"time"

	"backend/internal/repo"
	"backend/internal/streamexec"
	"github.com/stretchr/testify/require"
)

func TestCompatibleCollectorDeferredJobs(t *testing.T) {
	groupCtx := context.WithValue(context.Background(), collectorGroupContextKey{}, &collectorPreparedGroup{})
	makeJob := func() collectorDeferredJob {
		return collectorDeferredJob{ctx: groupCtx, job: deferredMQTTJob{
			streamID: 1, versionID: 2, inputSourceID: 3, entryID: "entry", orderKey: "partition",
			claim: &repo.ProgramSourceSampleClaim{OwnerID: "owner", Run: repo.StreamRun{ID: "run", Model: "program", Summary: "{}", StreamID: 1, VersionID: 2, SourceID: 3, EntryID: "entry"}},
			calls: []streamexec.ProgramCall{{ID: 1, Kind: "source.publish", SourceID: "4", ResourceRef: "topic", Input: []byte(`{"value":1}`)}},
		}}
	}
	a := makeJob()
	require.True(t, compatibleCollectorDeferredJobs(a, makeJob()))
	cases := map[string]func(*collectorDeferredJob){
		"owner": func(j *collectorDeferredJob) { j.job.claim.OwnerID = "other" },
		"other group": func(j *collectorDeferredJob) {
			j.ctx = context.WithValue(j.ctx, collectorGroupContextKey{}, &collectorPreparedGroup{})
		},
		"other epoch": func(j *collectorDeferredJob) {
			j.ctx = context.WithValue(j.ctx, programExecutionEpochKey{}, &programExecutionEpoch{})
		},
		"control guard": func(j *collectorDeferredJob) {
			j.ctx = context.WithValue(j.ctx, controlExecutionGuardKey{}, func(context.Context) error { return nil })
		},
		"request guard": func(j *collectorDeferredJob) {
			j.ctx = context.WithValue(j.ctx, streamRequestAuthorityKey{}, func(context.Context) error { return nil })
		},
		"version":       func(j *collectorDeferredJob) { j.job.claim.Version.ID = 7 },
		"rollout":       func(j *collectorDeferredJob) { j.job.claim.Run.RolloutBindingIdentity = "other" },
		"claim source":  func(j *collectorDeferredJob) { j.job.claim.Run.SourceID = 9 },
		"claim model":   func(j *collectorDeferredJob) { j.job.claim.Run.Model = "other" },
		"claim summary": func(j *collectorDeferredJob) { j.job.claim.Run.Summary = "{" },
		"partition":     func(j *collectorDeferredJob) { j.job.orderKey = "other" },
		"topic":         func(j *collectorDeferredJob) { j.job.calls[0].ResourceRef = "other" },
		"options":       func(j *collectorDeferredJob) { j.job.calls[0].Options = []byte(`{}`) },
		"invalid input": func(j *collectorDeferredJob) { j.job.calls[0].Input = []byte(`{`) },
		"invalid call":  func(j *collectorDeferredJob) { j.job.calls[0].ID = 0 },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			b := makeJob()
			mutate(&b)
			require.False(t, compatibleCollectorDeferredJobs(a, b))
		})
	}
}

func TestCollectorDeferredGroupFallsBackAtQueueCapacity(t *testing.T) {
	groupCtx := context.WithValue(context.Background(), collectorGroupContextKey{}, &collectorPreparedGroup{})
	entered, release := make(chan struct{}), make(chan struct{})
	observed := make(chan string, 3)
	q := newDeferredMQTTQueue(t.Context(), 3, 4096, func(ctx context.Context, job deferredMQTTJob) error {
		if len(job.calls) == 0 {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
			return nil
		}
		for _, call := range job.calls {
			observed <- string(call.Input)
		}
		return nil
	})
	defer q.close()
	s := &Service{deferredMQTT: q}
	blocker := deferredMQTTJob{inputSourceID: 3, orderKey: "partition", call: streamexec.ProgramCall{Input: []byte(`0`)}}
	require.True(t, q.offer(blocker))
	<-entered
	makeJob := func(input string) collectorDeferredJob {
		return collectorDeferredJob{ctx: groupCtx, job: deferredMQTTJob{
			streamID: 1, versionID: 2, inputSourceID: 3, entryID: "entry", orderKey: "partition",
			claim: &repo.ProgramSourceSampleClaim{OwnerID: "owner", Run: repo.StreamRun{ID: "run", Model: "program", Summary: "{}", StreamID: 1, VersionID: 2, SourceID: 3, EntryID: "entry"}},
			calls: []streamexec.ProgramCall{{ID: 1, Kind: "source.publish", SourceID: "4", ResourceRef: "topic", Input: []byte(input)}},
		}}
	}
	s.dispatchCollectorGroupJobs([]collectorDeferredJob{makeJob(`1`), makeJob(`2`), makeJob(`3`)})
	require.EqualValues(t, 3, q.accepted.Load())
	require.EqualValues(t, 1, q.dropped.Load())
	require.EqualValues(t, 1, q.rejected.Load())
	close(release)
	for _, expected := range []string{"1", "2"} {
		select {
		case got := <-observed:
			require.Equal(t, expected, got)
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for ordered delivery")
		}
	}
}

func TestCollectorDeferredGroupPreservesOrderAndBatchLimit(t *testing.T) {
	groupCtx := context.WithValue(context.Background(), collectorGroupContextKey{}, &collectorPreparedGroup{})
	observed := make(chan []streamexec.ProgramCall, 2)
	q := newDeferredMQTTQueue(t.Context(), repo.MaxProgramSourceSampleBatch+1, 1<<20, func(_ context.Context, job deferredMQTTJob) error {
		observed <- job.calls
		return nil
	})
	defer q.close()
	s := &Service{deferredMQTT: q}
	jobs := make([]collectorDeferredJob, repo.MaxProgramSourceSampleBatch+1)
	for i := range jobs {
		jobs[i] = collectorDeferredJob{ctx: groupCtx, job: deferredMQTTJob{
			streamID: 1, versionID: 2, inputSourceID: 3, entryID: "entry", orderKey: "partition",
			claim: &repo.ProgramSourceSampleClaim{OwnerID: "owner", Run: repo.StreamRun{ID: "run", Model: "program", Summary: "{}", StreamID: 1, VersionID: 2, SourceID: 3, EntryID: "entry"}},
			calls: []streamexec.ProgramCall{{ID: 1, Kind: "source.publish", SourceID: "4", ResourceRef: "topic", Input: []byte(strconv.Itoa(i))}},
		}}
	}
	s.dispatchCollectorGroupJobs(jobs)
	var calls []streamexec.ProgramCall
	for _, expectedSize := range []int{repo.MaxProgramSourceSampleBatch, 1} {
		select {
		case batch := <-observed:
			require.Len(t, batch, expectedSize)
			calls = append(calls, batch...)
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for grouped delivery")
		}
	}
	for i, call := range calls {
		require.Equal(t, strconv.Itoa(i), string(call.Input))
	}
	require.EqualValues(t, len(jobs), q.accepted.Load())
	require.Zero(t, q.dropped.Load())
}
