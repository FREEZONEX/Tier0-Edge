package unsv2

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"testing"
	"time"

	"backend/internal/contextx"
	"backend/internal/domain/unsmeta"
	"backend/internal/testkit"
	check "github.com/stretchr/testify/require"
)

func TestRecordSampleSchemaQueries(t *testing.T) {
	nativeEdgeTestProduct(t)
	testkit.NewTestDB(t)
	ctx := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{"uns.read": {}}})
	metadata := unsmeta.New()
	service := New(metadata, nil)
	t.Cleanup(service.Close)
	table := "typed-points"
	doc := unsmeta.Document{Name: "Points", RecordSchema: &unsmeta.Schema{Type: "object"}, SampleSchema: &unsmeta.Schema{Type: "object"}, SampleSchemaMode: unsmeta.RecordSampleSchemaMode}
	_, err := metadata.Save(ctx, table, "collection", 0, doc)
	check.NoError(t, err)
	stamp := time.Now().UnixMilli()
	points := []struct {
		id, kind string
		value    any
	}{{"temp", "number", 18.5}, {"speed", "integer", 3}, {"running", "boolean", true}}
	for _, p := range points {
		schema := unsmeta.Schema{Type: "object", Properties: map[string]unsmeta.Schema{"value": {Type: p.kind}}}
		_, err := metadata.SaveRecord(ctx, table, p.id, 0, map[string]any{"sampleSchema": schema})
		check.NoError(t, err)
		_, err = metadata.AppendSamples(ctx, table, []unsmeta.SampleInput{{RecordID: p.id, Time: stamp, Quality: "good", Data: map[string]any{"value": p.value}}})
		check.NoError(t, err)
	}
	find := []byte(fmt.Sprintf(`{"collectionId":"typed-points","from":%d,"to":%d,"recordIds":["running"],"filter":{"value":true},"projection":{"value":1}}`, stamp-1, stamp+1))
	result, err := service.novaSampleOperation(ctx, "sample.find", find)
	check.NoError(t, err)
	items := result.(map[string]any)["items"].([]any)
	check.Len(t, items, 1)
	check.JSONEq(t, `{"value":true}`, string(items[0].(SampleDocument).Data))
	group := json.RawMessage(`[{"$group":{"_id":null,"sum":{"$sum":"$value"}}}]`)
	query := map[string]any{"collectionId": table, "from": stamp - 1, "to": stamp + 1, "recordIds": []string{"temp", "speed"}, "pipeline": group}
	aggregate := func() (any, error) {
		raw, err := json.Marshal(query)
		check.NoError(t, err)
		return service.novaSampleOperation(ctx, "sample.aggregate", raw)
	}
	result, err = aggregate()
	check.NoError(t, err)
	raw, err := json.Marshal(result.(map[string]any)["items"])
	check.NoError(t, err)
	check.JSONEq(t, `[{"_id":null,"sum":21.5}]`, string(raw))
	query["recordIds"] = []string{"temp", "running"}
	_, err = aggregate()
	check.ErrorContains(t, err, "unknown field")
	delete(query, "recordIds")
	_, err = aggregate()
	check.ErrorContains(t, err, "unknown field")
	result, err = service.novaSampleOperation(ctx, "sample.find", []byte(fmt.Sprintf(`{"collectionId":"typed-points","from":%d,"to":%d}`, stamp-1, stamp+1)))
	check.NoError(t, err)
	check.Len(t, result.(map[string]any)["items"], 3)
	bucket := novaSampleRequest{CollectionID: table, RecordIDs: []string{"temp", "speed"}, From: stamp - 1, To: stamp + 1, Bucket: "1s", Fields: []string{"value"}, Limit: 2}
	result, err = service.novaSampleBuckets(ctx, bucket, doc)
	check.NoError(t, err)
	check.Len(t, result.(map[string]any)["series"], 2)
	bucket.RecordIDs[1] = "running"
	_, err = service.novaSampleBuckets(ctx, bucket, doc)
	check.ErrorContains(t, err, "numeric business data")
	trend := Query{CollectionID: table, RecordIDs: []string{"temp"}, TimeRange: &TimeRange{From: stamp - 1, To: stamp + 1}, Mode: "trend", FieldPath: []string{"value"}}
	res, err := samplesQuery(ctx, trend)
	check.NoError(t, err)
	check.Equal(t, 18.5, *res["points"].([]sampleTrendPoint)[0].Value)
	trend.RecordIDs[0] = "running"
	_, err = samplesQuery(ctx, trend)
	check.ErrorContains(t, err, "numeric field")

	t.Run("series validates all requested records on every page", func(t *testing.T) {
		request := novaSampleRequest{CollectionID: table, From: stamp - 1, To: stamp + 1, ResultFormat: "series",
			Pipeline: []map[string]json.RawMessage{{"$group": json.RawMessage(`{"_id":{"recordId":"$_meta.recordId"},"total":{"$sum":"$value"}}`)}},
			Page:     &PipelinePage{Size: 1}}
		for page, point := range []string{"temp", "speed"} {
			request.Page.Page = page + 1
			request.RecordIDs = []string{"temp", "running"}
			raw, err := json.Marshal(request)
			check.NoError(t, err)
			_, err = service.novaSampleOperation(ctx, "sample.aggregate", raw)
			check.ErrorContains(t, err, "unknown field")

			request.RecordIDs = []string{"temp", "speed"}
			raw, err = json.Marshal(request)
			check.NoError(t, err)
			out, err := service.novaSampleOperation(ctx, "sample.aggregate", raw)
			check.NoError(t, err)
			series, err := json.Marshal(out.(map[string]any)["items"])
			check.NoError(t, err)
			var rows []struct{ RecordID string }
			check.NoError(t, json.Unmarshal(series, &rows))
			check.Len(t, rows, 1)
			check.Equal(t, point, rows[0].RecordID)
		}
		// The series API accepts a requested identity set larger than a page or a SQL bind list.
		request.RecordIDs = []string{"temp"}
		for i := range 65535 {
			request.RecordIDs = append(request.RecordIDs, "missing-"+strconv.Itoa(i))
		}
		request.Page.Page = 1
		raw, err := json.Marshal(request)
		check.NoError(t, err)
		_, err = service.novaSampleOperation(ctx, "sample.aggregate", raw)
		check.NoError(t, err)
	})
}
