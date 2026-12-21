package unsv2_test

// 验证组合查询共享聚合后，分页/空页、精确数字和响应上限仍保持原契约。
import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"backend/internal/contextx"
	"backend/internal/domain/unsmeta"
	"backend/internal/domain/unsv2"
	"backend/internal/repo"
	"github.com/stretchr/testify/require"
)

func TestComposedPageCountPrecisionAndBudget(t *testing.T) {
	a := newAppAPI(t)
	a.provision()
	for _, id := range []string{"a", "b", "c"} {
		a.apply(a.admin, 200, order(id, 1, false))
	}
	for i, amount := range []json.Number{"9007199254740993", "2"} {
		a.apply(a.admin, 200, object{"opId": "fact", "action": "record.create", "collectionId": "private", "id": []string{"one", "two"}[i], "data": object{"title": "a", "priority": amount, "done": false}})
	}
	ctx := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{"uns.read": {}}})
	query := func(page, size int, having string, wide, descending bool) (map[string]any, error) {
		selects := []object{{"field": "base.id", "as": "id"}, {"field": "facts.total", "as": "total"}, {"field": "facts.total", "as": "duplicate"}}
		if wide {
			selects = append(selects, object{"field": "base.data.note", "as": "note"})
		}
		body := object{"collectionId": "orders", "page": page, "size": size,
			"subqueries": []object{{"name": "totals", "collectionId": "private", "groupBy": []string{"base.data.title"}, "select": []object{{"field": "base.data.title", "as": "customer"}, {"field": "base.data.priority", "aggregate": "sum", "as": "total"}}}},
			"joins":      []object{{"subquery": "totals", "alias": "facts", "type": "left", "on": []object{{"left": "base.id", "right": "facts.customer"}}}}, "select": selects, "orderBy": []object{{"field": "id", "direction": "asc"}}}
		if having != "" {
			body["having"] = []object{{"field": "total", "op": having, "value": json.Number("9007199254740995")}}
		}
		if descending {
			body["orderBy"] = []object{{"field": "total", "direction": "desc"}, {"field": "id", "direction": "desc"}}
		}
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		var request unsv2.RecordQueryRequest
		require.NoError(t, unsv2.Decode(raw, &request))
		if having != "" {
			require.Equal(t, "9007199254740995", string(request.Having[0].Value))
		}
		result, err := a.svc.App.UnsV2.RecordQuery(ctx, "recordAggregate", request)
		if err != nil {
			return nil, err
		}
		return result.(map[string]any), nil
	}
	first, err := query(1, 2, "", false, false)
	require.NoError(t, err)
	require.Equal(t, int64(3), first["total"])
	list := first["list"].([]map[string]any)
	require.Len(t, list, 2)
	require.Equal(t, "a", list[0]["id"])
	require.Equal(t, json.Number("9007199254740995"), list[0]["total"])
	require.Equal(t, list[0]["total"], list[0]["duplicate"])
	require.Nil(t, list[1]["total"])
	last, err := query(2, 2, "", false, false)
	require.NoError(t, err)
	require.Equal(t, "c", last["list"].([]map[string]any)[0]["id"])
	empty, err := query(3, 2, "", false, false)
	require.NoError(t, err)
	require.Equal(t, int64(3), empty["total"])
	require.Empty(t, empty["list"])
	filtered, err := query(1, 2, "gt", false, false)
	require.NoError(t, err)
	require.Equal(t, int64(0), filtered["total"])
	require.Empty(t, filtered["list"])
	// Equality above 2^53 must not round the input condition to a neighboring integer.
	exact, err := query(1, 2, "eq", false, false)
	require.NoError(t, err)
	require.Equal(t, int64(1), exact["total"])
	require.Equal(t, "a", exact["list"].([]map[string]any)[0]["id"])
	a.apply(a.admin, 200, object{"opId": "fact-b", "action": "record.create", "collectionId": "private", "id": "three", "data": object{"title": "b", "priority": json.Number("9007199254740995"), "done": false}})
	// Equal aggregate values use an explicit descending ID tie-breaker across pages.
	descFirst, err := query(1, 1, "gte", false, true)
	require.NoError(t, err)
	require.Equal(t, int64(2), descFirst["total"])
	require.Equal(t, "b", descFirst["list"].([]map[string]any)[0]["id"])
	descLast, err := query(2, 1, "gte", false, true)
	require.NoError(t, err)
	require.Equal(t, int64(2), descLast["total"])
	require.Equal(t, "a", descLast["list"].([]map[string]any)[0]["id"])
	repeated, err := query(1, 1, "gte", false, true)
	require.NoError(t, err)
	require.Equal(t, descFirst["list"], repeated["list"])
	// Each record is below the individual limit; the projected page exceeds 8 MiB.
	data, err := json.Marshal(object{"title": "wide", "priority": 1, "done": false, "note": strings.Repeat("x", 50000)})
	require.NoError(t, err)
	require.NoError(t, repo.GetUnsConn(ctx).Exec("INSERT INTO public.uns_record(collection_id,id,data,created_at,updated_at) SELECT 'orders','wide-' || n,?::jsonb,1,1 FROM generate_series(1,200) n", string(data)).Error)
	_, err = query(1, 200, "", true, false)
	var fault *unsv2.Fault
	require.ErrorAs(t, err, &fault)
	require.Equal(t, "RESPONSE_TOO_LARGE", fault.Code)
}

func TestLookupGroupPagesOverLookupBudgets(t *testing.T) {
	a := newAppAPI(t)
	ctx := context.Background()
	// Exercise the grouped lookup with a physical declared index. Automatic
	// indexing treats a non-unique declaration as a recommendation.
	previousMode := unsmeta.AutoIndexModeOf(ctx)
	a.svc.App.UnsV2.SetAutoIndex(unsv2.AutoIndexConfig{Mode: unsv2.AutoIndexModeOff})
	t.Cleanup(func() { a.svc.App.UnsV2.SetAutoIndex(unsv2.AutoIndexConfig{Mode: previousMode}) })
	schema := object{"type": "object", "properties": object{
		"title": object{"type": "string"}, "priority": object{"type": "number"},
		"quantity": object{"type": "integer"}, "done": object{"type": "boolean"},
	}}
	for _, id := range []string{"orders", "private"} {
		doc := object{"schemaVersion": 1, "name": id, "recordSchema": schema}
		if id == "private" {
			doc["indexes"] = []object{{"paths": []string{"title", "done", "quantity"}}}
		}
		a.apply(a.admin, 200, object{"opId": id, "action": "meta.create", "kind": "collection", "id": id, "data": doc})
	}
	require.NoError(t, unsmeta.ReconcileQueryIndex(ctx))
	ready, err := unsmeta.ReadyQueryIndex(ctx, "private", "records", "title")
	require.NoError(t, err)
	require.True(t, ready, "the grouped lookup fixture requires a ready leading title index")
	db := repo.GetUnsConn(ctx)

	require.NoError(t, db.Exec(`INSERT INTO public.uns_record(collection_id,id,data,created_at,updated_at)
		SELECT 'orders', 'c' || lpad(n::text,4,'0'), jsonb_build_object('title','c' || lpad(n::text,4,'0'),'done',n<=1205,'priority',0),1,1
		FROM generate_series(1,1206) n`).Error)
	require.NoError(t, db.Exec(`INSERT INTO public.uns_record(collection_id,id,data,created_at,updated_at)
		SELECT 'private',prefix || n, jsonb_build_object('title',customer,'done',done,'quantity',period,'priority',amount),1,1
		FROM (VALUES ('old','c1205',12001,true,1,1000),('dense','c1204',10001,true,2,1),
		('recent','c1205',1,true,2,11),('tied','c1203',1,true,2,11),
		('pending','c1205',1,false,2,1000),('disabled','c1206',1,true,2,50000)) p(prefix,customer,rows,done,period,amount)
		CROSS JOIN LATERAL generate_series(1,p.rows) n`).Error)

	lookup := func(localField string, groupKey any) object {
		return object{"$lookup": object{"collectionId": "private", "localField": localField, "foreignField": "title", "as": "payments",
			"pipeline": []object{
				{"$match": object{"done": true}},
				{"$match": object{"quantity": object{"$gte": 2, "$lt": 3}}},
				{"$group": object{"_id": groupKey, "sum": object{"$sum": object{"$multiply": []any{"$priority", 2}}}, "count": object{"$count": object{}}}},
			}}}
	}
	pipeline := []object{
		{"$match": object{"done": true}},
		lookup("_id", nil),
		{"$unwind": "$payments"},
		{"$match": object{"payments.sum": object{"$gt": 20}}},
		{"$project": object{"_id": 1, "sum": "$payments.sum", "count": "$payments.count"}},
		{"$sort": []any{[]any{"sum", -1}, []any{"_id", 1}}},
	}
	first := a.query(a.admin, "records/query", object{"collectionId": "orders", "pipeline": pipeline, "page": object{"size": 2}}, 200)
	require.Equal(t, []any{
		object{"_id": "c1204", "sum": float64(20002), "count": float64(10001)},
		object{"_id": "c1203", "sum": float64(22), "count": float64(1)},
	}, first["items"])
	require.Equal(t, true, first["pageInfo"].(object)["hasMore"])
	require.EqualValues(t, 2, first["pageInfo"].(object)["nextPage"])
	last := a.query(a.admin, "records/query", object{"collectionId": "orders", "pipeline": pipeline, "page": object{"size": 2, "page": 2}}, 200)
	require.Equal(t, []any{object{"_id": "c1205", "sum": float64(22), "count": float64(1)}}, last["items"])
	require.Equal(t, false, last["pageInfo"].(object)["hasMore"])

	// 相同的主表关联键共享汇总，无匹配或缺失关联键时保留空数组。
	require.NoError(t, db.Exec(`UPDATE public.uns_record SET data=data || '{"title":"c1205"}' WHERE collection_id='orders' AND id='c0001'`).Error)
	require.NoError(t, db.Exec(`UPDATE public.uns_record SET data=data-'title' WHERE collection_id='orders' AND id='c0002'`).Error)
	repeatedKeys := a.query(a.admin, "records/query", object{"collectionId": "orders", "pipeline": []object{
		{"$match": object{"_id": object{"$in": []string{"c0001", "c0002", "c1205"}}}},
		lookup("title", "$title"),
		{"$project": object{"_id": 1, "payments": 1}},
	}}, 200)
	total := []any{object{"_id": "c1205", "sum": float64(22), "count": float64(1)}}
	require.Equal(t, []any{
		object{"_id": "c0001", "payments": total},
		object{"_id": "c0002", "payments": []any{}},
		object{"_id": "c1205", "payments": total},
	}, repeatedKeys["items"])
}
