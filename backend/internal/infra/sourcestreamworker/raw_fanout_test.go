package sourcestreamworker_test

// 当前 RAW 合同的真实执行器/PG 回归：同 Stream 入口有序、独立目标失败隔离、冻结结果恢复及 checkpoint 幂等。
import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"backend/internal/config"
	"backend/internal/contextx"
	"backend/internal/domain/dataingest"
	"backend/internal/domain/sourcestream"
	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
	"backend/internal/testkit"

	"github.com/stretchr/testify/require"
)

func TestProgramV2RawFanoutFrozenRecovery(t *testing.T) {
	if os.Getenv("TEST_STREAM_EXECUTOR_BINARY") == "" && os.Getenv("CAPACITY_EXECUTOR") == "" {
		t.Skip("requires prebuilt real executor for the four-slot integration")
	}
	store, dsn := testkit.NewTestDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = contextx.WithSubject(ctx, contextx.Subject{UserID: 1, ResourceKeys: map[string]struct{}{
		"uns.read": {}, "uns.write": {}, "uns.source": {}, "uns.stream.manage": {}, "uns.stream.execute": {},
	}})
	var notifications atomic.Int32
	require.NoError(t, repo.ConfigureResourceEventPublisher(store.UnsDB(), func(context.Context, string, string, []byte) error { notifications.Add(1); return nil }))
	sink, err := dataingest.New(ctx, config.DataIngestConf{Enabled: true}, dsn)
	require.NoError(t, err)
	t.Cleanup(sink.Close)
	service := sourcestream.New(nil, capacityExecutor(t, ctx), "")
	t.Cleanup(service.Close)
	service.SetProgramUNS(nil, sink)
	service.SetAsyncReady(func() bool { return true })
	require.NoError(t, service.StartProgramExecutions(ctx))
	var collections []string
	var streams, versions []int64
	for i := 0; i < 2; i++ {
		pair, err := unsmeta.New().CreateCollection(ctx, "", unsmeta.Document{Name: fmt.Sprintf("fanout-%d", i), RecordSchema: &unsmeta.Schema{Type: "object"}, SampleSchema: &unsmeta.Schema{Type: "object"}})
		require.NoError(t, err)
		collection := pair["collection"].(repo.UnsMeta).ID
		collections = append(collections, collection)
		code := fmt.Sprintf(`module.exports=api=>{const target=api.uns.use({collectionId:%q,access:"write"});
 for(const [id,offset] of [["first",0],["second",1]]) api.stream.every({id,intervalMs:1000},async ctx=>{
 const previous=await api.stream.checkpoint.get();const value=ctx.input.value+offset;
 await target.write({recordId:"sensor",record:{value},sample:{value,nonce:Math.random()}});
 await api.stream.checkpoint.set({count:previous===null?1:previous.count+1});});};`, collection)
		view, err := service.SaveStream(ctx, 0, 0, sourcestream.StreamDefinition{Name: fmt.Sprintf("fanout-%d", i), Model: sourcestream.ProgramAccess, Script: sourcestream.ScriptDefinition{Code: code, TimeoutMs: 3000}})
		require.NoError(t, err)
		id := view["id"].(int64)
		view, err = service.Deploy(ctx, id, view["revision"].(int64), 0, 0)
		require.NoError(t, err)
		streams = append(streams, id)
		versions = append(versions, view["activeVersion"].(int64))
	}
	raw := sourcestream.RawInput{MessageID: "first-fanout", Trigger: sourcestream.IntervalTrigger,
		Input: sourcestream.SourceInput{ResourceRef: "interval", ReceivedAt: time.Now().UnixMilli(), Data: map[string]any{"value": 1}}}
	for _, entry := range []string{"first", "second"} {
		for i := range streams {
			raw.Plans = append(raw.Plans, sourcestream.ExecutionRef{StreamID: streams[i], VersionID: versions[i], EntryID: entry})
		}
	}
	require.NoError(t, service.ProcessRaw(ctx, raw, sink))
	for _, collection := range collections {
		record, err := repo.NewUnsMetaRepo(ctx).Record(ctx, collection, "sensor")
		require.NoError(t, err)
		require.JSONEq(t, `{"value":2}`, string(record.Data))
		require.EqualValues(t, 2, record.Revision)
	}
	// Fail the last entry of only one Stream. A healthy sibling must finish,
	// while its failed sibling keeps the actual isolated process's frozen output.
	require.NoError(t, store.UnsDB().Exec(`CREATE FUNCTION public.reject_fanout_target() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'fanout target unavailable'; END $$`).Error)
	trigger := fmt.Sprintf(`CREATE TRIGGER reject_fanout_target BEFORE INSERT OR UPDATE ON public.uns_record FOR EACH ROW WHEN(NEW.collection_id='%s' AND NEW.data->>'value'='4') EXECUTE FUNCTION public.reject_fanout_target()`, collections[1])
	require.NoError(t, store.UnsDB().Exec(trigger).Error)
	raw.MessageID, raw.Input.Data = "retry-fanout", map[string]any{"value": 3}
	require.Error(t, service.ProcessRaw(ctx, raw, sink))
	healthy, err := repo.NewUnsMetaRepo(ctx).Record(ctx, collections[0], "sensor")
	require.NoError(t, err)
	require.JSONEq(t, `{"value":4}`, string(healthy.Data))
	r := repo.NewSourceStreamRepo(ctx)
	failedID := repo.ProgramRunIdentity(raw.MessageID, streams[1], versions[1], "second")
	task, err := r.Task(ctx, failedID)
	require.NoError(t, err)
	require.NotEqual(t, "succeeded", task.Status)
	frozen := task.Output
	require.True(t, json.Valid([]byte(frozen)))
	require.NoError(t, store.UnsDB().Exec(`DROP TRIGGER reject_fanout_target ON public.uns_record; DROP FUNCTION public.reject_fanout_target()`).Error)
	require.NoError(t, service.ProcessRaw(ctx, raw, sink))
	require.NoError(t, service.ProcessRaw(ctx, raw, sink))
	task, err = r.Task(ctx, failedID)
	require.NoError(t, err)
	require.Equal(t, frozen, task.Output, "recovery must not rerun Math.random or the program")
	require.Equal(t, "succeeded", task.Status)
	var samples, unique int64
	require.NoError(t, store.UnsDB().Model(&repo.UnsSample{}).Count(&samples).Error)
	require.NoError(t, store.UnsDB().Raw(`SELECT count(DISTINCT id) FROM public.uns_sample`).Scan(&unique).Error)
	require.EqualValues(t, 8, samples)
	require.Equal(t, samples, unique)
	require.EqualValues(t, 8, notifications.Load())
	for i, stream := range streams {
		record, err := repo.NewUnsMetaRepo(ctx).Record(ctx, collections[i], "sensor")
		require.NoError(t, err)
		require.EqualValues(t, 4, record.Revision)
		for _, entry := range []string{"first", "second"} {
			cursor, err := r.ProgramCheckpoint(ctx, stream, entry)
			require.NoError(t, err)
			require.EqualValues(t, 2, cursor.Revision)
			require.JSONEq(t, `{"count":2}`, string(cursor.Value))
		}
	}
}
