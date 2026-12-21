package sourcestream

// 验证有历史 Record 的采集窗口保留自定义字段、版本、时间戳冲突及整批回滚语义。
import (
	"encoding/json"
	"fmt"
	"testing"

	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
	"github.com/stretchr/testify/require"
)

func TestCollectorWindowMergesRecordsAndPreservesHistory(t *testing.T) {
	f := newSourceEventFixture(t, `await target.write({mode:"upsert",recordId:ctx.input.id,
		record:{current:ctx.input.value}, sample:{value:ctx.input.value}, time:ctx.input.time});`)
	for _, id := range []string{"a", "b"} {
		require.NoError(t, f.store.UnsDB().Create(&repo.UnsRecord{CollectionID: f.collection, ID: id,
			Revision: 5, CreatedAt: 1, UpdatedAt: 2, Data: json.RawMessage(`{"label":"operator","current":1}`)}).Error)
	}
	stamp := f.raw.Input.ReceivedAt
	raw := func(id string, value int, sequence int, sampleTime int64) RawInput {
		r := f.raw
		r.MessageID = fmt.Sprintf("record-window-%d-%s", sequence, id)
		r.Input.Data = map[string]any{"id": id, "value": value, "time": sampleTime}
		return r
	}
	revision := func(id string, want int64, value int) {
		t.Helper()
		row, err := repo.NewUnsMetaRepo(f.ctx).Record(f.ctx, f.collection, id)
		require.NoError(t, err)
		require.Equal(t, want, row.Revision)
		require.EqualValues(t, 1, row.CreatedAt)
		require.JSONEq(t, fmt.Sprintf(`{"label":"operator","current":%d}`, value), string(row.Data))
	}
	require.True(t, f.service.ProcessRawSampleWindow(f.ctx, []RawInput{raw("a", 2, 1, stamp), raw("b", 1, 1, stamp)}, f.sink))
	revision("a", 6, 2)
	revision("b", 5, 1)
	// Two new inputs collide with just one existing Sample time.
	second := []RawInput{raw("a", 3, 2, stamp), raw("b", 4, 2, stamp+1)}
	require.True(t, f.service.ProcessRawSampleWindow(f.ctx, second, f.sink))
	require.True(t, f.service.ProcessRawSampleWindow(f.ctx, second, f.sink))
	revision("a", 7, 3)
	revision("b", 6, 4)
	require.EqualValues(t, 3, sourceEventCount(t, f, "public.uns_sample"))
	var first string
	require.NoError(t, f.store.UnsDB().Raw("SELECT data->>'value' FROM uns_sample WHERE collection_id=? AND record_id='a'", f.collection).Scan(&first).Error)
	require.Equal(t, "2", first)

	queued := []RawInput{raw("a", 7, 4, stamp+2), raw("a", 8, 5, stamp+2), raw("a", 8, 6, stamp+3), raw("b", 9, 4, stamp+3)}
	require.True(t, f.service.ProcessRawSampleWindow(f.ctx, queued, f.sink))
	revision("a", 9, 8)
	revision("b", 7, 9)
	require.EqualValues(t, 6, sourceEventCount(t, f, "public.uns_sample"))
	require.NoError(t, f.store.UnsDB().Raw("SELECT data->>'value' FROM uns_sample WHERE collection_id=? AND record_id='a' AND time=to_timestamp(?/1000.0)", f.collection, stamp+2).Scan(&first).Error)
	require.Equal(t, "7", first)
	var revisions []int
	require.NoError(t, f.store.UnsDB().Raw("SELECT revision FROM uns_record_change WHERE collection_id=? AND record_id='a' ORDER BY seq", f.collection).Scan(&revisions).Error)
	require.Equal(t, []int{5, 6, 7, 8, 9}, revisions)

	// Conflicting windows cannot overwrite a Source-managed Record or commit
	// the sibling Sample/receipt before falling back to ordered execution.
	require.NoError(t, f.store.UnsDB().Exec("UPDATE uns_record SET source_id='8101' WHERE collection_id=? AND id='b'", f.collection).Error)
	require.False(t, f.service.ProcessRawSampleWindow(f.ctx, []RawInput{raw("a", 5, 3, stamp+2), raw("b", 6, 3, stamp+2)}, f.sink))
	revision("a", 9, 8)
	require.EqualValues(t, 6, sourceEventCount(t, f, "public.uns_sample"))
	require.EqualValues(t, 8, sourceEventCount(t, f, "public.uns_stream_commit_receipt"))
}

func TestCollectorWindowProtectsStoredPointSchema(t *testing.T) {
	f := newSourceEventFixture(t, `await target.write({mode:"upsert",recordId:ctx.input.id,
		record:{sampleSchema:ctx.input.schema},sample:{value:ctx.input.value},time:ctx.input.time});`)
	doc, err := repo.NewUnsMetaRepo(f.ctx).Get(f.ctx, f.collection, false, "collection")
	require.NoError(t, err)
	var table unsmeta.Document
	require.NoError(t, json.Unmarshal(doc.Data, &table))
	table.SampleSchemaMode = unsmeta.RecordSampleSchemaMode
	table.SampleSchema = &unsmeta.Schema{Type: "object", Properties: map[string]unsmeta.Schema{"value": {Type: "string"}}}
	_, err = unsmeta.New().Save(f.ctx, f.collection, "collection", doc.Revision, table)
	require.NoError(t, err)
	raw := func(sequence int64, id, kind string, value any) RawInput {
		r := f.raw
		r.MessageID = fmt.Sprintf("typed-window-%d-%s", sequence, id)
		r.Input.Data = map[string]any{"id": id, "value": value, "time": r.Input.ReceivedAt + sequence,
			"schema": map[string]any{"type": "object", "properties": map[string]any{"value": map[string]any{"type": kind}}}}
		return r
	}
	require.True(t, f.service.ProcessRawSampleWindow(f.ctx, []RawInput{raw(1, "a", "number", 1), raw(1, "b", "number", 2)}, f.sink))
	// The Table default accepts strings. Both Records override it with numbers and already have history.
	require.False(t, f.service.ProcessRawSampleWindow(f.ctx, []RawInput{raw(2, "a", "number", 3), raw(2, "b", "string", "changed")}, f.sink))
	require.EqualValues(t, 2, sourceEventCount(t, f, "public.uns_sample"))
	require.EqualValues(t, 2, sourceEventCount(t, f, "public.uns_stream_commit_receipt"))
	record, err := repo.NewUnsMetaRepo(f.ctx).Record(f.ctx, f.collection, "b")
	require.NoError(t, err)
	require.EqualValues(t, 1, record.Revision)
	require.JSONEq(t, `{"sampleSchema":{"type":"object","properties":{"value":{"type":"number"}}}}`, string(record.Data))
}
