package sourcestream

// 验证不同点的首次补丁字段不同时，批量读取仍保留历史字段、显式 null 和精确数值。
import (
	"encoding/json"
	"fmt"
	"testing"

	"backend/internal/repo"
	"github.com/stretchr/testify/require"
)

func TestCollectorWindowMergesHeterogeneousPatches(t *testing.T) {
	f := newSourceEventFixture(t, `await target.write({recordId:ctx.input.id,mode:"upsert",record:ctx.input.patch,
        sample:{value:1},time:ctx.input.time});`)
	for _, id := range []string{"a", "b"} {
		require.NoError(t, f.store.UnsDB().Create(&repo.UnsRecord{CollectionID: f.collection, ID: id, Revision: 7, CreatedAt: 1, UpdatedAt: 1,
			Data: json.RawMessage(`{"current":0,"unit":"bar","operator":{"counter":9007199254740993}}`)}).Error)
	}
	stamp := f.raw.Input.ReceivedAt
	input := func(n int, id string, patch map[string]any) RawInput {
		r := f.raw
		r.MessageID = fmt.Sprintf("mixed-fields-%d", n)
		r.Input.Data = map[string]any{"id": id, "patch": patch, "time": stamp + int64(n)}
		return r
	}
	require.True(t, f.service.ProcessRawSampleWindow(f.ctx, []RawInput{
		input(1, "a", map[string]any{"current": 1, "unit": nil}),
		input(2, "b", map[string]any{"current": 2, "state": "running"}),
		input(3, "a", map[string]any{"state": "held"}),
	}, f.sink))
	var got []struct {
		ID, Unit, Counter, Current, State string
		Revision                          int64
	}
	require.NoError(t, f.store.UnsDB().Raw(`SELECT id, data->'unit' AS unit, data#>>'{operator,counter}' AS counter,
		data->>'current' AS current, data->>'state' AS state,revision FROM uns_record WHERE collection_id=? ORDER BY id`, f.collection).Scan(&got).Error)
	require.Len(t, got, 2)
	require.Equal(t, "9007199254740993", got[0].Counter)
	require.Equal(t, "9007199254740993", got[1].Counter)
	require.Equal(t, "null", got[0].Unit)
	require.Equal(t, `"bar"`, got[1].Unit)
	require.Equal(t, "1", got[0].Current)
	require.Equal(t, "2", got[1].Current)
	require.Equal(t, "held", got[0].State)
	require.Equal(t, "running", got[1].State)
	require.EqualValues(t, 9, got[0].Revision)
	require.EqualValues(t, 8, got[1].Revision)
}

// A legacy point is cleaned once, then only a metadata edit may advance its Record revision.
func TestCollectorWindowOnlyChangesPointMetadataWhenNeeded(t *testing.T) {
	f := newSourceEventFixture(t, `await target.write({recordId:'point',mode:"upsert",record:{name:ctx.input.name},
		unset:["current","quality"],sample:{value:ctx.input.value},time:ctx.input.time,quality:"Good"});`)
	db := f.store.UnsDB()
	require.NoError(t, db.Create(&repo.UnsRecord{CollectionID: f.collection, ID: "point", Data: json.RawMessage(`{"name":"P","current":{"value":0},"quality":"Good","unit":"bar"}`), Revision: 3, CreatedAt: 1, UpdatedAt: 1}).Error)
	input := func(i int, name string) RawInput {
		r := f.raw
		r.MessageID = fmt.Sprintf("point-reading-%d", i)
		r.Input.Data = map[string]any{"name": name, "value": i, "time": r.Input.ReceivedAt + int64(i)}
		return r
	}
	require.True(t, f.service.ProcessRawSampleWindow(f.ctx, []RawInput{input(1, "P"), input(2, "P")}, f.sink))
	check := func(expected int64, name string) string {
		row, err := repo.NewUnsMetaRepo(f.ctx).Record(f.ctx, f.collection, "point")
		require.NoError(t, err)
		require.Equal(t, expected, row.Revision)
		require.JSONEq(t, fmt.Sprintf(`{"name":%q,"unit":"bar"}`, name), string(row.Data))
		var xmin string
		require.NoError(t, db.Raw(`SELECT xmin::text FROM uns_record WHERE collection_id=? AND id='point'`, f.collection).Scan(&xmin).Error)
		return xmin
	}
	xmin := check(4, "P")
	require.True(t, f.service.ProcessRawSampleWindow(f.ctx, []RawInput{input(3, "P"), input(4, "P")}, f.sink))
	require.Equal(t, xmin, check(4, "P"))
	require.True(t, f.service.ProcessRawSampleWindow(f.ctx, []RawInput{input(5, "Pressure"), input(6, "Pressure")}, f.sink))
	check(5, "Pressure")
	require.EqualValues(t, 6, sourceEventCount(t, f, "public.uns_sample"))
}
