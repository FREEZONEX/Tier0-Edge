package unsv2_test

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"backend/internal/repo"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestRecordQueryBatchHTTPKeyScope(t *testing.T) {
	a := newAppAPI(t)
	key, _ := a.provision()
	a.apply(key, 200, order("first", 1, false))
	out := a.post(key, "records:queryBatch", object{"queries": []object{{"id": "allowed", "op": "get", "collectionId": "orders", "ids": []string{"first"}}, {"id": "invalid", "op": "count", "collectionId": "orders", "unknown": true}}}, 200)
	results := out["results"].(map[string]any)
	require.Equal(t, true, results["allowed"].(map[string]any)["ok"])
	denied, _ := a.dataKey("write-only", "uns.write")
	a.post(denied, "records:queryBatch", object{"queries": []object{{"id": "denied", "op": "count", "collectionId": "private"}}}, 403)
	require.Equal(t, false, results["invalid"].(map[string]any)["ok"])
}

func TestRecordQueryBatchHTTPScopedGatePermissions(t *testing.T) {
	a := newAppAPI(t)
	key, _ := a.provision()
	a.apply(key, 200, order("first", 1, false))
	query := func(guardCollection, targetCollection string) object {
		return a.post(key, "records:queryBatch", object{
			"scope": object{"idsFrom": "ids", "requireEmpty": "guard", "minIds": 1, "maxIds": 20},
			"queries": []object{
				{"id": "ids", "op": "find", "collectionId": "orders", "limit": 20, "projection": object{"_id": 1}},
				{"id": "guard", "op": "find", "collectionId": guardCollection, "filter": object{"_id": object{"$like": "blocked-%"}}, "limit": 1, "projection": object{"_id": 1}},
				{"id": "result", "op": "aggregate", "collectionId": targetCollection, "pipeline": []object{
					{"$match": object{"_id": object{"$in": []string{"$batch.recordIds"}}}}, {"$project": object{"_id": 1}},
				}},
			},
		}, 200)["results"].(object)
	}
	allowed := query("orders", "orders")["result"].(object)
	require.Equal(t, true, allowed["ok"])
	require.Equal(t, []any{object{"_id": "first"}}, allowed["data"].(object)["items"])

	blocked := query("missing", "orders")
	require.Equal(t, false, blocked["guard"].(object)["ok"])
	require.Equal(t, "CONDITION_FAILED", blocked["result"].(object)["error"].(object)["code"])
	require.Equal(t, false, query("orders", "missing")["result"].(object)["ok"])
}

func TestRecordQueryBatchGroupsDirectlyFromRecordFields(t *testing.T) {
	a := newAppAPI(t)
	const collection = "sap-evidence"
	a.post(a.admin, "metadata", object{"kind": "collection", "id": collection, "data": object{
		"name": "SAP evidence", "recordSchema": object{"type": "object", "properties": object{
			"matchedSiteId": object{"type": "string"}, "batchId": object{"type": "string"},
		}},
	}}, 200)
	db := repo.GetUnsConn(context.Background())
	// Include a legacy JSON null beside an absent optional batch key. Neither
	// that distinction nor the insertion order may change the grouping result.
	require.NoError(t, db.Exec(`
		INSERT INTO public.uns_record (collection_id,id,data,revision,created_at,updated_at,deleted_at) VALUES
		(?, 'd', '{"matchedSiteId":"site-1"}', 4, 40, 40, NULL),
		(?, 'b', '{"matchedSiteId":"site-1","batchId":"batch-a"}', 2, 20, 20, NULL),
		(?, 'a', '{"matchedSiteId":"site-1","batchId":"batch-a"}', 1, 10, 10, NULL),
		(?, 'c', '{"matchedSiteId":"site-1","batchId":null}', 3, 30, 30, NULL),
		(?, 'e', '{"matchedSiteId":"site-2","batchId":"unselected"}', 1, 50, 50, NULL),
		(?, 'f', '{"matchedSiteId":"site-1","batchId":"deleted"}', 1, 60, 60, now())`,
		collection, collection, collection, collection, collection, collection).Error)

	var statements []string
	const callback = "test:record-group-input"
	require.NoError(t, db.Callback().Row().After("gorm:row").Register(callback, func(tx *gorm.DB) {
		if statement := tx.Statement.SQL.String(); strings.Contains(statement, "AS group_key") {
			statements = append(statements, statement)
		}
	}))
	t.Cleanup(func() { require.NoError(t, db.Callback().Row().Remove(callback)) })

	match := object{"$match": object{"matchedSiteId": object{"$in": []string{"site-1", `site-"\{,}`}}}}
	group := object{"$group": object{"_id": "$batchId"}}
	orderedGroup := object{"$group": object{
		"_id": "$batchId", "firstId": object{"$first": "$_id"}, "lastId": object{"$last": "$_id"},
		"firstRevision": object{"$first": "$_meta.revision"}, "lastCollection": object{"$last": "$_meta.collectionId"},
	}}
	wrap := object{"$set": object{"unused": true}}
	query := func(id string, pipeline ...object) object {
		return object{"id": id, "op": "aggregate", "collectionId": collection, "pipeline": pipeline}
	}
	out := a.post(a.admin, "records:queryBatch", object{"queries": []object{
		query("stamp", match, group),
		query("wrappedStamp", match, wrap, group),
		query("ordered", match, orderedGroup),
		query("wrappedOrdered", match, wrap, orderedGroup),
	}}, 200)
	results := out["results"].(object)
	items := func(id string) []any {
		t.Helper()
		result := results[id].(object)
		require.Equal(t, true, result["ok"], "%s: %v", id, result["error"])
		return result["data"].(object)["items"].([]any)
	}
	require.ElementsMatch(t, []any{object{"_id": "batch-a"}, object{"_id": nil}}, items("stamp"))
	require.Equal(t, items("wrappedStamp"), items("stamp"))
	require.ElementsMatch(t, []any{
		object{"_id": "batch-a", "firstId": "a", "lastId": "b", "firstRevision": float64(1), "lastCollection": collection},
		object{"_id": nil, "firstId": "c", "lastId": "d", "firstRevision": float64(3), "lastCollection": collection},
	}, items("ordered"))
	require.Equal(t, items("wrappedOrdered"), items("ordered"))
	require.Len(t, statements, 4)
	require.Contains(t, statements[0], "SELECT DISTINCT")
	require.Contains(t, statements[0], "jsonb_extract_path(b.data,'batchId')")
	require.NotContains(t, statements[0], "b.data || jsonb_build_object")
	require.Contains(t, statements[1], "b.data || jsonb_build_object")
}

func TestRecordAggregateExplainHTTP(t *testing.T) {
	a := newAppAPI(t)
	key, _ := a.provision()
	a.apply(key, 200, order("first", 1, false), order("second", 2, false))
	path := "collections/orders/records:explain"
	pipeline := []object{{"$sort": [][]any{{"priority", 1}}}}
	page := object{"size": 1}
	aggregate := a.post(key, "collections/orders/records:aggregate", object{"pipeline": pipeline, "page": page}, 200)
	cursor := aggregate["pageInfo"].(map[string]any)["nextCursor"]
	require.NotEmpty(t, cursor)

	var statements []string
	db := repo.GetUnsConn(context.Background())
	require.NoError(t, db.Callback().Row().After("gorm:row").Register("test:record-aggregate-explain", func(tx *gorm.DB) {
		statement := tx.Statement.SQL.String()
		if strings.Contains(statement, "public.uns_record") {
			statements = append(statements, statement)
		}
	}))
	page["cursor"] = cursor
	a.post(key, "collections/orders/records:aggregate", object{"pipeline": pipeline, "page": page}, 200)
	require.Len(t, statements, 1)
	actual := statements[0]
	statements = nil
	out := a.post(key, path, object{"op": "aggregate", "pipeline": pipeline, "page": page}, 200)
	require.Equal(t, []string{"EXPLAIN (FORMAT JSON) " + actual}, statements)
	require.Equal(t, "aggregate", out["op"])
	require.Equal(t, false, out["writesCommitted"])
	require.Equal(t, false, out["executionGuaranteed"])
	require.Contains(t, out["plan"], "Plan")
	for _, field := range []string{"matchedCount", "sampleIds", "capped"} {
		require.NotContains(t, out, field)
	}
	legacy := a.post(key, path, object{"limit": 1}, 200)
	require.EqualValues(t, 1, legacy["matchedCount"])
	require.Equal(t, true, legacy["capped"])

	a.post(key, path, object{"op": "aggregate", "pipeline": []object{}, "page": page}, 422)
	a.post(key, path, object{"op": "aggregate", "pipeline": []object{}, "count": object{}}, 422)
	denied, _ := a.dataKey("no-read", "uns.write")
	a.post(denied, "collections/private/records:explain", object{"op": "aggregate", "pipeline": []object{}}, 403)
	for _, stage := range []object{
		{"$lookup": object{"collectionId": "private", "localField": "_id", "foreignField": "_id", "as": "other"}},
		{"$unionWith": object{"collectionId": "private"}},
	} {
		a.post(denied, path, object{"op": "aggregate", "pipeline": []object{stage}}, 403)
	}
}

func TestCloudRecordSampleSyncHTTP(t *testing.T) {
	a := newAppAPI(t)
	a.post(a.admin, "metadata", object{"kind": "collection", "id": "sync", "data": object{"name": "Sync", "recordSchema": object{"type": "object", "properties": object{"value": object{"type": "number"}}}, "sampleSchema": object{"type": "object", "properties": object{"value": object{"type": "number"}}}}}, 200)
	a.post(a.admin, "collections/sync/records", object{"id": "r", "data": object{"value": 1}}, 200)
	body := object{"collectionId": "sync", "filter": object{}, "update": object{"$inc": object{"value": 1}}, "idempotencyKey": "http-range"}
	out := a.post(a.admin, "records:updateManyAtomic", body, 200)
	require.EqualValues(t, 1, out["modifiedCount"])
	out = a.post(a.admin, "records:updateManyAtomic", body, 200)
	require.Equal(t, true, out["replayed"])
	out = a.post(a.admin, "collections/sync/records:find", object{"count": object{"max": 1}}, 200)
	require.Contains(t, out, "total")
	out = a.post(a.admin, "collections/sync/records:aggregate", object{"pipeline": []object{{"$group": object{"_id": nil, "sum": object{"$sum": "$value"}}}}, "count": object{}}, 200)
	require.Contains(t, out, "total")
	base := time.Now().UnixMilli()
	a.post(a.admin, "collections/sync/records/r/samples", object{"dryRun": false, "items": []object{
		{"time": base, "data": object{"value": 2}},
		{"time": base - 2, "data": object{"value": 3}},
		{"time": base - 1, "data": object{"value": 4}},
	}}, 200)
	a.post(a.admin, "collections/sync/records", object{"id": "q", "data": object{"value": 1}}, 200)
	a.post(a.admin, "collections/sync/records/q/samples", object{"dryRun": false, "items": []object{{"time": base + 100, "data": object{"value": 5}}}}, 200)
	recordIDs := []string{"r"}
	for i := 0; i < 2000; i++ {
		recordIDs = append(recordIDs, fmt.Sprintf("missing-%04d", i))
	}
	recordIDs = append(recordIDs, "q")
	var sampleQueries atomic.Int32
	countSamples := func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), "uns_sample") {
			sampleQueries.Add(1)
		}
	}
	db := repo.GetUnsConn(context.Background())
	require.NoError(t, db.Callback().Row().After("gorm:row").Register("test:latest-sample-select", countSamples))
	require.NoError(t, db.Callback().Query().After("gorm:query").Register("test:latest-sample-select", countSamples))
	out = a.post(a.admin, "collections/sync/samples:latest", object{"recordIds": recordIDs}, 200)
	require.EqualValues(t, 1, sampleQueries.Load())
	series := out["series"].([]any)
	require.Len(t, series, len(recordIDs))
	for i, row := range series {
		require.Equal(t, recordIDs[i], row.(map[string]any)["recordId"])
		if i > 0 && i < len(series)-1 {
			require.Nil(t, row.(map[string]any)["sample"])
		}
	}
	require.EqualValues(t, base, series[0].(map[string]any)["sample"].(map[string]any)["time"])
	require.EqualValues(t, base+100, series[len(series)-1].(map[string]any)["sample"].(map[string]any)["time"])
	a.post(a.admin, "collections/sync/samples:latest", object{"recordIds": []string{}}, 422)
	a.post(a.admin, "collections/sync/samples:latest", object{"recordIds": []string{"r", "r"}}, 422)
	ctx := context.Background()
	_, writeKey, err := repo.NewAPIKeyRepo(ctx).CreateAPIKey(ctx, "samples-write", 1, 1, "full_access", "external", "personal", []string{"uns.write"})
	require.NoError(t, err)
	a.post(writeKey, "collections/sync/samples:latest", object{"recordIds": recordIDs}, 403)
	require.EqualValues(t, 1, sampleQueries.Load())
	out = a.post(a.admin, "collections/sync/samples:deleteExact", object{"samples": []object{{"recordId": "r", "time": base}}}, 200)
	require.EqualValues(t, 1, out["deletedCount"])
}

// Cloud addresses a Sample by {recordId,id,time}. Every read returns the id, it
// round-trips into deleteExact, and an id that contradicts its time is absent.
func TestSampleIDRoundTripHTTP(t *testing.T) {
	a := newAppAPI(t)
	schema := object{"type": "object", "properties": object{"value": object{"type": "number"}}}
	a.post(a.admin, "metadata", object{"kind": "collection", "id": "ids", "data": object{"name": "IDs", "recordSchema": schema, "sampleSchema": schema}}, 200)
	a.post(a.admin, "collections/ids/records", object{"id": "r", "data": object{"value": 1}}, 200)
	stamp := time.Now().UnixMilli()
	first, second := strconv.FormatInt(stamp, 10), strconv.FormatInt(stamp+1, 10)
	a.post(a.admin, "collections/ids/records/r/samples", object{"dryRun": false, "items": []object{
		{"time": stamp, "data": object{"value": 2}}, {"time": stamp + 1, "data": object{"value": 3}},
	}}, 200)
	found := a.post(a.admin, "collections/ids/samples:find", object{"recordIds": []string{"r"}, "from": stamp, "to": stamp + 2}, 200)
	ids := []any{}
	for _, item := range found["items"].([]any) {
		ids = append(ids, item.(map[string]any)["id"])
	}
	require.ElementsMatch(t, []any{first, second}, ids)
	latest := a.post(a.admin, "collections/ids/samples:latest", object{"recordIds": []string{"r"}}, 200)
	require.Equal(t, second, latest["series"].([]any)[0].(map[string]any)["sample"].(map[string]any)["id"])
	a.post(a.admin, "collections/ids/samples:deleteExact", object{"samples": []object{{"recordId": "r", "time": stamp}, {"recordId": "r", "id": first, "time": stamp}}}, 422)
	out := a.post(a.admin, "collections/ids/samples:deleteExact", object{"samples": []object{{"recordId": "r", "id": second, "time": stamp}}}, 200)
	require.EqualValues(t, 0, out["deletedCount"])
	require.EqualValues(t, 1, out["missingCount"])
	out = a.post(a.admin, "collections/ids/samples:deleteExact", object{"samples": []object{
		{"recordId": "r", "id": first, "time": stamp}, {"recordId": "r", "id": "other", "time": stamp + 1},
	}}, 200)
	require.EqualValues(t, 1, out["deletedCount"])
	require.EqualValues(t, 1, out["missingCount"])
	out = a.post(a.admin, "collections/ids/samples:deleteExact", object{"samples": []object{{"recordId": "r", "time": stamp + 1}}}, 200)
	require.EqualValues(t, 1, out["deletedCount"])
}

func TestSampleAggregateHTTPStatisticsAndTimeOrder(t *testing.T) {
	a := newAppAPI(t)
	schema := object{"type": "object", "properties": object{"value": object{"type": "number"}}}
	a.post(a.admin, "metadata", object{"kind": "collection", "id": "stats", "data": object{
		"name": "Statistics", "recordSchema": schema, "sampleSchema": schema,
	}}, 200)
	a.post(a.admin, "collections/stats/records", object{"id": "point", "data": object{}}, 200)
	// This UTC instant is midnight in Asia/Shanghai. Rows arrive out of order,
	// including two samples at each end of the first local day.
	start := time.Date(2026, 11, 12, 16, 0, 0, 0, time.UTC).UnixMilli()
	day := (24 * time.Hour).Milliseconds()
	a.post(a.admin, "collections/stats/records/point/samples", object{"dryRun": false, "items": []object{
		{"time": start + 6, "quality": "good", "data": object{"value": 2.5}},
		{"time": start + 5, "quality": "good", "data": object{"value": 3}},
		{"time": start + 1, "quality": "good", "data": object{"value": 7.5}},
		{"time": start, "quality": "good", "data": object{}},
		{"time": start - 1, "quality": "good", "data": object{"value": 100}},
		{"time": start + 10, "quality": "bad", "data": object{"value": 500}},
		{"time": start + day, "quality": "good", "data": object{}},
		{"time": start + 2*day, "quality": "good", "data": object{"value": 100}},
	}}, 200)
	timeBucket := object{"$dateTrunc": object{"date": "$_meta.time", "unit": "day", "timezone": "Asia/Shanghai"}}
	groupKey := object{"recordId": "$_meta.recordId", "day": timeBucket}
	match := object{"$match": object{"_meta.quality": "good"}}
	statistics := []object{match, {"$group": object{
		"_id": groupKey, "sum": object{"$sum": "$value"}, "count": object{"$count": object{}},
		"min": object{"$min": "$value"}, "max": object{"$max": "$value"}, "avg": object{"$avg": "$value"},
	}}, {"$sort": [][]any{{"_id.day", -1}}}}
	var groupSQL atomic.Value
	db := repo.GetUnsConn(context.Background())
	require.NoError(t, db.Callback().Row().After("gorm:row").Register("test:sample-group-sql", func(tx *gorm.DB) {
		if query := tx.Statement.SQL.String(); strings.Contains(query, "GROUP BY g.group_key") {
			groupSQL.Store(query)
		}
	}))
	request := object{"recordIds": []string{"point"}, "from": start, "to": start + 2*day, "pipeline": statistics}
	out := a.post(a.admin, "collections/stats/samples:aggregate", request, 200)
	require.Equal(t, []any{
		object{"_id": object{"recordId": "point", "day": float64(start + day)}, "sum": 0.0, "count": 1.0, "min": nil, "max": nil, "avg": nil},
		object{"_id": object{"recordId": "point", "day": float64(start)}, "sum": 13.0, "count": 4.0, "min": 2.5, "max": 7.5, "avg": 13.0 / 3},
	}, out["items"])
	require.Equal(t, false, out["pageInfo"].(object)["hasMore"])
	require.NotNil(t, groupSQL.Load())
	require.Contains(t, groupSQL.Load(), "date_trunc('day',b.time,'Asia/Shanghai')")
	require.NotContains(t, groupSQL.Load(), "b.data || jsonb_build_object")
	request["pipeline"] = append([]object{{"$set": object{"derived": "$value"}}}, statistics...)
	require.Equal(t, out, a.post(a.admin, "collections/stats/samples:aggregate", request, 200))
	require.Contains(t, groupSQL.Load(), "b.data || jsonb_build_object")

	request["pipeline"] = []object{match, {"$group": object{
		"_id": groupKey, "first": object{"$first": "$value"}, "last": object{"$last": "$value"},
		"firstTime": object{"$first": "$_meta.time"}, "lastTime": object{"$last": "$_meta.time"},
	}}, {"$sort": [][]any{{"_id.day", 1}}}}
	out = a.post(a.admin, "collections/stats/samples:aggregate", request, 200)
	require.Equal(t, []any{
		object{"_id": object{"recordId": "point", "day": float64(start)}, "first": nil, "last": 2.5, "firstTime": float64(start), "lastTime": float64(start + 6)},
		object{"_id": object{"recordId": "point", "day": float64(start + day)}, "first": nil, "last": nil, "firstTime": float64(start + day), "lastTime": float64(start + day)},
	}, out["items"])

	request["pipeline"] = []object{match, {"$sort": [][]any{{"_meta.time", -1}}}, {"$group": object{
		"_id": "$_meta.recordId", "first": object{"$first": "$_meta.time"}, "last": object{"$last": "$_meta.time"},
		"min": object{"$min": "$value"}, "max": object{"$max": "$value"}, "avg": object{"$avg": "$value"},
	}}}
	out = a.post(a.admin, "collections/stats/samples:aggregate", request, 200)
	require.Equal(t, []any{object{"_id": "point", "first": float64(start + day), "last": float64(start), "min": 2.5, "max": 7.5, "avg": 13.0 / 3}}, out["items"])

	request["to"] = start + 3*day
	request["pipeline"] = []object{match, {"$group": object{
		"_id": groupKey, "pop": object{"$stdDevPop": "$value"}, "samp": object{"$stdDevSamp": "$value"},
	}}, {"$sort": [][]any{{"_id.day", 1}}}}
	out = a.post(a.admin, "collections/stats/samples:aggregate", request, 200)
	deviations := out["items"].([]any)
	require.Len(t, deviations, 3)
	require.InDelta(t, math.Sqrt(91.0/18), deviations[0].(object)["pop"], 1e-12)
	require.InDelta(t, math.Sqrt(91.0/12), deviations[0].(object)["samp"], 1e-12)
	require.Equal(t, object{"_id": object{"recordId": "point", "day": float64(start + day)}, "pop": nil, "samp": nil}, deviations[1])
	require.Equal(t, object{"_id": object{"recordId": "point", "day": float64(start + 2*day)}, "pop": 0.0, "samp": nil}, deviations[2])
}

func TestSampleAggregateHTTPSeries(t *testing.T) {
	a := newAppAPI(t)
	schema := object{"type": "object", "properties": object{"value": object{"type": "number"}}}
	a.post(a.admin, "metadata", object{"kind": "collection", "id": "hourly", "data": object{
		"name": "Hourly", "recordSchema": schema, "sampleSchema": schema,
	}}, 200)
	a.post(a.admin, "collections/hourly/records", object{"id": "empty-point", "data": object{}}, 200)
	const recordCount, hourCount = 40, 7 * 24
	start := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	end := start.Add(hourCount * time.Hour)
	db := repo.GetUnsConn(context.Background())
	require.NoError(t, db.Exec(`
		INSERT INTO public.uns_record(collection_id,id,data,revision,created_at,updated_at)
		SELECT 'hourly','point-'||lpad(point::text, 2, '0'),'{}',1,0,0
		FROM generate_series(1, ?) AS point`, recordCount).Error)
	require.NoError(t, db.Exec(`
		INSERT INTO public.uns_sample(collection_id,record_id,time,received_at,data)
		SELECT 'hourly','point-'||lpad(point::text, 2, '0'),
		       ?::timestamptz+(hour*interval '1 hour'),?::timestamptz,
		       jsonb_build_object('value',point*1000+hour)
		FROM generate_series(1, ?) AS point CROSS JOIN generate_series(0, ?) AS hour`,
		start, end, recordCount, hourCount-1).Error)
	ids := make([]string, 0, recordCount)
	for point := recordCount; point >= 1; point-- {
		ids = append(ids, fmt.Sprintf("point-%02d", point))
	}
	pipeline := []object{{"$group": object{
		"_id":   object{"recordId": "$_meta.recordId", "hour": object{"$dateTrunc": object{"date": "$_meta.time", "unit": "hour"}}},
		"value": object{"$last": "$value"},
	}}, {"$sort": [][]any{{"_id.hour", 1}}}}
	request := object{"resultFormat": "series", "recordIds": ids, "from": start.UnixMilli(), "to": end.UnixMilli(), "pipeline": pipeline, "page": object{"size": recordCount}}
	out := a.post(a.admin, "collections/hourly/samples:aggregate", request, 200)
	require.Equal(t, false, out["pageInfo"].(object)["hasMore"])
	series := out["items"].([]any)
	require.Len(t, series, recordCount)
	for index, entry := range series {
		record := entry.(object)
		require.Equal(t, ids[index], record["recordId"])
		buckets := record["items"].([]any)
		require.Len(t, buckets, hourCount)
		for hour, row := range buckets {
			require.Equal(t, object{
				"_id":   object{"recordId": ids[index], "hour": float64(start.Add(time.Duration(hour) * time.Hour).UnixMilli())},
				"value": float64((recordCount-index)*1000 + hour),
			}, row)
		}
	}

	// Series pagination counts requested point IDs, including a point with no samples.
	request["recordIds"] = []string{ids[2], "empty-point", ids[0]}
	request["page"] = object{"size": 2}
	out = a.post(a.admin, "collections/hourly/samples:aggregate", request, 200)
	require.Equal(t, []any{series[2], object{"recordId": "empty-point", "items": []any{}}}, out["items"])
	require.Equal(t, true, out["pageInfo"].(object)["hasMore"])
	require.EqualValues(t, 2, out["pageInfo"].(object)["nextPage"])
	request["page"] = object{"size": 2, "page": 2}
	out = a.post(a.admin, "collections/hourly/samples:aggregate", request, 200)
	require.Equal(t, []any{series[0]}, out["items"])
	require.Equal(t, false, out["pageInfo"].(object)["hasMore"])

	request["page"] = object{"size": recordCount}
	for _, invalidIDs := range []any{nil, []string{}, []string{ids[0], ids[0]}, []string{"not a valid id"}} {
		request["recordIds"] = invalidIDs
		a.post(a.admin, "collections/hourly/samples:aggregate", request, 422)
	}
	delete(request, "recordIds")
	a.post(a.admin, "collections/hourly/samples:aggregate", request, 422)
	request["recordIds"] = ids
	request["page"] = object{"size": recordCount, "mode": "cursor"}
	a.post(a.admin, "collections/hourly/samples:aggregate", request, 422)
	request["page"] = object{"size": recordCount}
	request["pipeline"] = []object{{"$group": object{"_id": "$_meta.recordId", "value": object{"$max": "$value"}}}}
	a.post(a.admin, "collections/hourly/samples:aggregate", request, 422)
	request["pipeline"] = pipeline
	request["resultFormat"] = "rows"
	a.post(a.admin, "collections/hourly/samples:aggregate", request, 422)
	request["resultFormat"] = "unknown"
	a.post(a.admin, "collections/hourly/samples:aggregate", request, 422)
}
