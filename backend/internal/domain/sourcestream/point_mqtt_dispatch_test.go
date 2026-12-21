package sourcestream

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"backend/internal/contextx"
	"backend/internal/repo"
	"backend/internal/streamexec"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type pointMQTTTestRuntime struct {
	*sourceEventTestRuntime
	sent chan string
}

func (r *pointMQTTTestRuntime) Invoke(_ context.Context, id int64, _ RuntimeSource, _ Credential, resource string, value any) (any, error) {
	if id != 8102 || resource != "mqtt:factory/out" {
		return nil, ErrForbidden
	}
	payload, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	r.sent <- string(payload)
	return map[string]any{"receipt": "accepted"}, nil
}

func TestPointMQTTDispatchDoesNotRequireRunOrSample(t *testing.T) {
	f := sourceEventFixtureForProgram(t, deferredMQTTSources(true), directOPCUAWindowFixture)
	s := f.service
	sent := make(chan string, 4)
	s.runtime = &pointMQTTTestRuntime{sourceEventTestRuntime: f.runtime, sent: sent}
	plans, err := s.NewActivePlanCatalog().Plans(f.ctx)
	require.NoError(t, err)
	require.NotNil(t, plans[0].pointMQTT.pin)
	_, _, ok := plans[0].PointMQTTTarget()
	require.True(t, ok)
	// A watch reports readiness after the subscription was admitted.
	require.NoError(t, repo.NewSourceStreamRepo(f.ctx).ObserveSourceWatch(f.ctx, plans[0].SourceID, plans[0].SourceRevision))
	point := map[string]any{"value": uint64(18446744073709551615), "reason": "window"}
	input := f.raw.Input
	input.Data = point
	ctx, cancel := context.WithCancel(f.ctx)
	s.EnqueuePointMQTT(ctx, plans[0], []SourceInput{
		input, {ResourceRef: "opcua:ns=2;s=other", Data: point},
		{ResourceRef: input.ResourceRef, Data: make(chan int)}, f.raw.Input,
	})
	cancel()
	point["value"] = 0
	for _, expected := range []string{`{"reason":"window","value":18446744073709551615}`, `{"value":7}`} {
		select {
		case actual := <-sent:
			require.Equal(t, expected, actual)
		case <-time.After(4 * time.Second):
			t.Fatal("independent publication was not dispatched")
		}
	}
	require.EqualValues(t, 2, s.deferredMQTT.accepted.Load())
	require.EqualValues(t, 2, s.deferredMQTT.capturedDrop.Load())
	for _, table := range []string{"public.uns_stream_run", "public.uns_stream_commit_receipt", "public.uns_stream_batch_receipt", "public.uns_sample"} {
		require.Zero(t, sourceEventCount(t, f, table), table)
	}
}

func TestPointMQTTRechecksActiveAuthorityInWorker(t *testing.T) {
	f := sourceEventFixtureForProgram(t, deferredMQTTSources(true), directOPCUAWindowFixture)
	s := f.service
	jobs := make(chan deferredMQTTJob, 1)
	s.deferredMQTT = newDeferredMQTTQueue(f.ctx, 2, deferredMQTTQueueMaxBytes, func(_ context.Context, job deferredMQTTJob) error {
		jobs <- job
		return nil
	})
	plans, err := s.NewActivePlanCatalog().Plans(f.ctx)
	require.NoError(t, err)
	s.EnqueuePointMQTT(f.ctx, plans[0], []SourceInput{f.raw.Input, f.raw.Input})
	var job deferredMQTTJob
	select {
	case job = <-jobs:
	case <-time.After(time.Second):
		t.Fatal("points were not queued as one window")
	}
	require.Len(t, job.calls, 2)
	for name, edit := range map[string]func(*deferredMQTTJob){
		"permission": func(j *deferredMQTTJob) {
			j.authority = contextx.WithSubject(f.ctx, contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{}})
		},
		"input revision":  func(j *deferredMQTTJob) { j.point.ref.SourceRevision++ },
		"output revision": func(j *deferredMQTTJob) { j.point.targetRevision++ },
		"wrong rollout":   func(j *deferredMQTTJob) { j.point.ref.RolloutBindingIdentity = "stale" },
		"wrong alias":     func(j *deferredMQTTJob) { j.point.alias = "other" },
		"wrong input":     func(j *deferredMQTTJob) { j.point.resources[1] = "opcua:ns=2;s=other" },
		"wrong topic": func(j *deferredMQTTJob) {
			for i := range j.calls {
				j.calls[i].ResourceRef = "mqtt:factory/other"
			}
		},
		"mixed topic": func(j *deferredMQTTJob) { j.calls[1].ResourceRef = "mqtt:factory/other" },
	} {
		t.Run(name, func(t *testing.T) {
			altered := job
			batch := *job.point
			batch.resources = append([]string(nil), batch.resources...)
			altered.point = &batch
			altered.calls = append([]streamexec.ProgramCall(nil), job.calls...)
			edit(&altered)
			require.Error(t, s.sendDeferredMQTT(f.ctx, altered))
			require.Zero(t, f.runtime.calls.Load())
		})
	}
	r := repo.NewSourceStreamRepo(f.ctx)
	stream, err := r.Stream(f.ctx, job.streamID)
	require.NoError(t, err)
	def := directOPCUAWindowFixture(f.collection, "", "")
	def.Name += " changed"
	view, err := s.SaveStream(f.ctx, stream.ID, stream.Revision, def)
	require.NoError(t, err)
	_, err = s.Deploy(f.ctx, stream.ID, view["revision"].(int64), 0, 0)
	require.NoError(t, err)
	require.NoError(t, s.ActivateReadyProgramV2(f.ctx))
	stream, err = r.Stream(f.ctx, job.streamID)
	require.NoError(t, err)
	require.NotEqual(t, job.versionID, stream.ActiveVersion)
	require.Error(t, s.sendDeferredMQTT(f.ctx, job))
	require.Zero(t, f.runtime.calls.Load())

	plans, err = s.NewActivePlanCatalog().Plans(f.ctx)
	require.NoError(t, err)
	s.EnqueuePointMQTT(f.ctx, plans[0], []SourceInput{f.raw.Input})
	select {
	case job = <-jobs:
	case <-time.After(time.Second):
		t.Fatal("new version did not enqueue")
	}
	source, err := r.Source(f.ctx, 8102)
	require.NoError(t, err)
	_, err = r.ChangeSource(f.ctx, source.ID, source.Revision, func(_ *gorm.DB, current *repo.Source) error {
		current.ConfigRevision++
		return nil
	})
	require.NoError(t, err)
	require.Error(t, s.sendDeferredMQTT(f.ctx, job))
	require.Zero(t, f.runtime.calls.Load())
}

// Stop at the queue boundary. A blocked sender cannot hold up capture, and
// an entire 10k window must require just one downstream authorization.
func TestPointMQTTBurstOneJobAndNoBackpressure(t *testing.T) {
	const count = 10_000
	def := pointMQTTTestPlan(t).Definition
	refs := make([]string, count)
	inputs := make([]SourceInput, count)
	for i := range refs {
		node := fmt.Sprintf("ns=2;s=Plant.Line.Signal%05d", i)
		refs[i] = "opcua:" + node
		inputs[i] = SourceInput{ResourceRef: refs[i], Data: map[string]any{
			"recordId": fmt.Sprintf("%064x", i), "nodeId": node, "name": "温度", "namespaceUri": "urn:test",
			"good": true, "sampleTime": int64(1700000000000), "value": i, "reason": "window",
			"sampleSchema": map[string]any{"type": "object"}, "sample": map[string]any{"value": i},
		}}
	}
	def.ProgramSources[0].Resources = refs
	plans := []ExecutionPlan{checkedPointMQTTTestPlan(t, def)}
	jobs := make(chan deferredMQTTJob, 1)
	queue := newDeferredMQTTQueue(t.Context(), count, deferredMQTTQueueMaxBytes, func(ctx context.Context, job deferredMQTTJob) error {
		jobs <- job
		<-ctx.Done()
		return nil
	})
	defer queue.close()
	s := &Service{deferredMQTT: queue}
	s.programExecution.epoch = &programExecutionEpoch{owner: &repo.ProgramExecutionOwner{}, ctx: t.Context()}
	plans[0].pointMQTT = &pointMQTTSubscription{program: plans[0].compilePointMQTT(), openedAt: time.Now().UnixMilli()}
	require.NotNil(t, plans[0].pointMQTT.program)
	s.indexActiveSourcePlans(plans)
	p := plans[0]
	require.True(t, p.HasPointMQTTSubscription())
	started := time.Now()
	s.EnqueuePointMQTT(t.Context(), p, p.PointMQTTInputs(inputs))
	elapsed := time.Since(started)
	select {
	case job := <-jobs:
		require.Len(t, job.calls, count)
		require.Equal(t, refs, job.point.resources)
		t.Logf("captured %d inputs in %s (%d queue bytes)", count, elapsed, job.size())
	case <-time.After(2 * time.Second):
		t.Fatal("missing point window")
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.EnqueuePointMQTT(t.Context(), p, inputs)
	}()
	select {
	case <-done:
		require.EqualValues(t, count, queue.accepted.Load())
		require.EqualValues(t, count, queue.rejected.Load())
	case <-time.After(3 * time.Second):
		t.Fatal("capture blocked behind MQTT")
	}
}

func TestPointMQTTRefreshesChangedDiscoveryCatalog(t *testing.T) {
	f := sourceEventFixtureForProgram(t, deferredMQTTSources(true), func(collection, access, location string) StreamDefinition {
		def := directOPCUAWindowFixture(collection, access, location)
		def.Extensions["padding"] = json.RawMessage(`"` + strings.Repeat("x", 70_000) + `"`)
		return def
	})
	ref := f.raw.Plans[0]
	version, err := repo.NewSourceStreamRepo(f.ctx).CollectorVersion(f.ctx, ref.StreamID, ref.VersionID)
	require.NoError(t, err)
	require.Greater(t, len(version.Document), 64<<10)
	ctx, owner, release, err := f.service.acquireProgramExecution(f.ctx)
	require.NoError(t, err)
	defer release()
	claim := repo.ProgramSourceSampleClaim{OwnerID: owner, Version: version, Run: repo.StreamRun{
		ID: "check", Model: "program", Summary: "{}", SourceID: ref.SourceID, StreamID: ref.StreamID, VersionID: ref.VersionID, EntryID: ref.EntryID,
	}}
	guard := func() error {
		return repo.WithProgramSourceDispatchFence(ctx, claim, func(context.Context) error { return nil })
	}
	require.NoError(t, guard())
	require.NoError(t, guard())
	// The source configuration revision and deployed version are unchanged.
	// A discovery update must invalidate the earlier capability check.
	require.NoError(t, f.store.UnsDB().Exec(`UPDATE public.uns_meta SET data=jsonb_set(data,'{resources}','[]'::jsonb)
		WHERE kind='source_state' AND id='8101'`).Error)
	require.Error(t, guard())
}

func TestPointMQTTStorageUsesOnlyAdmittedDefinition(t *testing.T) {
	f := sourceEventFixtureForProgram(t, deferredMQTTSources(true), directOPCUAWindowFixture)
	plans, err := f.service.NewActivePlanCatalog().Plans(f.ctx)
	require.NoError(t, err)
	ref := plans[0].ExecutionRef
	sub := f.service.pointSubscription(ref)
	require.NotNil(t, sub)
	require.NotNil(t, sub.pin)
	require.True(t, sub.sole.Load())
	ctx, owner, release, err := f.service.acquireProgramExecution(f.ctx)
	require.NoError(t, err)
	defer release()
	claim := repo.ProgramSourceSampleClaim{OwnerID: owner, Version: sub.version, Deployment: sub.pin, Run: repo.StreamRun{
		ID: "accepted", Model: "program", Summary: "{}", SourceID: ref.SourceID, StreamID: ref.StreamID, VersionID: ref.VersionID, EntryID: ref.EntryID,
	}}
	db := f.store.UnsDB().WithContext(ctx)
	check := func(tx *gorm.DB) error { return repo.GuardProgramSourceBatch(tx, claim, true) }
	require.NoError(t, db.Transaction(check))
	require.NoError(t, repo.NewSourceStreamRepo(f.ctx).ObserveSourceData(f.ctx, ref.SourceID, ref.SourceRevision, time.Now().UnixMilli()))
	require.NoError(t, db.Transaction(check))
	// An unrelated publisher cannot cancel a point already admitted for storage.
	rollback := fmt.Errorf("rollback test edit")
	require.ErrorIs(t, db.Transaction(func(tx *gorm.DB) error {
		require.NoError(t, tx.Exec("UPDATE public.uns_meta SET revision=revision+1 WHERE kind='source' AND id='8102'").Error)
		require.NoError(t, check(tx))
		return rollback
	}), rollback)
	for kind, id := range map[string]int64{"source": ref.SourceID, "stream": ref.StreamID, "source_plan": ref.VersionID} {
		require.ErrorIs(t, db.Transaction(func(tx *gorm.DB) error {
			require.NoError(t, tx.Exec("UPDATE public.uns_meta SET revision=revision+1 WHERE kind=? AND id=?", kind, fmt.Sprint(id)).Error)
			return check(tx)
		}), repo.ErrConflict, kind)
		require.NoError(t, db.Transaction(check))
	}
}
