package sourcestream

// 独立PG与真实Goja：纯Source原子提交、checkpoint/回执回滚、并发去重，
// 以及宿主调用探测不派发设备、持久任务的冻结恢复与既有效果保护。
import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"backend/internal/config"
	"backend/internal/domain/dataingest"
	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
	"backend/internal/streamexec"
	"backend/internal/testkit"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestSourceMessageProgramMetadataAndFingerprint(t *testing.T) {
	input := json.RawMessage(`{"value":7}`)
	ref := ExecutionRef{SourceID: 8, StreamID: 9, VersionID: 10, EntryID: "telemetry"}
	raw := RawInput{MessageID: "mqtt-message", SourceID: ref.SourceID, TopicID: 11,
		Input: SourceInput{ResourceRef: "mqtt:factory/pump/telemetry", ReceivedAt: 1234, Data: map[string]any{"value": 7}}}
	baseInput, baseFingerprint, err := programSourceFingerprint(raw, ref)
	require.NoError(t, err)
	require.JSONEq(t, string(input), string(baseInput))

	withMessage := raw
	withMessage.Input.Message = &SourceMessage{Topic: "factory/pump/telemetry", QoS: 1, Retain: true}
	require.True(t, withMessage.Input.Message.Valid())
	for _, invalid := range []SourceMessage{{Topic: "", QoS: 0}, {Topic: "topic", QoS: -1}, {Topic: "topic", QoS: 3}, {Topic: "topic\nname", QoS: 0}, {Topic: strings.Repeat("a", 1025), QoS: 0}} {
		require.False(t, invalid.Valid())
	}
	encodedInput, err := json.Marshal(withMessage.Input)
	require.NoError(t, err)
	var decodedInput SourceInput
	require.NoError(t, json.Unmarshal(encodedInput, &decodedInput))
	require.Equal(t, withMessage.Input.Message, decodedInput.Message)
	_, fingerprint, err := programSourceFingerprint(withMessage, ref)
	require.NoError(t, err)
	require.NotEqual(t, baseFingerprint, fingerprint)
	changedQoS := withMessage
	changedQoS.Input.Message = &SourceMessage{Topic: "factory/pump/telemetry", QoS: 2, Retain: true}
	_, qosFingerprint, err := programSourceFingerprint(changedQoS, ref)
	require.NoError(t, err)
	require.NotEqual(t, fingerprint, qosFingerprint)
	changedRetain := withMessage
	changedRetain.Input.Message = &SourceMessage{Topic: "factory/pump/telemetry", QoS: 1, Retain: false}
	_, retainFingerprint, err := programSourceFingerprint(changedRetain, ref)
	require.NoError(t, err)
	require.NotEqual(t, fingerprint, retainFingerprint)

	definition := StreamDefinition{Script: ScriptDefinition{Code: "module.exports=api=>{};"}}
	request := pureSourceProgramRequest(withMessage, ref, definition, streamexec.ProgramManifest{}, "run", "worker", input)
	require.Equal(t, string(input), string(request.Input), "script input remains the original payload")
	var metadata map[string]any
	require.NoError(t, json.Unmarshal(request.Context, &metadata))
	require.Equal(t, map[string]any{"topic": "factory/pump/telemetry", "qos": float64(1), "retain": true}, metadata["message"])
	batchContext, err := collectorMemberContext(definition, ref, withMessage, input)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(batchContext, &metadata))
	require.Equal(t, map[string]any{"topic": "factory/pump/telemetry", "qos": float64(1), "retain": true}, metadata["message"])

	legacy := pureSourceProgramRequest(raw, ref, definition, streamexec.ProgramManifest{}, "run", "worker", input)
	require.Equal(t, string(input), string(legacy.Input))
	metadata = nil
	require.NoError(t, json.Unmarshal(legacy.Context, &metadata))
	require.NotContains(t, metadata, "message", "old inputs omit optional message metadata")
	_, legacyFingerprint, err := programSourceFingerprint(raw, ref)
	require.NoError(t, err)
	require.Equal(t, baseFingerprint, legacyFingerprint)
}

type sourceEventTestExecutor struct {
	programV2RealExecutor
	calls atomic.Int32
	slots int
	after func()
	fail  error
}

func (e *sourceEventTestExecutor) ExecutionSlots() int { return max(1, e.slots) }

func (e *sourceEventTestExecutor) ExecuteProgram(ctx context.Context, request streamexec.ProgramRequest, host streamexec.ProgramHost) (streamexec.ProgramResult, error) {
	result, err := e.programV2RealExecutor.ExecuteProgram(ctx, request, host)
	if (request.EntryID == "telemetry" || request.EntryID == "collect") && !request.CheckOnly {
		e.calls.Add(1)
		if e.fail != nil {
			return streamexec.ProgramResult{}, e.fail
		}
		if e.after != nil {
			e.after()
		}
	}
	return result, err
}

type sourceEventTestRuntime struct {
	calls  atomic.Int32
	before func() error
}

func (*sourceEventTestRuntime) Probe(context.Context, int64, RuntimeSource, Credential) error {
	return nil
}
func (*sourceEventTestRuntime) Discover(context.Context, int64, RuntimeSource, Credential, string) ([]NativeResource, error) {
	return nil, nil
}
func (r *sourceEventTestRuntime) Invoke(context.Context, int64, RuntimeSource, Credential, string, any) (any, error) {
	if r.before != nil {
		if err := r.before(); err != nil {
			return nil, err
		}
	}
	r.calls.Add(1)
	return map[string]any{"written": true}, nil
}

type sourceEventFixture struct {
	service    *Service
	store      *repo.Store
	dsn        string
	sink       *dataingest.Service
	ctx        context.Context
	raw        RawInput
	collection string
	executor   *sourceEventTestExecutor
	runtime    *sourceEventTestRuntime
}

func newSourceEventFixture(t *testing.T, body string, cloud ...bool) sourceEventFixture {
	t.Helper()
	return sourceEventFixtureForProgram(t, programV2SourceFixture, func(collection, access, location string) StreamDefinition {
		code := fmt.Sprintf(`module.exports=api=>{
 const source=api.sources.use({id:'8101',resources:['opcua:ns=2;s=temp']});
 const target=api.uns.use({collectionId:%q,access:%q%s});
 api.stream.onMessage({id:'telemetry',source,resourceRefs:['opcua:ns=2;s=temp']},async ctx=>{%s});};`, collection, access, location, body)
		return programV2Definition(code)
	}, cloud...)
}

func sourceEventFixtureForProgram(t *testing.T, source func(*testing.T, *repo.Store, int64), definition func(collection, access, location string) StreamDefinition, cloud ...bool) sourceEventFixture {
	t.Helper()
	store, dsn := testkit.NewTestDB(t)
	ctx := programV2ServiceContext("uns.read", "uns.write", "uns.source", "uns.stream.manage", "uns.stream.execute")
	source(t, store, 8101)
	pair, err := unsmeta.New().CreateCollection(ctx, "", unsmeta.Document{Name: "Source transaction", RecordSchema: &unsmeta.Schema{Type: "object"}, SampleSchema: &unsmeta.Schema{Type: "object"}})
	require.NoError(t, err)
	collection := pair["collection"].(repo.UnsMeta).ID
	executor, runtime := &sourceEventTestExecutor{}, &sourceEventTestRuntime{}
	s := New(runtime, executor, "")
	t.Cleanup(s.Close)
	s.SetAsyncReady(func() bool { return true })
	s.SetWatchState(func(WatchQuery) string { return "ready" })
	require.NoError(t, s.StartProgramExecutions(ctx))
	sink, err := dataingest.New(ctx, config.DataIngestConf{Enabled: true}, dsn)
	require.NoError(t, err)
	t.Cleanup(sink.Close)
	s.SetProgramUNS(nil, sink)
	access, location := "read-write", ""
	if len(cloud) > 0 && cloud[0] {
		collection, access, location = "cloud-orders", "write", ",location:'cloud'"
		s.SetCloudOutputDescriber(func(context.Context, string) (repo.ProgramCloudTarget, error) {
			return repo.ProgramCloudTarget{CenterID: "cloud-1", NodeID: "edge-1", CollectionID: collection}, nil
		})
	}
	def := definition(collection, access, location)
	view, err := s.SaveStream(ctx, 0, 0, def)
	require.NoError(t, err)
	_, err = s.Deploy(ctx, view["id"].(int64), view["revision"].(int64), 0, 0)
	require.NoError(t, err)
	require.NoError(t, s.ActivateReadyProgramV2(ctx))
	plans, err := s.Plans(ctx)
	require.NoError(t, err)
	require.Len(t, plans, 1)
	raw := RawInput{MessageID: "source-transaction", SourceID: 8101, Trigger: SourceTrigger,
		Plans: []ExecutionRef{plans[0].ExecutionRef}, Input: SourceInput{ResourceRef: "opcua:ns=2;s=temp", ReceivedAt: time.Now().UnixMilli(), Data: map[string]any{"value": 7}}}
	return sourceEventFixture{s, store, dsn, sink, ctx, raw, collection, executor, runtime}
}

const sourceEventWrite = `const previous=await api.stream.checkpoint.get();
 await target.write({recordId:'sensor',record:{value:ctx.input.value},sample:{value:ctx.input.value,nonce:Math.random()}});
 await api.stream.checkpoint.set({count:previous===null?1:previous.count+1});`

// 满窗口原子提交、部分重投去重、冲突输入拒绝；父 Record 始终不变。
func TestPureSourceSampleFullWindowAndPartialReplay(t *testing.T) {
	f := newSourceEventFixture(t, `await target.write({recordId:'sensor',time:ctx.input.time,sample:{value:ctx.input.value}});`)
	require.NoError(t, f.store.UnsDB().Create(&repo.UnsRecord{CollectionID: f.collection, ID: "sensor", Data: json.RawMessage(`{"value":0}`), Revision: 1, CreatedAt: 1, UpdatedAt: 1}).Error)
	for i := 1; i < 8; i++ {
		code := fmt.Sprintf(`module.exports=api=>{const source=api.sources.use({id:'8101',resources:['opcua:ns=2;s=temp']});const target=api.uns.use({collectionId:%q,access:'write'});api.stream.onMessage({id:'telemetry',source,resourceRefs:['opcua:ns=2;s=temp']},async ctx=>{await target.write({recordId:'sensor',time:ctx.input.time+%d,sample:{value:ctx.input.value}});});};`, f.collection, i)
		def := programV2Definition(code)
		def.Name = fmt.Sprintf("Sample window %d", i)
		view, err := f.service.SaveStream(f.ctx, 0, 0, def)
		require.NoError(t, err)
		_, err = f.service.Deploy(f.ctx, view["id"].(int64), view["revision"].(int64), 0, 0)
		require.NoError(t, err)
	}
	require.NoError(t, f.service.ActivateReadyProgramV2(f.ctx))
	plans, err := f.service.Plans(f.ctx)
	require.NoError(t, err)
	require.Len(t, plans, 8)
	f.raw.Plans = nil
	for _, plan := range plans {
		f.raw.Plans = append(f.raw.Plans, plan.ExecutionRef)
	}
	raws := make([]RawInput, RawSampleWindowSize)
	expires := time.Now().Add(time.Hour)
	for i := range raws {
		raws[i] = f.raw
		raws[i].MessageID = repo.StreamRawMessageID([]byte(fmt.Sprintf("%016d", i)), expires)
		raws[i].Input.Data = map[string]any{"value": i, "time": f.raw.Input.ReceivedAt + int64(i*8)}
	}
	require.True(t, f.service.ProcessRawSampleWindow(f.ctx, raws, f.sink))
	count := int64(len(raws) * len(plans))
	require.Equal(t, count, sourceEventCount(t, f, "public.uns_sample"))
	require.Equal(t, count, sourceEventCount(t, f, "public.uns_stream_commit_receipt"))
	var sealed int64
	require.NoError(t, f.store.UnsDB().Table("public.uns_stream_commit_receipt").Where("data->'payload'->'replayExpiresAt'=to_jsonb(?::bigint)", expires.UnixMilli()).Count(&sealed).Error)
	require.Equal(t, count, sealed)
	var transactions int64
	require.NoError(t, f.store.UnsDB().Raw("SELECT count(DISTINCT xmin::text) FROM public.uns_sample").Scan(&transactions).Error)
	require.EqualValues(t, 1, transactions)
	calls := f.executor.calls.Load()
	require.True(t, f.service.ProcessRawSampleWindow(f.ctx, raws, f.sink))
	require.Equal(t, calls, f.executor.calls.Load())
	raws[len(raws)-1].MessageID = "partial-replay-new"
	raws[len(raws)-1].Input.Data = map[string]any{"value": len(raws) - 1, "time": f.raw.Input.ReceivedAt + int64(len(raws)*8)}
	require.True(t, f.service.ProcessRawSampleWindow(f.ctx, raws, f.sink))
	require.EqualValues(t, int64(calls)+8, f.executor.calls.Load())
	require.Equal(t, count+8, sourceEventCount(t, f, "public.uns_sample"))
	require.Equal(t, count+8, sourceEventCount(t, f, "public.uns_stream_commit_receipt"))
	record, err := repo.NewUnsMetaRepo(f.ctx).Record(f.ctx, f.collection, "sensor")
	require.NoError(t, err)
	require.EqualValues(t, 1, record.Revision)
	require.EqualValues(t, 1, record.UpdatedAt)
	require.JSONEq(t, `{"value":0}`, string(record.Data))
	raws[0].Input.Data = map[string]any{"value": -1}
	require.False(t, f.service.ProcessRawSampleWindow(f.ctx, raws, f.sink))
	require.Equal(t, count+8, sourceEventCount(t, f, "public.uns_sample"))
}

// 采集脚本逐条执行；同一批中的 Record 和 Sample 原子落库并按输入身份去重。
func TestPureSourceCollectorUpsertWindow(t *testing.T) {
	f := newSourceEventFixture(t, `await target.write({recordId:ctx.input.id, mode:'upsert',
		record:{value:ctx.input.value}, sample:{value:ctx.input.value}, time:ctx.input.time});`)
	raws := make([]RawInput, 4)
	for i := range raws {
		raws[i] = f.raw
		raws[i].MessageID = fmt.Sprintf("collector-%d", i)
		raws[i].Input.Data = map[string]any{"id": fmt.Sprintf("point-%d", i), "value": i, "time": f.raw.Input.ReceivedAt}
	}
	offScope := append([]RawInput(nil), raws...)
	offScope[1].Input.ResourceRef = "opcua:ns=2;s=off-scope"
	require.Nil(t, f.service.PrepareRawSampleWindow(f.ctx, offScope, f.sink))
	require.Zero(t, sourceEventCount(t, f, "public.uns_sample"))
	commit := f.service.PrepareRawSampleWindow(f.ctx, raws, f.sink)
	require.NotNil(t, commit)
	require.Zero(t, sourceEventCount(t, f, "public.uns_record"))
	require.True(t, commit(f.ctx))
	require.EqualValues(t, len(raws), sourceEventCount(t, f, "public.uns_record"))
	require.EqualValues(t, len(raws), sourceEventCount(t, f, "public.uns_sample"))
	require.EqualValues(t, len(raws), sourceEventCount(t, f, "public.uns_stream_commit_receipt"))
	var transactions int64
	require.NoError(t, f.store.UnsDB().Raw("SELECT count(DISTINCT xmin::text) FROM public.uns_sample").Scan(&transactions).Error)
	require.EqualValues(t, 1, transactions)
	calls := f.executor.calls.Load()
	require.True(t, f.service.ProcessRawSampleWindow(f.ctx, raws, f.sink))
	require.Equal(t, calls, f.executor.calls.Load())
	for i := range raws {
		record, err := repo.NewUnsMetaRepo(f.ctx).Record(f.ctx, f.collection, fmt.Sprintf("point-%d", i))
		require.NoError(t, err)
		require.EqualValues(t, 1, record.Revision)
		require.JSONEq(t, fmt.Sprintf(`{"value":%d}`, i), string(record.Data))
	}
}

func TestPureSourceWindowReceiptsForFilteredPoints(t *testing.T) {
	f := newSourceEventFixture(t, `if (!ctx.input.mapped) return;
        await target.write({recordId:'mapped',mode:'upsert',record:{value:1},sample:{value:1},time:ctx.receivedAt});`)
	var filtered []repo.CommittedProgramSample
	require.NoError(t, repo.ConfigureProgramSampleObserver(f.store.UnsDB(),
		func(event repo.CommittedProgramSample) bool { return event.ExecutionOnly },
		func(event repo.CommittedProgramSample) { filtered = append(filtered, event) },
		func() { t.Error("unexpected observer gap") }))
	raws := make([]RawInput, 5)
	for i := range raws {
		raws[i] = f.raw
		raws[i].MessageID = fmt.Sprintf("filtered-point-%d", i)
		raws[i].Input.Data = map[string]any{"mapped": i == 1}
	}
	for _, window := range [][]RawInput{raws[:3], raws[3:]} {
		commit := f.service.PrepareRawSampleWindow(f.ctx, window, f.sink)
		require.NotNil(t, commit)
		require.True(t, commit(f.ctx))
	}
	require.EqualValues(t, 1, sourceEventCount(t, f, "public.uns_record"))
	require.EqualValues(t, 1, sourceEventCount(t, f, "public.uns_sample"))
	var counts []int
	require.NoError(t, f.store.UnsDB().Raw(`SELECT (data->'payload'->>'writeCount')::int FROM public.uns_stream_commit_receipt ORDER BY 1`).Scan(&counts).Error)
	require.Equal(t, []int{0, 0, 0, 0, 1}, counts)
	require.True(t, f.service.ProcessRawSampleWindow(f.ctx, raws, f.sink))
	require.EqualValues(t, 5, f.executor.calls.Load(), "replay must not execute filtered or mapped events again")
	require.Len(t, filtered, 4, "only new empty receipts notify execution success")
	for _, event := range filtered {
		require.Empty(t, event.CollectionID)
		require.Equal(t, f.raw.Input.ResourceRef, event.ResourceRef)
		require.Equal(t, f.raw.Input.ReceivedAt, event.ReceivedAt)
	}
}

func TestPureSourceSampleParallelWindowCommitsAndReplays(t *testing.T) {
	f := newSourceEventFixture(t, `await target.write({recordId:'sensor',sample:{value:ctx.input.value}});`)
	require.NoError(t, f.store.UnsDB().Create(&repo.UnsRecord{
		CollectionID: f.collection, ID: "sensor", Data: json.RawMessage(`{}`), Revision: 1, CreatedAt: 1, UpdatedAt: 1,
	}).Error)
	f.executor.slots = 4
	var executing, overlaps atomic.Int32
	f.executor.after = func() {
		if executing.Add(1) > 1 {
			overlaps.Add(1)
		}
		time.Sleep(5 * time.Millisecond)
		executing.Add(-1)
	}
	raws := make([]RawInput, MaxRawSampleWindowSize)
	for i := range raws {
		raws[i] = f.raw
		raws[i].MessageID = fmt.Sprintf("parallel-window-%d", i)
		raws[i].Input.ReceivedAt += int64(i)
		raws[i].Input.Data = map[string]any{"value": i}
	}
	commit := f.service.PrepareRawSampleWindow(f.ctx, raws, f.sink)
	require.NotNil(t, commit)
	require.Zero(t, sourceEventCount(t, f, "public.uns_sample"))
	require.Zero(t, sourceEventCount(t, f, "public.uns_stream_commit_receipt"))
	db := f.store.UnsDB()
	require.NoError(t, db.Exec(fmt.Sprintf(`
		CREATE FUNCTION reject_last_sample() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF NEW.data->>'value' = '%d' THEN RAISE EXCEPTION 'fixture failure in final insert'; END IF;
			RETURN NEW;
		END $$;
		CREATE TRIGGER reject_last_sample BEFORE INSERT ON public.uns_sample
		FOR EACH ROW EXECUTE FUNCTION reject_last_sample()
	`, len(raws)-1)).Error)
	require.False(t, commit(f.ctx))
	require.Zero(t, sourceEventCount(t, f, "public.uns_sample"))
	require.Zero(t, sourceEventCount(t, f, "public.uns_stream_commit_receipt"))
	require.NoError(t, db.Exec("DROP TRIGGER reject_last_sample ON public.uns_sample").Error)
	require.True(t, commit(f.ctx))
	require.Positive(t, overlaps.Load())
	require.EqualValues(t, len(raws), sourceEventCount(t, f, "public.uns_sample"))
	require.EqualValues(t, len(raws), sourceEventCount(t, f, "public.uns_stream_commit_receipt"))
	var transactions int64
	require.NoError(t, f.store.UnsDB().Raw("SELECT count(DISTINCT xmin::text) FROM public.uns_sample").Scan(&transactions).Error)
	require.EqualValues(t, 1, transactions)
	calls := f.executor.calls.Load()
	require.True(t, f.service.ProcessRawSampleWindow(f.ctx, raws, f.sink))
	require.Equal(t, calls, f.executor.calls.Load())
}

func TestPureSourceTransportTimeoutRetainsRetryableUncertainty(t *testing.T) {
	f := newSourceEventFixture(t, sourceEventWrite)
	f.executor.fail = errors.Join(ErrUnknownResult, streamexec.ErrTimeout)
	require.ErrorIs(t, f.service.ProcessRaw(f.ctx, f.raw, f.sink), ErrUnavailable)
	for _, table := range []string{"public.uns_stream_run", "public.uns_stream_task", "public.uns_sample", "public.uns_stream_checkpoint", "public.uns_stream_commit_receipt"} {
		require.Zero(t, sourceEventCount(t, f, table), table)
	}
	f.executor.fail = nil
	require.NoError(t, f.service.ProcessRaw(f.ctx, f.raw, f.sink))
	require.NoError(t, f.service.ProcessRaw(f.ctx, f.raw, f.sink))
	require.EqualValues(t, 1, sourceEventCount(t, f, "public.uns_sample"))
	var receipts int64
	require.NoError(t, f.store.UnsDB().Table("public.uns_stream_commit_receipt").Where("data->>'type'='programSourceCommit'").Count(&receipts).Error)
	require.EqualValues(t, 1, receipts)
}

func TestPureSourceSampleCommitOutlivesSpeculativeBudget(t *testing.T) {
	f := newSourceEventFixture(t, `await target.write({recordId:'sensor',sample:{value:ctx.input.value}});`)
	require.NoError(t, f.store.UnsDB().Create(&repo.UnsRecord{CollectionID: f.collection, ID: "sensor", Data: json.RawMessage(`{}`), Revision: 1}).Error)
	require.NoError(t, f.store.UnsDB().Exec(`CREATE FUNCTION slow_sample_commit() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN PERFORM pg_sleep(3.2); RETURN NULL; END $$;
 CREATE TRIGGER slow_sample_commit AFTER INSERT ON public.uns_sample FOR EACH STATEMENT EXECUTE FUNCTION slow_sample_commit()`).Error)
	notified := 0
	require.NoError(t, repo.ConfigureResourceEventBatchPublisher(f.store.UnsDB(), func(ctx context.Context, events []repo.ResourceEventNotification) []error {
		require.NoError(t, ctx.Err(), "commit/notification must not inherit the expired speculative execution deadline")
		notified += len(events)
		return make([]error, len(events))
	}))
	first, second := f.raw, f.raw
	first.MessageID, second.MessageID = "slow-commit-first", "slow-commit-second"
	second.Input.ReceivedAt++
	ctx, cancel := context.WithTimeout(f.ctx, 15*time.Second)
	defer cancel()
	require.True(t, f.service.ProcessRawSampleWindow(ctx, []RawInput{first, second}, f.sink))
	require.EqualValues(t, 2, sourceEventCount(t, f, "public.uns_sample"))
	require.EqualValues(t, 2, sourceEventCount(t, f, "public.uns_stream_commit_receipt"))
	require.Equal(t, 2, notified)
}

func sourceEventCount(t *testing.T, f sourceEventFixture, table string) int64 {
	t.Helper()
	var count int64
	require.NoError(t, f.store.UnsDB().Table(table).Count(&count).Error)
	return count
}

func TestPureSourceEventAtomicReceiptAndReplay(t *testing.T) {
	f := newSourceEventFixture(t, sourceEventWrite)
	expires := time.Now().Add(time.Hour)
	f.raw.MessageID = repo.StreamRawMessageID([]byte("unique-source-id"), expires)
	// A RAW redelivered after its original deadline never enters the script.
	expired := f.raw
	expired.MessageID = repo.StreamRawMessageID([]byte("expired-source-1"), time.Now().Add(-time.Hour))
	require.NoError(t, f.service.ProcessRaw(f.ctx, expired, f.sink))
	require.Zero(t, f.executor.calls.Load())
	require.NoError(t, f.service.ProcessRaw(f.ctx, f.raw, f.sink))
	var storedExpiry int64
	require.NoError(t, f.store.UnsDB().Raw("SELECT (data->'payload'->>'replayExpiresAt')::bigint FROM public.uns_stream_commit_receipt WHERE data->>'type'='programSourceCommit'").Scan(&storedExpiry).Error)
	require.Equal(t, expires.UnixMilli(), storedExpiry)
	require.EqualValues(t, 1, f.executor.calls.Load())
	for _, table := range []string{"public.uns_stream_run", "public.uns_stream_task", "public.uns_stream_effect"} {
		require.Zero(t, sourceEventCount(t, f, table))
	}
	require.EqualValues(t, 1, sourceEventCount(t, f, "public.uns_sample"))
	ref := f.raw.Plans[0]
	r := repo.NewSourceStreamRepo(f.ctx)
	cursor, err := r.ProgramCheckpoint(f.ctx, ref.StreamID, ref.EntryID)
	require.NoError(t, err)
	require.EqualValues(t, 1, cursor.Revision)
	var transactions int64
	require.NoError(t, f.store.UnsDB().Raw(`SELECT count(DISTINCT xid) FROM (
 SELECT xmin::text AS xid FROM public.uns_stream_commit_receipt
 UNION ALL SELECT xmin::text FROM public.uns_record
 UNION ALL SELECT xmin::text FROM public.uns_sample
 UNION ALL SELECT xmin::text FROM public.uns_stream_checkpoint) accepted`).Scan(&transactions).Error)
	require.EqualValues(t, 1, transactions, "receipt, business rows and cursor share the same PostgreSQL transaction")
	observation, err := f.service.Observation(f.ctx, ref.StreamID)
	require.NoError(t, err)
	diagnostics := observation["diagnostics"].(map[string]any)
	require.Equal(t, "writeCommitted", diagnostics["state"])
	require.Nil(t, diagnostics["latestRun"])
	evidence := diagnostics["evidence"].(repo.StreamEvidence)
	require.Zero(t, evidence.AdmittedRuns)
	require.EqualValues(t, 1, evidence.CommitEvidenceRuns)
	require.EqualValues(t, 1, evidence.CommittedWrites)
	_, digest, err := programSourceFingerprint(f.raw, ref)
	require.NoError(t, err)
	summary, err := json.Marshal(map[string]string{"requestHash": digest})
	require.NoError(t, err)
	_, err = r.AdmitProgramV2Run(f.ctx, repo.StreamRun{ID: repo.ProgramRunIdentity(f.raw.MessageID, ref.StreamID, ref.VersionID, ref.EntryID),
		SourceID: ref.SourceID, StreamID: ref.StreamID, VersionID: ref.VersionID, EntryID: ref.EntryID,
		Model: "program", Status: "processing", Summary: string(summary)}, false)
	require.ErrorIs(t, err, repo.ErrProgramSourceCommitted, "a pure receipt must fence subsequent effectful admission")
	// A committed input is acknowledged before resolving current source/plan
	// state. It must not execute code again after disable or advance the cursor.
	source, err := r.Source(f.ctx, f.raw.SourceID)
	require.NoError(t, err)
	_, err = r.ChangeSource(f.ctx, source.ID, source.Revision, func(_ *gorm.DB, item *repo.Source) error { item.DesiredState = "disabled"; return nil })
	require.NoError(t, err)
	require.NoError(t, f.service.ProcessRaw(f.ctx, f.raw, f.sink))
	require.EqualValues(t, 1, f.executor.calls.Load())
	require.EqualValues(t, 1, sourceEventCount(t, f, "public.uns_sample"))
	changed := f.raw
	changed.Input.Data = map[string]any{"value": 9}
	require.ErrorIs(t, f.service.ProcessRaw(f.ctx, changed, f.sink), repo.ErrConflict)
}

func TestPureSourceCloudOutputVisibilityAndDelivery(t *testing.T) {
	t.Setenv("FLEET_STORAGE_MAX_DATABASE_BYTES", "1")
	f := newSourceEventFixture(t, `await target.write({recordId:'cloud-record',mode:'upsert',record:{value:1}}); await api.stream.checkpoint.set({cursor:1});`, true)
	second := f.raw
	second.MessageID = "second-cloud-input"
	require.False(t, f.service.ProcessRawSampleWindow(f.ctx, []RawInput{f.raw, second}, f.sink))
	require.Zero(t, f.executor.calls.Load(), "cloud output must bypass the local Sample probe")
	require.NoError(t, f.service.ProcessRaw(f.ctx, f.raw, f.sink))
	ref := f.raw.Plans[0]
	runID := repo.ProgramRunIdentity(f.raw.MessageID, ref.StreamID, ref.VersionID, ref.EntryID)
	rows, err := repo.ProgramCloudOutputs(f.ctx, f.store, runID)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.EqualValues(t, 1, sourceEventCount(t, f, "public.uns_stream_run"))
	require.Zero(t, sourceEventCount(t, f, "public.uns_stream_task"))
	view, err := f.service.Run(f.ctx, runID)
	require.NoError(t, err)
	summary := view["summary"].(map[string]any)
	target := summary["targets"].([]any)[0].(map[string]any)
	require.Equal(t, false, target["centerCommitted"])
	require.Equal(t, "pendingUpload", target["status"])
	require.NoError(t, repo.NewStorageOutboxRepo(f.store).MarkOutboxDone(f.ctx, rows[0].EventID))
	view, err = f.service.Run(f.ctx, runID)
	require.NoError(t, err)
	summary = view["summary"].(map[string]any)
	target = summary["targets"].([]any)[0].(map[string]any)
	require.Equal(t, true, target["centerCommitted"])
	require.Equal(t, "succeeded", target["status"])
	require.NoError(t, f.service.ProcessRaw(f.ctx, f.raw, f.sink))
	require.EqualValues(t, 1, f.executor.calls.Load(), "durable acceptance must not reexecute the script")
	var count int64
	require.NoError(t, f.store.UnsDB().Table("uns_meta").Where("id=?", f.collection).Count(&count).Error)
	require.Zero(t, count)
}

func TestPureSourceMixedCloudOutputHonorsStoragePolicy(t *testing.T) {
	for _, mirrored := range []bool{false, true} {
		t.Run(fmt.Sprintf("mirrored=%t", mirrored), func(t *testing.T) {
			f := newSourceEventFixture(t, `await target.write({recordId:'cloud-record',record:{value:1}});`, true)
			pair, err := unsmeta.New().CreateCollection(f.ctx, "", unsmeta.Document{Name: "Mixed output", RecordSchema: &unsmeta.Schema{Type: "object"}})
			require.NoError(t, err)
			local := pair["collection"].(repo.UnsMeta)
			if mirrored {
				require.NoError(t, repo.SaveGlobalStorage(f.store.UnsDB(), repo.GlobalStoragePolicy{ID: "edge", Mode: "both", Revision: 1, CenterID: "cloud-1"}))
				require.NoError(t, repo.SaveStorageSyncScope(f.store.UnsDB(), repo.StorageSyncScope{ID: "edge", Mode: "selected", CollectionIDs: []string{local.ID}, Revision: 1}))
				require.NoError(t, f.store.UnsDB().Create(&repo.StorageCollectionMapping{CollectionID: local.ID, CenterID: "cloud-1", TargetCollectionID: local.ID, SourceRevision: local.Revision, TargetRevision: 1}).Error)
			}
			r := repo.NewSourceStreamRepo(f.ctx)
			stream, err := r.Stream(f.ctx, f.raw.Plans[0].StreamID)
			require.NoError(t, err)
			code := fmt.Sprintf(`module.exports=api=>{
 const source=api.sources.use({id:'8101',resources:['opcua:ns=2;s=temp']});
 const target=api.uns.use({collectionId:%q,access:'write',location:'cloud'});
 const local=api.uns.use({collectionId:%q,access:'write'});
 api.stream.onMessage({id:'telemetry',source,resourceRefs:['opcua:ns=2;s=temp']},async()=>{
 await target.write({recordId:'cloud-record',mode:'upsert',record:{value:1}});
 await local.write({recordId:'local-record',mode:'upsert',record:{value:2}});});};`, f.collection, local.ID)
			view, err := f.service.SaveStream(f.ctx, stream.ID, stream.Revision, programV2Definition(code))
			require.NoError(t, err)
			_, err = f.service.Deploy(f.ctx, stream.ID, view["revision"].(int64), 0, 0)
			require.NoError(t, err)
			require.NoError(t, f.service.ActivateReadyProgramV2(f.ctx))
			plans, err := f.service.Plans(f.ctx)
			require.NoError(t, err)
			require.Len(t, plans, 1)
			ref := plans[0].ExecutionRef
			f.raw.Plans = []ExecutionRef{ref}
			require.NoError(t, f.service.ProcessRaw(f.ctx, f.raw, f.sink))
			runID := repo.ProgramRunIdentity(f.raw.MessageID, ref.StreamID, ref.VersionID, ref.EntryID)
			rows, err := repo.ProgramCloudOutputs(f.ctx, f.store, runID)
			require.NoError(t, err)
			require.Len(t, rows, 1)
			queue := repo.NewStorageOutboxRepo(f.store)
			require.NoError(t, queue.MarkOutboxDone(f.ctx, rows[0].EventID))
			if mirrored {
				var mirror repo.OutboxEvent
				require.NoError(t, f.store.UnsDB().Table("uns_collection_storage_outbox").Where("event_type=?", repo.CollectionStorageEvent).Take(&mirror).Error)
				require.NoError(t, queue.MarkOutboxRetry(f.ctx, mirror.EventID, 1, 0, "fixture replication unavailable"))
			}
			view, err = f.service.Run(f.ctx, runID)
			require.NoError(t, err)
			summary := view["summary"].(map[string]any)
			targets := summary["targets"].([]any)
			require.Len(t, targets, 2)
			require.Equal(t, true, targets[0].(map[string]any)["centerCommitted"])
			target := targets[1].(map[string]any)
			require.Equal(t, local.ID, target["collectionId"])
			if mirrored {
				require.Equal(t, "pendingUpload", target["status"])
				require.Equal(t, false, target["centerCommitted"])
				require.Equal(t, "localAcceptance", summary["commitScope"], "direct ACK cannot confirm a pending mirrored output")
			} else {
				require.Equal(t, "succeeded", target["status"])
				require.Equal(t, "cloudCommitted", summary["commitScope"])
			}
		})
	}
}

func TestPureSourceEventEmptyOutputStillDeduplicates(t *testing.T) {
	f := newSourceEventFixture(t, `if(ctx.input.value<0){await target.write({recordId:'sensor',record:{},sample:{}});}`)
	require.NoError(t, f.service.ProcessRaw(f.ctx, f.raw, f.sink))
	require.NoError(t, f.service.ProcessRaw(f.ctx, f.raw, f.sink))
	require.EqualValues(t, 1, f.executor.calls.Load())
	require.EqualValues(t, 1, sourceEventCount(t, f, "public.uns_stream_commit_receipt"))
	for _, table := range []string{"public.uns_record", "public.uns_sample", "public.uns_stream_run", "public.uns_stream_task"} {
		require.Zero(t, sourceEventCount(t, f, table), table)
	}
	observation, err := f.service.Observation(f.ctx, f.raw.Plans[0].StreamID)
	require.NoError(t, err)
	diagnostics := observation["diagnostics"].(map[string]any)
	require.Equal(t, "zeroOutput", diagnostics["state"])
	require.EqualValues(t, 1, diagnostics["evidence"].(repo.StreamEvidence).ZeroOutputRuns)
}

func TestPureSourceEventObservationSeparatesLocalAcceptance(t *testing.T) {
	f := newSourceEventFixture(t, sourceEventWrite)
	require.NoError(t, f.service.ProcessRaw(f.ctx, f.raw, f.sink))
	// Receipts have millisecond resolution and the observation window has
	// an exclusive upper bound. Separate both writes and the observation.
	nextMillis := func() {
		now := time.Now().UnixMilli()
		require.Eventually(t, func() bool { return time.Now().UnixMilli() > now }, time.Second, time.Millisecond)
	}
	nextMillis()
	ref := f.raw.Plans[0]
	details := repo.ProgramSourceCommitDetails{StreamID: ref.StreamID, VersionID: ref.VersionID, EntryID: ref.EntryID, WriteCount: 2, LocalAcceptance: true}
	// Receipt fixtures represent local acceptance and out-of-scope releases;
	// none may claim additional target business writes committed.
	require.NoError(t, f.store.UnsDB().Transaction(func(tx *gorm.DB) error {
		if _, err := repo.ReserveProgramSourceCommit(tx, "accepted-center-upload", strings.Repeat("c", 64), details); err != nil {
			return err
		}
		details.VersionID++
		if _, err := repo.ReserveProgramSourceCommit(tx, "other-release", strings.Repeat("d", 64), details); err != nil {
			return err
		}
		details.VersionID = ref.VersionID
		details.StreamID++
		_, err := repo.ReserveProgramSourceCommit(tx, "other-stream", strings.Repeat("e", 64), details)
		return err
	}))
	nextMillis()
	observation, err := f.service.Observation(f.ctx, ref.StreamID)
	require.NoError(t, err)
	diagnostics := observation["diagnostics"].(map[string]any)
	require.Equal(t, "localAccepted", diagnostics["state"])
	require.Nil(t, diagnostics["latestRun"])
	evidence := diagnostics["evidence"].(repo.StreamEvidence)
	require.EqualValues(t, 1, evidence.LocalAcceptedRuns)
	require.EqualValues(t, 1, evidence.CommitEvidenceRuns)
	require.EqualValues(t, 1, evidence.CommittedWrites)
}

func TestPureSourceEventSourceChangeBeforeCommitIsFenced(t *testing.T) {
	f := newSourceEventFixture(t, sourceEventWrite)
	r := repo.NewSourceStreamRepo(f.ctx)
	f.executor.after = func() {
		source, err := r.Source(f.ctx, f.raw.SourceID)
		require.NoError(t, err)
		_, err = r.ChangeSource(f.ctx, source.ID, source.Revision, func(_ *gorm.DB, item *repo.Source) error {
			item.DesiredState = "disabled"
			return nil
		})
		require.NoError(t, err)
	}
	require.Error(t, f.service.ProcessRaw(f.ctx, f.raw, f.sink))
	for _, table := range []string{"public.uns_record", "public.uns_sample", "public.uns_stream_checkpoint", "public.uns_stream_commit_receipt", "public.uns_stream_run", "public.uns_stream_task"} {
		require.Zero(t, sourceEventCount(t, f, table), table)
	}
}

func TestPureSourceEventConcurrentDurableAdmissionWinsBeforeCommit(t *testing.T) {
	f := newSourceEventFixture(t, sourceEventWrite)
	ref := f.raw.Plans[0]
	_, digest, err := programSourceFingerprint(f.raw, ref)
	require.NoError(t, err)
	summary, err := json.Marshal(map[string]string{"requestHash": digest})
	require.NoError(t, err)
	run := repo.StreamRun{ID: repo.ProgramRunIdentity(f.raw.MessageID, ref.StreamID, ref.VersionID, ref.EntryID),
		SourceID: ref.SourceID, StreamID: ref.StreamID, VersionID: ref.VersionID, EntryID: ref.EntryID,
		Model: "program", Status: "processing", MessageID: f.raw.MessageID, Summary: string(summary)}
	var admitted bool
	var admissionErr error
	f.executor.after = func() {
		admitted, admissionErr = repo.NewSourceStreamRepo(f.ctx).AdmitProgramV2Run(f.ctx, run, false)
	}
	// Another worker admitted a durable invocation while pure code was running.
	// Its unfinished intent must never be replaced by speculative business rows.
	require.Error(t, f.service.ProcessRaw(f.ctx, f.raw, f.sink))
	require.NoError(t, admissionErr)
	require.True(t, admitted)
	require.EqualValues(t, 1, f.executor.calls.Load())
	require.EqualValues(t, 1, sourceEventCount(t, f, "public.uns_stream_run"))
	for _, table := range []string{"public.uns_record", "public.uns_sample", "public.uns_stream_checkpoint", "public.uns_stream_commit_receipt", "public.uns_stream_task"} {
		require.Zero(t, sourceEventCount(t, f, table), table)
	}
}

func TestPureSourceEventFailureRollsBackReceiptRowsAndCheckpoint(t *testing.T) {
	f := newSourceEventFixture(t, sourceEventWrite)
	require.NoError(t, f.store.UnsDB().Exec(`CREATE FUNCTION reject_source_checkpoint() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN RAISE EXCEPTION 'source checkpoint unavailable'; END $$;
 CREATE TRIGGER reject_source_checkpoint BEFORE UPDATE ON public.uns_stream_checkpoint
 FOR EACH ROW EXECUTE FUNCTION reject_source_checkpoint()`).Error)
	require.Error(t, f.service.ProcessRaw(f.ctx, f.raw, f.sink))
	for _, table := range []string{"public.uns_stream_run", "public.uns_stream_task", "public.uns_record", "public.uns_sample", "public.uns_stream_checkpoint", "public.uns_stream_commit_receipt"} {
		require.Zero(t, sourceEventCount(t, f, table), table)
	}
	require.NoError(t, f.store.UnsDB().Exec("DROP TRIGGER reject_source_checkpoint ON public.uns_stream_checkpoint").Error)
	require.NoError(t, f.service.ProcessRaw(f.ctx, f.raw, f.sink))
	require.EqualValues(t, 2, f.executor.calls.Load(), "pure code may recompute after its entire transaction rolled back")
	require.EqualValues(t, 1, sourceEventCount(t, f, "public.uns_sample"))
	cursor, err := repo.NewSourceStreamRepo(f.ctx).ProgramCheckpoint(f.ctx, f.raw.Plans[0].StreamID, "telemetry")
	require.NoError(t, err)
	require.EqualValues(t, 1, cursor.Revision)
}

func TestPureSourceEventConcurrentDuplicateComputationsCommitOnce(t *testing.T) {
	f := newSourceEventFixture(t, sourceEventWrite)
	arrived, release := make(chan struct{}, 2), make(chan struct{})
	ctx, cancel := context.WithTimeout(f.ctx, 20*time.Second)
	defer cancel()
	f.executor.after = func() {
		arrived <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
	finished := make(chan error, 2)
	for range 2 {
		go func() { finished <- f.service.ProcessRaw(ctx, f.raw, f.sink) }()
	}
	for range 2 {
		select {
		case <-arrived:
		case <-ctx.Done():
			t.Fatal("duplicate computation did not reach the commit barrier")
		}
	}
	close(release)
	for range 2 {
		require.NoError(t, <-finished)
	}
	require.EqualValues(t, 2, f.executor.calls.Load())
	require.EqualValues(t, 1, sourceEventCount(t, f, "public.uns_sample"))
	record, err := repo.NewUnsMetaRepo(f.ctx).Record(f.ctx, f.collection, "sensor")
	require.NoError(t, err)
	require.EqualValues(t, 1, record.Revision)
	cursor, err := repo.NewSourceStreamRepo(f.ctx).ProgramCheckpoint(f.ctx, f.raw.Plans[0].StreamID, "telemetry")
	require.NoError(t, err)
	require.EqualValues(t, 1, cursor.Revision)
}

func TestPureSourceEventHostFallbackKeepsFrozenRecovery(t *testing.T) {
	f := newSourceEventFixture(t, `await source.write('opcua:ns=2;s=temp',{value:ctx.input.value});`+sourceEventWrite)
	runID := repo.ProgramRunIdentity(f.raw.MessageID, f.raw.Plans[0].StreamID, f.raw.Plans[0].VersionID, "telemetry")
	f.runtime.before = func() error {
		run, err := repo.NewSourceStreamRepo(f.ctx).Run(f.ctx, runID)
		if err != nil || run.Status != "processing" {
			return errors.New("device dispatched without durable intent")
		}
		return nil
	}
	require.NoError(t, f.store.UnsDB().Exec(`CREATE FUNCTION reject_source_sample() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN RAISE EXCEPTION 'source sample unavailable'; END $$;
 CREATE TRIGGER reject_source_sample BEFORE INSERT ON public.uns_sample FOR EACH ROW EXECUTE FUNCTION reject_source_sample()`).Error)
	require.Error(t, f.service.ProcessRaw(f.ctx, f.raw, f.sink))
	require.EqualValues(t, 1, f.runtime.calls.Load(), "probe must not dispatch an external operation")
	require.EqualValues(t, 2, f.executor.calls.Load(), "one side-effect-free probe and one admitted execution")
	task, err := repo.NewSourceStreamRepo(f.ctx).Task(f.ctx, runID)
	require.NoError(t, err)
	frozen := task.Output
	require.True(t, json.Valid([]byte(frozen)))
	require.NoError(t, f.store.UnsDB().Exec("DROP TRIGGER reject_source_sample ON public.uns_sample").Error)
	require.NoError(t, f.service.ProcessRaw(f.ctx, f.raw, f.sink))
	require.EqualValues(t, 1, f.runtime.calls.Load())
	require.EqualValues(t, 2, f.executor.calls.Load(), "recovery must not rerun even the probe")
	task, err = repo.NewSourceStreamRepo(f.ctx).Task(f.ctx, runID)
	require.NoError(t, err)
	require.Equal(t, frozen, task.Output)
	require.Equal(t, "succeeded", task.Status)
	require.EqualValues(t, 1, sourceEventCount(t, f, "public.uns_sample"))
}

func TestDeletedCollectionStopsPlansAndRequiresManualRedeployAfterRestore(t *testing.T) {
	f := newSourceEventFixture(t, `await target.write({recordId:'sensor',sample:{value:ctx.input.value}});`)
	streams := repo.NewSourceStreamRepo(f.ctx)
	streamID, versionID := f.raw.Plans[0].StreamID, f.raw.Plans[0].VersionID
	before, err := streams.Stream(f.ctx, streamID)
	require.NoError(t, err)
	_, err = unsmeta.New().State(f.ctx, f.collection, 1, false, "collection")
	require.NoError(t, err)
	stopped, err := streams.Stream(f.ctx, streamID)
	require.NoError(t, err)
	require.Equal(t, "disabled", stopped.Status)
	require.Zero(t, stopped.PendingVersion)
	versions, total, err := streams.Versions(f.ctx, streamID, 1, 20)
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	require.Equal(t, versionID, versions[0].ID, "deactivation retains immutable version history")
	plans, err := f.service.Plans(f.ctx)
	require.NoError(t, err)
	require.Empty(t, plans)
	require.NoError(t, f.service.ProcessRaw(f.ctx, f.raw, f.sink), "a stale plan is discarded after the Stream is disabled")
	require.Zero(t, f.executor.calls.Load(), "a previously captured plan must not execute once disabled")

	archived, err := repo.NewUnsMetaRepo(f.ctx).Get(f.ctx, f.collection, true, "collection")
	require.NoError(t, err)
	_, err = unsmeta.New().State(f.ctx, f.collection, archived.Revision, true, "collection")
	require.NoError(t, err)
	stillStopped, err := streams.Stream(f.ctx, streamID)
	require.NoError(t, err)
	require.Equal(t, "disabled", stillStopped.Status, "restore never auto-enables a Stream")
	plans, err = f.service.Plans(f.ctx)
	require.NoError(t, err)
	require.Empty(t, plans)

	_, err = f.service.Deploy(f.ctx, streamID, stillStopped.Revision, 0, 0)
	require.NoError(t, err, "manual deployment revalidates the restored dependency")
	require.NoError(t, f.service.ActivateReadyProgramV2(f.ctx))
	reenabled, err := streams.Stream(f.ctx, streamID)
	require.NoError(t, err)
	require.Equal(t, "enabled", reenabled.Status)
	require.Greater(t, reenabled.ActiveVersion, versionID)
	plans, err = f.service.Plans(f.ctx)
	require.NoError(t, err)
	require.Len(t, plans, 1)
	require.Equal(t, before.ID, reenabled.ID)
}

func TestRuntimeDependencySentinelAtomicallyFailsRunAndDisablesStream(t *testing.T) {
	f := newSourceEventFixture(t, `await target.write({recordId:'sensor',sample:{value:ctx.input.value}});`)
	r := repo.NewSourceStreamRepo(f.ctx)
	manifest := streamexec.ProgramManifest{
		Sources: []streamexec.ProgramSource{},
		Topics:  []streamexec.ProgramTopic{{CollectionID: f.collection, Access: "write"}},
		Entries: []streamexec.ProgramEntry{{ID: "tick", Kind: "interval", IntervalMs: 1000}},
	}
	document := `{"name":"Runtime dependency fallback","script":"runtime fallback fixture"}`
	stream, err := r.SaveProgramV2(f.ctx, repo.Stream{Name: "runtime dependency fallback", Model: "program", Document: document}, 0, manifest)
	require.NoError(t, err)
	bindings, err := repo.FreezeProgramV2Bindings(f.ctx, manifest)
	require.NoError(t, err)
	stream, candidate, err := r.StageProgramV2(f.ctx, stream.ID, stream.Revision, 0, document, manifest, []repo.StreamSourceSnapshot{}, bindings)
	require.NoError(t, err)
	stream, err = r.ActivateStagedProgramV2(f.ctx, stream.ID, stream.Revision, candidate.ID)
	require.NoError(t, err)
	// Bypass the deterministic archive hook to exercise the runtime sentinel.
	require.NoError(t, f.store.UnsDB().Exec(`UPDATE public.uns_meta SET deleted_at=1234,revision=revision+1 WHERE kind='collection' AND id=?`, f.collection).Error)
	raw := RawInput{MessageID: "runtime-dependency-fallback", Trigger: IntervalTrigger,
		Plans: []ExecutionRef{{StreamID: stream.ID, VersionID: candidate.ID, EntryID: "tick"}},
		Input: SourceInput{ResourceRef: "interval", ReceivedAt: time.Now().UnixMilli(), Data: map[string]any{"timestamp": time.Now().UnixMilli()}}}
	err = f.service.ProcessRaw(f.ctx, raw, f.sink)
	require.ErrorIs(t, err, repo.ErrStreamDependencyDeleted)
	stopped, err := r.Stream(f.ctx, stream.ID)
	require.NoError(t, err)
	require.Equal(t, "disabled", stopped.Status)
	runID := repo.ProgramRunIdentity(raw.MessageID, stream.ID, candidate.ID, "tick")
	run, err := r.Run(f.ctx, runID)
	require.NoError(t, err)
	require.Equal(t, "failed", run.Status)
	var summary map[string]any
	require.NoError(t, json.Unmarshal([]byte(run.Summary), &summary))
	require.Equal(t, "STREAM_DEPENDENCY_DELETED", summary["errorCode"])
	calls := f.executor.calls.Load()
	require.NoError(t, f.service.ProcessRaw(f.ctx, raw, f.sink), "disabled interval input must be dropped, not retried")
	require.Equal(t, calls, f.executor.calls.Load())
}

func TestRuntimeDeletedCollectionSentinelDisablesAndDoesNotRetry(t *testing.T) {
	f := newSourceEventFixture(t, `await target.write({recordId:'sensor',sample:{value:ctx.input.value}});`)
	streamID := f.raw.Plans[0].StreamID
	// Simulate retained metadata changed outside the normal lifecycle hook. The
	// immutable active binding must still identify the deletion at execution.
	require.NoError(t, f.store.UnsDB().Exec(`UPDATE public.uns_meta SET deleted_at=1234,revision=revision+1 WHERE kind='collection' AND id=?`, f.collection).Error)
	err := f.service.ProcessRaw(f.ctx, f.raw, f.sink)
	require.ErrorIs(t, err, repo.ErrStreamDependencyDeleted)
	stream, err := repo.NewSourceStreamRepo(f.ctx).Stream(f.ctx, streamID)
	require.NoError(t, err)
	require.Equal(t, "disabled", stream.Status)
	// The pure compute path never admitted an invocation; only a stable marker
	// proves the failure without manufacturing an execution receipt.
	var receipt int64
	require.NoError(t, f.store.UnsDB().Table("public.uns_stream_run").Where("stream_id=?", streamID).Count(&receipt).Error)
	require.Zero(t, receipt)
	calls := f.executor.calls.Load()
	require.NoError(t, f.service.ProcessRaw(f.ctx, f.raw, f.sink), "the disabled Stream's queued input is discarded without retry")
	require.Equal(t, calls, f.executor.calls.Load(), "the stale plan cannot retry user code")
	plans, err := f.service.Plans(f.ctx)
	require.NoError(t, err)
	require.Empty(t, plans)
}

func TestRuntimeDeletedSourceSentinelDisablesAndDoesNotRetry(t *testing.T) {
	f := newSourceEventFixture(t, `await target.write({recordId:'sensor',sample:{value:ctx.input.value}});`)
	streamID := f.raw.Plans[0].StreamID
	require.NoError(t, f.store.UnsDB().Exec(`UPDATE public.uns_meta SET deleted_at=1234,revision=revision+1 WHERE kind='source' AND id='8101'`).Error)
	err := f.service.ProcessRaw(f.ctx, f.raw, f.sink)
	require.ErrorIs(t, err, repo.ErrStreamDependencyDeleted)
	stream, err := repo.NewSourceStreamRepo(f.ctx).Stream(f.ctx, streamID)
	require.NoError(t, err)
	require.Equal(t, "disabled", stream.Status)
	calls := f.executor.calls.Load()
	require.NoError(t, f.service.ProcessRaw(f.ctx, f.raw, f.sink))
	require.Equal(t, calls, f.executor.calls.Load(), "the stale plan cannot retry user code")
}

func TestPureSourceSampleAppendRequiresParentAndReplays(t *testing.T) {
	f := newSourceEventFixture(t, `await target.write({recordId:'sensor',sample:{value:ctx.input.value}});`)
	require.ErrorIs(t, f.service.ProcessRaw(f.ctx, f.raw, f.sink), repo.ErrNotFound)
	require.Zero(t, sourceEventCount(t, f, "public.uns_stream_commit_receipt"))
	active, err := repo.NewSourceStreamRepo(f.ctx).Stream(f.ctx, f.raw.Plans[0].StreamID)
	require.NoError(t, err)
	require.Equal(t, "enabled", active.Status, "missing record data is not a deleted dependency")
	record := repo.UnsRecord{CollectionID: f.collection, ID: "sensor", Revision: 1,
		Data: json.RawMessage(`{"value":0}`), CreatedAt: 1, UpdatedAt: 1}
	require.NoError(t, f.store.UnsDB().Create(&record).Error)
	require.NoError(t, f.service.ProcessRaw(f.ctx, f.raw, f.sink))
	require.NoError(t, f.service.ProcessRaw(f.ctx, f.raw, f.sink))
	require.EqualValues(t, 1, sourceEventCount(t, f, "public.uns_sample"))
	require.EqualValues(t, 1, sourceEventCount(t, f, "public.uns_stream_commit_receipt"))
	persisted, err := repo.NewUnsMetaRepo(f.ctx).Record(f.ctx, f.collection, "sensor")
	require.NoError(t, err)
	require.JSONEq(t, string(record.Data), string(persisted.Data))
	require.Equal(t, record.Revision, persisted.Revision)
	require.Equal(t, record.UpdatedAt, persisted.UpdatedAt)
	var sample repo.UnsSample
	require.NoError(t, f.store.UnsDB().Take(&sample).Error)
	require.JSONEq(t, `{"value":7}`, string(sample.Data))
}

func TestPureSourceSampleWindowMirrorsCommittedRows(t *testing.T) {
	f := newSourceEventFixture(t, `await target.write({recordId:'sensor',sample:{value:ctx.input.value}});`)
	record := repo.UnsRecord{CollectionID: f.collection, ID: "sensor", Revision: 1,
		Data: json.RawMessage(`{"value":0}`), CreatedAt: 1, UpdatedAt: 1}
	require.NoError(t, f.store.UnsDB().Create(&record).Error)
	collection, err := repo.NewUnsMetaRepo(f.ctx).Get(f.ctx, f.collection, false, "collection")
	require.NoError(t, err)
	require.NoError(t, repo.SaveGlobalStorage(f.store.UnsDB(), repo.GlobalStoragePolicy{ID: "edge", Mode: "both", CenterID: "center", Revision: 1}))
	require.NoError(t, repo.SaveStorageSyncScope(f.store.UnsDB(), repo.StorageSyncScope{ID: "edge", Mode: "selected", CollectionIDs: []string{f.collection}, Revision: 1}))
	require.NoError(t, f.store.UnsDB().Create(&repo.StorageCollectionMapping{CollectionID: f.collection, CenterID: "center",
		TargetCollectionID: "center-target", SourceRevision: collection.Revision}).Error)

	second := f.raw
	second.MessageID = "sample-batch-mirror-second"
	second.Input.ReceivedAt++
	second.Input.Data = map[string]any{"value": 8}
	window := []RawInput{f.raw, second}
	require.True(t, f.service.ProcessRawSampleWindow(f.ctx, window, f.sink))
	require.True(t, f.service.ProcessRawSampleWindow(f.ctx, window, f.sink))
	require.EqualValues(t, 2, sourceEventCount(t, f, "public.uns_sample"))
	require.EqualValues(t, 2, sourceEventCount(t, f, "public.uns_stream_commit_receipt"))
	var outbox []repo.OutboxEvent
	require.NoError(t, f.store.UnsDB().Table("uns_collection_storage_outbox").Order("id").Find(&outbox).Error)
	require.Len(t, outbox, 2)
	for i, e := range outbox {
		var delivery repo.CollectionStorageDelivery
		require.NoError(t, json.Unmarshal(e.Payload, &delivery))
		require.Equal(t, "center-target", delivery.Policy.TargetCollectionID)
		require.Equal(t, "sample", delivery.Kind)
		var value unsmeta.IngestValue
		require.NoError(t, json.Unmarshal(delivery.Value, &value))
		require.Nil(t, value.Record)
		require.Equal(t, window[i].Input.ReceivedAt, value.Time)
	}

	// A second RAW event for the same timestamp gets its own execution receipt,
	// while the original Sample and its delivery retain their first payload.
	collision := second
	collision.MessageID = "sample-batch-mirror-collision"
	collision.Input.Data = map[string]any{"value": 100}
	require.NoError(t, f.service.ProcessRaw(f.ctx, collision, f.sink))
	require.EqualValues(t, 2, sourceEventCount(t, f, "public.uns_collection_storage_outbox"))

	require.NoError(t, f.store.UnsDB().Exec("UPDATE uns_storage_queue_budget SET max_events=2 WHERE budget_id='collection-storage'").Error)
	// Mirrored writes keep local history on queue overflow. A replay must
	// leave exactly one recovery key for the Sample missing from the outbox.
	overflow := second
	overflow.MessageID = "sample-batch-mirror-budget"
	overflow.Input.ReceivedAt++
	require.NoError(t, f.service.ProcessRaw(f.ctx, overflow, f.sink))
	require.NoError(t, f.service.ProcessRaw(f.ctx, overflow, f.sink))
	require.EqualValues(t, 3, sourceEventCount(t, f, "public.uns_sample"))
	require.EqualValues(t, 4, sourceEventCount(t, f, "public.uns_stream_commit_receipt"))
	require.EqualValues(t, 2, sourceEventCount(t, f, "public.uns_collection_storage_outbox"))
	var times []time.Time
	require.NoError(t, f.store.UnsDB().Table("public.uns_collection_storage_sample_backfill").Where("collection_id=? AND record_id=?", f.collection, "sensor").Pluck("sample_time", &times).Error)
	require.Len(t, times, 1)
	require.Equal(t, overflow.Input.ReceivedAt, times[0].UnixMilli())
}

func TestPureSourceSampleBatchCommitsOnceAndIsolatesMissingParent(t *testing.T) {
	f := newSourceEventFixture(t, `await target.write({recordId:'sensor',sample:{value:ctx.input.value}});`)
	code := fmt.Sprintf(`module.exports=api=>{
 const source=api.sources.use({id:'8101',resources:['opcua:ns=2;s=temp']});
 const target=api.uns.use({collectionId:%q,access:'write'});
 api.stream.onMessage({id:'telemetry',source,resourceRefs:['opcua:ns=2;s=temp']},async ctx=>{
   if(ctx.input.cursor===true){await api.stream.checkpoint.set({seen:ctx.input.value});}
   await target.write({recordId:ctx.input.other,sample:{value:ctx.input.value}});
 });};`, f.collection)
	def := programV2Definition(code)
	def.Name = "Second Sample stream"
	view, err := f.service.SaveStream(f.ctx, 0, 0, def)
	require.NoError(t, err)
	_, err = f.service.Deploy(f.ctx, view["id"].(int64), view["revision"].(int64), 0, 0)
	require.NoError(t, err)
	require.NoError(t, f.service.ActivateReadyProgramV2(f.ctx))
	plans, err := f.service.Plans(f.ctx)
	require.NoError(t, err)
	require.Len(t, plans, 2)
	f.raw.Plans = []ExecutionRef{plans[0].ExecutionRef, plans[1].ExecutionRef}
	records := []repo.UnsRecord{
		{CollectionID: f.collection, ID: "sensor", Data: json.RawMessage(`{}`), Revision: 1},
		{CollectionID: f.collection, ID: "other", Data: json.RawMessage(`{}`), Revision: 1},
	}
	require.NoError(t, f.store.UnsDB().Create(&records).Error)
	require.NoError(t, f.store.UnsDB().Exec(`
		CREATE TABLE sample_fixture_transactions (transaction_id xid8);
		CREATE FUNCTION record_sample_fixture_transaction() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			INSERT INTO sample_fixture_transactions VALUES (pg_current_xact_id());
			RETURN NEW;
		END $$;
		CREATE TRIGGER sample_fixture_transaction AFTER INSERT ON public.uns_sample
		    FOR EACH ROW EXECUTE FUNCTION record_sample_fixture_transaction();
		CREATE TRIGGER receipt_fixture_transaction AFTER INSERT ON public.uns_stream_commit_receipt
		    FOR EACH ROW EXECUTE FUNCTION record_sample_fixture_transaction();
	`).Error)
	f.raw.Input.Data = map[string]any{"value": 7, "other": "other"}
	require.NoError(t, f.service.ProcessRaw(f.ctx, f.raw, f.sink))
	require.NoError(t, f.service.ProcessRaw(f.ctx, f.raw, f.sink))
	require.EqualValues(t, 2, f.executor.calls.Load())
	require.EqualValues(t, 2, sourceEventCount(t, f, "public.uns_sample"))
	require.EqualValues(t, 2, sourceEventCount(t, f, "public.uns_stream_commit_receipt"))
	var transactions int64
	require.NoError(t, f.store.UnsDB().Raw("SELECT count(DISTINCT transaction_id) FROM sample_fixture_transactions").Scan(&transactions).Error)
	require.EqualValues(t, 1, transactions, "receipts and samples from both Streams use one transaction")

	f.raw.MessageID = "missing-sibling-parent"
	f.raw.Input.ReceivedAt++
	f.raw.Input.Data = map[string]any{"value": 8, "other": "missing"}
	require.ErrorIs(t, f.service.ProcessRaw(f.ctx, f.raw, f.sink), repo.ErrNotFound)
	require.EqualValues(t, 3, sourceEventCount(t, f, "public.uns_sample"))
	require.EqualValues(t, 3, sourceEventCount(t, f, "public.uns_stream_commit_receipt"))
	require.NoError(t, f.store.UnsDB().Create(&repo.UnsRecord{CollectionID: f.collection, ID: "missing", Data: json.RawMessage(`{}`), Revision: 1}).Error)
	require.NoError(t, f.service.ProcessRaw(f.ctx, f.raw, f.sink))
	require.EqualValues(t, 4, sourceEventCount(t, f, "public.uns_sample"))
	require.EqualValues(t, 4, sourceEventCount(t, f, "public.uns_stream_commit_receipt"))
	require.EqualValues(t, 5, f.executor.calls.Load(), "retry computes only the previously failed Stream")

	first, second := f.raw, f.raw
	first.MessageID, second.MessageID = "sample-pair-first", "sample-pair-second"
	first.Input.ReceivedAt += 2
	second.Input.ReceivedAt += 3
	first.Input.Data = map[string]any{"value": 16, "other": "other"}
	second.Input.Data = map[string]any{"value": 17, "other": "other"}
	require.True(t, f.service.ProcessRawSampleWindow(f.ctx, []RawInput{first, second}, f.sink))
	require.NoError(t, f.service.ProcessRaw(f.ctx, first, f.sink))
	require.NoError(t, f.service.ProcessRaw(f.ctx, second, f.sink))
	require.EqualValues(t, 8, sourceEventCount(t, f, "public.uns_sample"))
	require.EqualValues(t, 8, sourceEventCount(t, f, "public.uns_stream_commit_receipt"))
	require.NoError(t, f.store.UnsDB().Raw(`SELECT count(DISTINCT xmin::text) FROM public.uns_sample WHERE data->>'value' IN ('16','17')`).Scan(&transactions).Error)
	require.EqualValues(t, 1, transactions, "both envelopes commit with one transaction")

	first.MessageID, second.MessageID = "before-checkpoint", "checkpoint"
	first.Input.ReceivedAt += 2
	second.Input.ReceivedAt += 2
	second.Input.Data = map[string]any{"value": 18, "other": "other", "cursor": true}
	require.False(t, f.service.ProcessRawSampleWindow(f.ctx, []RawInput{first, second}, f.sink))
	require.EqualValues(t, 8, sourceEventCount(t, f, "public.uns_stream_commit_receipt"))
	require.EqualValues(t, 8, sourceEventCount(t, f, "public.uns_sample"))
	require.Zero(t, sourceEventCount(t, f, "public.uns_stream_checkpoint"))
	require.NoError(t, f.service.ProcessRaw(f.ctx, first, f.sink))
	require.NoError(t, f.service.ProcessRaw(f.ctx, second, f.sink))
	require.EqualValues(t, 12, sourceEventCount(t, f, "public.uns_sample"))
	require.EqualValues(t, 1, sourceEventCount(t, f, "public.uns_stream_checkpoint"))
}

func TestPureSourceLostResultCanBeRetried(t *testing.T) {
	f := newSourceEventFixture(t, sourceEventWrite)
	f.executor.fail = ErrUnknownResult
	require.ErrorIs(t, f.service.ProcessRaw(f.ctx, f.raw, f.sink), ErrUnavailable)
	require.Zero(t, sourceEventCount(t, f, "public.uns_stream_run"))
	require.Zero(t, sourceEventCount(t, f, "public.uns_stream_commit_receipt"))
	require.Zero(t, sourceEventCount(t, f, "public.uns_stream_checkpoint"))
	require.Zero(t, sourceEventCount(t, f, "public.uns_sample"))

	f.executor.fail = nil
	require.NoError(t, f.service.ProcessRaw(f.ctx, f.raw, f.sink))
	require.NoError(t, f.service.ProcessRaw(f.ctx, f.raw, f.sink))
	require.EqualValues(t, 2, f.executor.calls.Load())
	require.EqualValues(t, 1, sourceEventCount(t, f, "public.uns_sample"))
	var receipts int64
	require.NoError(t, f.store.UnsDB().Table("public.uns_stream_commit_receipt").
		Where("data->>'type'='programSourceCommit'").Count(&receipts).Error)
	require.EqualValues(t, 1, receipts)
}

func TestPureSourceRecordCreateWindow(t *testing.T) {
	f := newSourceEventFixture(t, `await target.write({recordId:"unit-"+ctx.input.value, mode:"create",record:{value:ctx.input.value}});`)
	raws := make([]RawInput, 16)
	for i := range raws {
		raws[i] = f.raw
		raws[i].MessageID = fmt.Sprintf("create-%d", i)
		raws[i].Input.Data = map[string]any{"value": i}
	}
	require.True(t, f.service.ProcessRawSampleWindow(f.ctx, raws, f.sink))
	require.True(t, f.service.ProcessRawSampleWindow(f.ctx, raws, f.sink))
	require.EqualValues(t, 16, sourceEventCount(t, f, "public.uns_record"))
	require.Zero(t, sourceEventCount(t, f, "public.uns_sample"))
	var n int64
	require.NoError(t, f.store.UnsDB().Raw("SELECT count(DISTINCT xmin::text) FROM public.uns_record").Scan(&n).Error)
	require.EqualValues(t, 1, n)
	observed, err := repo.NewSourceStreamRepo(f.store).ObserveStream(f.ctx, f.raw.Plans[0].StreamID, time.Now())
	require.NoError(t, err)
	require.NotNil(t, observed.Activity.LastWriteWaitMS)
	require.Equal(t, observed.Activity.LastWriteAt-f.raw.Input.ReceivedAt, *observed.Activity.LastWriteWaitMS)
	raws[0].MessageID = "extra"
	raws[0].Input.Data = map[string]any{"value": 99}
	raws[1].MessageID = "conflict"
	require.False(t, f.service.ProcessRawSampleWindow(f.ctx, raws, f.sink))
	require.EqualValues(t, 16, sourceEventCount(t, f, "public.uns_record"))
	require.EqualValues(t, 16, sourceEventCount(t, f, "public.uns_stream_commit_receipt"))
	require.NoError(t, f.service.ProcessRaw(f.ctx, raws[0], f.sink))
	require.EqualValues(t, 17, sourceEventCount(t, f, "public.uns_record"))
}

func TestPureSourceEventLogsRemainVisibleOnReplay(t *testing.T) {
	f := newSourceEventFixture(t, `api.log.info("reading sensor 17, token=example");`+sourceEventWrite)
	require.NoError(t, f.service.ProcessRaw(f.ctx, f.raw, f.sink))
	require.NoError(t, f.service.ProcessRaw(f.ctx, f.raw, f.sink))
	require.EqualValues(t, 1, sourceEventCount(t, f, "public.uns_sample"))
	runs, total, err := repo.NewSourceStreamRepo(f.ctx).Runs(f.ctx, repo.StreamRunFilter{StreamID: f.raw.Plans[0].StreamID})
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	require.Len(t, runs, 1)
	require.Contains(t, runs[0].Summary, "reading sensor 17, token=[REDACTED]")
	require.NotContains(t, runs[0].Summary, "example")
}
