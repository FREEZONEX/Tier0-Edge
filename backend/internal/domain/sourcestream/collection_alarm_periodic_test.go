package sourcestream

import (
	"context"
	"errors"
	"io"
	"net"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"backend/internal/domain/collectionalarm"
	"backend/internal/repo"
	"backend/internal/streamexec"
	"backend/internal/testkit"

	"github.com/stretchr/testify/require"
)

// 覆盖定时执行的版本身份和 Source 传输错误分类，确认单点异常、取消和超时
// 不会作为整源断开的证据。

func TestScheduledAlarmEntry_RequiresAdmittedTimerInput(t *testing.T) {
	manifest := streamexec.ProgramManifest{Entries: []streamexec.ProgramEntry{
		{ID: "poll", Kind: "interval", IntervalMs: 1000},
		{ID: "changes", Kind: "source-event", SourceID: "5"},
		{ID: "manual", Kind: "request"},
	}}
	run := repo.StreamRun{StreamID: 1, VersionID: 2, EntryID: "poll", InputResourceRef: "interval",
		InputReceivedAt: 1000, RolloutBindingIdentity: "release"}
	require.Equal(t, collectionalarm.Binding{StreamID: 1, VersionID: 2, EntryID: "poll", Generation: "release"},
		scheduledAlarmEntry(run, manifest))
	for _, mutate := range []func(*repo.StreamRun){
		func(r *repo.StreamRun) { r.SourceID = 5 },
		func(r *repo.StreamRun) { r.EntryID = "changes" },
		func(r *repo.StreamRun) { r.EntryID = "manual" },
		func(r *repo.StreamRun) { r.InputResourceRef = "request" },
		func(r *repo.StreamRun) { r.InputReceivedAt = 0 },
	} {
		rejected := run
		mutate(&rejected)
		require.Empty(t, scheduledAlarmEntry(rejected, manifest))
	}
}

func TestProgramV2Timer_AdmittedReceiptDrivesSourceWatch(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	const sourceID = 8101
	programV2SourceFixture(t, store, sourceID)
	runtime := &sourceEventTestRuntime{before: func() error { return ErrSourceTransportDisconnected }}
	service := New(runtime, programV2RealExecutor{}, "")
	t.Cleanup(service.Close)
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	require.NoError(t, service.StartProgramExecutions(ctx))
	service.SetAsyncReady(func() bool { return true })
	alarms, err := collectionalarm.OpenWithEventDirectory(filepath.Join(t.TempDir(), "rules"), "")
	require.NoError(t, err)
	require.NoError(t, service.ConfigureCollectionAlarms(store.UnsDB(), alarms))
	alarms.Start(ctx)

	manage := programV2ServiceContext("uns.stream.manage", "uns.source", "uns.read")
	def := programV2Definition(`module.exports = api => {
		const source = api.sources.use({id:"8101",resources:["opcua:ns=2;s=temp"]});
		api.stream.onTimer({id:"poll",intervalMs:1000},async()=>await source.read("opcua:ns=2;s=temp"));
	};`)
	draft, err := service.SaveStream(manage, 0, 0, def)
	require.NoError(t, err)
	_, err = service.Deploy(manage, draft["id"].(int64), draft["revision"].(int64), 0, 0)
	require.NoError(t, err)
	plans, err := service.Plans(ctx)
	require.NoError(t, err)
	require.Len(t, plans, 1)
	ref := plans[0].ExecutionRef
	_, err = alarms.Put(collectionalarm.Rule{
		Kind: collectionalarm.KindMissing, Enabled: true, Severity: collectionalarm.SeverityWarning,
		Binding: collectionalarm.Binding{StreamID: ref.StreamID, VersionID: ref.VersionID, EntryID: ref.EntryID,
			SourceID: sourceID, CollectionID: "fixture", RecordID: "point", Field: "value"},
		ExpectedIntervalMS: 1000,
	}, 0)
	require.NoError(t, err)
	sourceWatch, err := alarms.Put(collectionalarm.Rule{
		Kind: collectionalarm.KindSourceWatch, Enabled: true, Severity: collectionalarm.SeverityWarning,
		Binding: collectionalarm.Binding{SourceID: sourceID},
	}, 0)
	require.NoError(t, err)
	service.UpdateCollectionAlarmStreams(plans)

	const messageID = "interval-alarm-provenance"
	receiptMS := time.Now().UnixMilli()
	_, _, err = service.prepareProgramV2Task(ctx, messageID, ref, map[string]any{}, receiptMS, "interval", 0, false, nil)
	require.Error(t, err)
	run, err := repo.NewSourceStreamRepo(store).Run(ctx, repo.ProgramRunIdentity(messageID, ref.StreamID, ref.VersionID, ref.EntryID))
	require.NoError(t, err)
	require.Equal(t, "interval", run.InputResourceRef)
	require.Equal(t, receiptMS, run.InputReceivedAt)
	require.Eventually(t, func() bool {
		events := alarms.Pending(1)
		return len(events) == 1 && events[0].Rule.ID == sourceWatch.ID &&
			events[0].State == collectionalarm.StateOpen && events[0].Reason == "sourceWatchFailed"
	}, time.Second, 10*time.Millisecond)
}

func TestPeriodicSourceReadEvidence_DistinguishesDeviceAndPoint(t *testing.T) {
	native := func(cause error, code string) error {
		return WithNativeError(cause, &NativeErrorDetail{Code: code, Message: "driver diagnostic"})
	}
	for _, tc := range []struct {
		name     string
		protocol Protocol
		err      error
		ready    bool
		known    bool
	}{
		{"response", OPCUA, nil, true, true},
		{"modbus transport sentinel", ModbusTCP, errors.Join(streamexec.ErrSourceCall, ErrSourceTransportDisconnected), false, true},
		{"modbus numeric refusal", ModbusTCP, native(streamexec.ErrSourceCall, strconv.Itoa(int(syscall.ECONNREFUSED))), false, true},
		{"opcua reset", OPCUA, native(ErrDeviceConnect, "ECONNRESET"), false, true},
		{"opcua closed channel", OPCUA, native(streamexec.ErrSourceCall, "BadSecureChannelClosed"), false, true},
		{"native dial refused", OPCUA, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}, false, true},
		{"device unreachable", OPCUA, native(streamexec.ErrSourceCall, "ENETUNREACH"), false, true},
		{"modbus windows reset", ModbusTCP, native(streamexec.ErrSourceCall, "10054"), false, true},
		{"opcua point response", OPCUA, native(ErrPreviewNodeRead, "BadNodeIdUnknown"), true, true},
		{"modbus point response", ModbusTCP, errors.Join(streamexec.ErrSourceCall, ErrSourcePointRejected), true, true},
		{"point quality", OPCUA, native(ErrPreviewNodeRead, "BadNoCommunication"), false, false},
		{"opcua point timeout", OPCUA, native(ErrPreviewNodeRead, "BadTimeout"), false, false},
		{"untyped connection error", OPCUA, ErrDeviceConnect, false, false},
		{"certificate rejected", OPCUA, native(ErrDeviceConnect, "BadCertificateUntrusted"), false, false},
		{"untyped modbus exception", ModbusTCP, errors.New("illegal data address"), false, false},
		{"modbus point timeout", ModbusTCP, native(streamexec.ErrSourceCall, "ETIMEDOUT"), false, false},
		{"host deadline", OPCUA, errors.Join(ErrSourceTransportDisconnected, context.DeadlineExceeded), false, false},
		{"normal cancel", ModbusTCP, errors.Join(ErrSourceTransportDisconnected, context.Canceled), false, false},
		{"adapter unavailable", OPCUA, native(ErrUnavailable, "ECONNREFUSED"), false, false},
		{"unconfirmed response", OPCUA, native(ErrUnknownResult, "ECONNRESET"), false, false},
		{"untyped short response", OPCUA, io.EOF, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ready, known := periodicSourceReadEvidence(tc.protocol, tc.err)
			require.Equal(t, tc.ready, ready)
			require.Equal(t, tc.known, known)
		})
	}
}
