package sourcestream

import (
	"context"
	"errors"
	"testing"
	"time"

	"backend/internal/domain/sourcehealth"
	"backend/internal/repo"
	"github.com/stretchr/testify/require"
)

func TestStreamOPCUAAcquisitionIsolatedByReleaseAndStream(t *testing.T) {
	fixture := newSourceEventFixture(t, "return;")
	first := fixture.raw.Plans[0]
	def := programV2Definition(`module.exports=api=>{const source=api.sources.use({id:'8101',resources:['opcua:ns=2;s=temp']});api.stream.onMessage({id:'independent',source,resourceRefs:['opcua:ns=2;s=temp']},()=>{});api.stream.onMessage({id:'other-entry',source,resourceRefs:['opcua:ns=2;s=temp']},()=>{});};`)
	def.Name = "Second OPC UA Stream"
	other, err := fixture.service.SaveStream(fixture.ctx, 0, 0, def)
	require.NoError(t, err)
	secondID := other["id"].(int64)
	// Stage a second Stream on the same Source but leave its watch unready.
	fixture.service.SetWatchState(func(WatchQuery) string { return "starting" })
	_, err = fixture.service.Deploy(fixture.ctx, secondID, other["revision"].(int64), 0, 0)
	require.NoError(t, err)
	plans, err := fixture.service.WatchPlans(fixture.ctx)
	require.NoError(t, err)
	var second, another ExecutionRef
	for _, plan := range plans {
		if plan.StreamID == secondID {
			if plan.EntryID == "independent" {
				second = plan.ExecutionRef
			} else {
				another = plan.ExecutionRef
			}
		}
	}
	require.NotZero(t, second.VersionID)
	read := RuntimeSource{Protocol: OPCUA, WatchMethod: "poll"}
	ctx, closeRead := recordOPCUAWatch(fixture.ctx, first.SourceID, first.SourceRevision, read, []ExecutionRef{first})
	now := time.Now().UnixMilli()
	header := true
	ReportOPCUAReadBatch(ctx, OPCUAReadBatch{Method: "poll", ObservedAt: now, BatchNumber: 1, Total: 266, Requested: 100, Returned: 100, Good: 75, Bad: 25, CompletedGood: 75, Unattempted: 166, DurationMs: 1140, CycleDurationMs: 1140, ResponseHeaderObserved: &header})
	ReportOPCUAReadBatch(ctx, OPCUAReadBatch{Method: "poll", ObservedAt: now + 1, BatchNumber: 2, Total: 266, Requested: 100, Unknown: 100, CompletedGood: 75, Unattempted: 66, DurationMs: 10000, CycleDurationMs: 11140, StatusCode: "BadTimeout"})
	ReportOPCUAWatchResult(ctx, WithNativeError(errors.New("read"), &NativeErrorDetail{Code: "BadTimeout", Message: "secret: opc.tcp://name:password@host/ns=4"}))
	closeRead()
	obs, err := fixture.service.Observation(fixture.ctx, first.StreamID)
	require.NoError(t, err)
	a := obs["opcuaAcquisition"].([]sourcehealth.OPCUAAcquisition)[0]
	require.Equal(t, first.VersionID, a.VersionID)
	require.Equal(t, first.SourceID, a.SourceID)
	require.Len(t, a.Batches, 2)
	require.Equal(t, 25, a.Batches[0].ReadBatch.Bad)
	require.Equal(t, 100, a.Batches[1].ReadBatch.Unknown)
	require.Equal(t, "BadTimeout", a.LastFailure.Code)
	require.Equal(t, "The operation timed out.", a.LastFailure.Message)

	other, err = fixture.service.Observation(fixture.ctx, secondID)
	require.NoError(t, err)
	require.NotContains(t, other, "opcuaAcquisition")
	sub := RuntimeSource{Protocol: OPCUA, WatchMethod: "subscribe"}
	ctx, closeSub := recordOPCUAWatch(fixture.ctx, second.SourceID, second.SourceRevision, sub, []ExecutionRef{second})
	ReportOPCUAWatchResult(ctx, WithNativeError(errors.New("subscribe"), &NativeErrorDetail{Code: "BadTooManyOperations", Message: "Too many operations."}))
	closeSub()
	other, err = fixture.service.Observation(fixture.ctx, secondID)
	require.NoError(t, err)
	ob := other["opcuaAcquisition"].([]sourcehealth.OPCUAAcquisition)[0]
	require.Equal(t, second.VersionID, ob.VersionID)
	require.Equal(t, "BadTooManyOperations", ob.LastFailure.Code)
	require.Empty(t, ob.Batches)
	require.NotZero(t, another.VersionID)
	shared, closeShared := recordOPCUAWatch(fixture.ctx, another.SourceID, another.SourceRevision, sub, []ExecutionRef{another, first})
	ReportOPCUAWatchResult(shared, nil)
	closeShared()
	other, err = fixture.service.Observation(fixture.ctx, secondID)
	require.NoError(t, err)
	entries := other["opcuaAcquisition"].([]sourcehealth.OPCUAAcquisition)
	require.Len(t, entries, 2)
	require.Equal(t, "independent", entries[0].EntryID)
	require.Equal(t, "BadTooManyOperations", entries[0].LastFailure.Code)
	require.Equal(t, "other-entry", entries[1].EntryID)
	require.Equal(t, "shared", entries[1].Latest.Scope)
	require.Nil(t, entries[1].LastFailure)
	// A later recovery must retain the failure, even after an older worker flushes.
	r := repo.NewSourceStreamRepo(fixture.ctx)
	recover := sourcehealth.OPCUAAcquisition{Latest: &sourcehealth.OPCUAObservation{Method: "poll", Scope: "stream", Stage: "watch", ObservedAt: now + 5000}}
	write := func(version, revision int64, snapshot sourcehealth.OPCUAAcquisition) error {
		return r.RecordStreamOPCUAAcquisition(fixture.ctx, first.StreamID, version, first.EntryID, first.SourceID, revision, snapshot)
	}
	require.NoError(t, write(first.VersionID, first.SourceRevision, recover))
	require.NoError(t, write(first.VersionID, first.SourceRevision, a))
	require.ErrorIs(t, write(first.VersionID+100, first.SourceRevision, recover), repo.ErrConflict)
	require.ErrorIs(t, write(first.VersionID, first.SourceRevision+1, recover), repo.ErrConflict)
	obs, err = fixture.service.Observation(fixture.ctx, first.StreamID)
	require.NoError(t, err)
	a = obs["opcuaAcquisition"].([]sourcehealth.OPCUAAcquisition)[0]
	require.Equal(t, now+5000, a.Latest.ObservedAt)
	require.Equal(t, "BadTimeout", a.LastFailure.Code)
	require.Len(t, a.Batches, 2)
	current, err := r.Stream(fixture.ctx, first.StreamID)
	require.NoError(t, err)
	_, err = fixture.service.Disable(fixture.ctx, first.StreamID, current.Revision, true)
	require.NoError(t, err)
	require.ErrorIs(t, write(first.VersionID, first.SourceRevision, recover), repo.ErrConflict)
	var count int64
	require.NoError(t, fixture.store.UnsDB().Table("public.uns_stream_opcua_acquisition").Where("stream_id=?", first.StreamID).Count(&count).Error)
	require.Zero(t, count)
}

func TestOPCUAPublicDiagnosticOmitsPrivateText(t *testing.T) {
	const secret = "opc.tcp://user:password@example.local/other-point"
	for _, sample := range []struct{ code, msg, wantCode, wantMsg string }{
		{"BadNodeIdUnknown", secret, "BadNodeIdUnknown", "The node id refers to a node that does not exist in the server address space."},
		{"", "EOF", "EOF", "The connection closed before the OPC UA response was complete."},
		{"", "unexpected EOF", "EOF", "The connection closed before the OPC UA response was complete."},
		{"", "EOF " + secret, "", ""},
		{"ECONNRESET", secret, "ECONNRESET", "OPC UA transport error."},
		{OPCUAWatchQueueFull, secret, OPCUAWatchQueueFull, "OPC UA watch buffer is full."},
		{OPCUAWatchInitQueueFull, secret, OPCUAWatchInitQueueFull, "OPC UA watch buffer is full during initialization."},
		{OPCUAWatchEventTooLarge, secret, OPCUAWatchEventTooLarge, "OPC UA watch event exceeds the size limit."},
		{secret, secret, "", ""},
		{"", "incomplete OPC UA Read response: requested 10, received 6 entries (5 point results)", "", "incomplete OPC UA Read response: requested 10, received 6 entries (5 point results)"},
	} {
		code, msg := publicOPCUADiagnostic(&NativeErrorDetail{Code: sample.code, Message: sample.msg})
		require.Equal(t, sample.wantCode, code)
		require.Equal(t, sample.wantMsg, msg)
	}
}

func TestOPCUAEqualTimestampDoesNotRewindBatches(t *testing.T) {
	one := sourcehealth.OPCUAObservation{ObservedAt: 100, ReadBatch: &OPCUAReadBatch{BatchNumber: 1}}
	two := sourcehealth.OPCUAObservation{ObservedAt: 100, ReadBatch: &OPCUAReadBatch{BatchNumber: 2}, Message: "The operation timed out."}
	state := sourcehealth.OPCUAAcquisition{Latest: &two, LastFailure: &two, Batches: []sourcehealth.OPCUAObservation{one, two}}
	state.Merge(sourcehealth.OPCUAAcquisition{Latest: &one, LastFailure: &one, Batches: []sourcehealth.OPCUAObservation{one}})
	require.Equal(t, &two, state.Latest)
	require.Equal(t, &two, state.LastFailure)
	require.Len(t, state.Batches, 2)
}

func TestStreamOPCUARetainsEveryBatchInCurrentCycle(t *testing.T) {
	recorder := &opcuaWatchRecorder{scope: "stream", method: "poll"}
	ctx := context.WithValue(context.Background(), opcuaObservationKey{}, recorder)
	for i := 1; i <= 266; i++ {
		ReportOPCUAReadBatch(ctx, OPCUAReadBatch{BatchNumber: i, Total: 266, Requested: 1, Returned: 1, Good: 1, Unattempted: 266 - i, ObservedAt: int64(i)})
	}
	prior := recorder.pending
	require.Len(t, prior.Batches, 266)
	for i, b := range prior.Batches {
		require.Equal(t, i+1, b.ReadBatch.BatchNumber)
	}
	ReportOPCUAReadBatch(ctx, OPCUAReadBatch{BatchNumber: 1, Total: 1, Requested: 1, Unknown: 1, ObservedAt: 300, StatusCode: "BadTimeout"})
	require.Len(t, recorder.pending.Batches, 1)
	require.Equal(t, 266, prior.Batches[0].ReadBatch.Total)
}

func TestAcquisitionFailureCountsOnlyUnsuccessfulSourceAttempts(t *testing.T) {
	fixture := newSourceEventFixture(t, "return;")
	ref := fixture.raw.Plans[0]
	targets := []ExecutionRef{ref, ref}
	timeout := WithNativeError(ErrDeviceSession, &NativeErrorDetail{Code: "BadTimeout", Message: "device timed out"})
	emit := func(SourceInput) error { return errors.New("downstream unavailable") }
	err := fixture.service.runObservedWatch(fixture.ctx, ref.SourceID, targets, emit, func(func(SourceInput) error) error { return timeout })
	require.ErrorIs(t, err, ErrDeviceSession)
	err = fixture.service.runObservedWatch(fixture.ctx, ref.SourceID, targets, emit, func(send func(SourceInput) error) error { return send(SourceInput{}) })
	require.EqualError(t, err, "downstream unavailable")
	ctx, cancel := context.WithCancel(fixture.ctx)
	cancel()
	_ = fixture.service.runObservedWatch(ctx, ref.SourceID, targets, emit, func(func(SourceInput) error) error { return context.Canceled })
	summaries, err := repo.NewSourceStreamRepo(fixture.ctx).SummarizeStreams24h(fixture.ctx, []repo.StreamSummaryTarget{{StreamID: ref.StreamID, VersionID: ref.VersionID, Continuous: true}}, time.Now())
	require.NoError(t, err)
	summary := summaries[ref.StreamID]
	require.EqualValues(t, 1, summary.AcquisitionFailures24h)
	require.Equal(t, "timeout", summary.LastAcquisitionFailure)
	require.Zero(t, summary.FailedRuns24h)
	require.Empty(t, summary.RecentRuns)
}
