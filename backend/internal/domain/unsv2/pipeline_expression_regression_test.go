package unsv2

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"backend/internal/domain/unsmeta"
	"backend/internal/testkit"
	assert "github.com/stretchr/testify/require"
)

func TestPipelineJSONProjectionReusePlan(t *testing.T) {
	schema := &unsmeta.Schema{Type: "object", Properties: map[string]unsmeta.Schema{
		"note": {Type: "string"},
	}}
	source := pipelinePlan{sql: "SELECT doc,ord FROM source", schema: schema}
	project := func(raw string) string {
		t.Helper()
		var fields map[string]any
		assert.NoError(t, decodeNumberJSON([]byte(raw), &fields))
		compiler := &pipelineCompiler{ctx: context.Background()}
		plan, err := compiler.project(source, fields, true)
		assert.NoError(t, err)
		return plan.sql
	}
	sql := project(`{
		"strict":{"$jsonExtractString":{"input":"$note","path":["field"]}},
		"text":{"$jsonExtractText":{"input":"$note","path":["field"]}},
		"repeated":{"$jsonExtractString":{"input":"$note","path":["field"]}}
	}`)
	assert.Equal(t, 1, strings.Count(sql, "expression string budget exceeded:"))
	assert.Equal(t, 1, strings.Count(sql, "jsonb_extract_path(parsed.value,"))
	assert.Equal(t, 1, strings.Count(sql, "jsonb_extract_path_text(parsed.value,"))
	sql = project(`{
		"conditional":{"$cond":[false,{"$jsonExtractText":{"input":"$note","path":["a"]}},"kept"]},
		"fallback":{"$ifNull":["kept",{"$jsonExtractText":{"input":"$note","path":["b"]}}]}
	}`)
	assert.NotContains(t, sql, "projection_json_")
}

func TestPipelineMembershipLiteralBinding(t *testing.T) {
	schema := &unsmeta.Schema{Type: "object", Properties: map[string]unsmeta.Schema{"name": {Type: "string"}}}
	values := make([]any, 10001)
	for i := range values {
		values[i] = fmt.Sprintf("technology-%d", i)
	}
	expr := map[string]any{"$in": []any{"$name", map[string]any{"$literal": values}}}
	compiler := &pipelineCompiler{ctx: context.Background()}
	compiled, err := compiler.expression(expr, "doc", schema, 0)
	assert.NoError(t, err)
	assert.Len(t, compiled.args, 1)
	assert.Equal(t, 3, compiler.nodes)
	assert.NotContains(t, compiled.sql, "technology-")
	assert.Equal(t, "boolean", compiled.schema.Type)

	typed, err := compiler.expression(map[string]any{"$literal": []any{"site", "$technology"}}, "doc", schema, 0)
	assert.NoError(t, err)
	assert.Equal(t, "array", typed.schema.Type)
	assert.Equal(t, "string", typed.schema.Items.Type)
	assert.Equal(t, []any{`["site","$technology"]`}, typed.args)
}

func TestPipelineExpressionAndCollationPostgres(t *testing.T) {
	nativeEdgeTestProduct(t)
	store, _ := testkit.NewTestDB(t)
	ctx := graphContext("uns.read")
	metadata := unsmeta.New()
	service := New(metadata, nil)
	t.Cleanup(service.Close)
	schema := &unsmeta.Schema{Type: "object", Properties: map[string]unsmeta.Schema{
		"rank": {Type: "integer"}, "label": {Type: "string"}, "note": {Type: "string"}, "legacy": {Type: "string"},
	}}
	_, err := metadata.Save(ctx, "expressions", "collection", 0, unsmeta.Document{Name: "Expressions", RecordSchema: schema})
	assert.NoError(t, err)
	rows := []struct {
		id   string
		data string
	}{
		{"a-compose", `{"rank":2,"label":"가","note":"{\"key\":\"01\",\"exact\":9007199254740993}","legacy":"{\"encoded\":\"🚧\\u0000\"}"}`},
		{"b-decompose", `{"rank":2,"label":"가","note":"{\"key\":\"01\"}"}`},
		{"c-null", `{"rank":1,"label":null,"note":"{\"key\":null}"}`},
		{"d-missing", `{"rank":1,"note":"{}"}`},
	}
	for _, row := range rows {
		assert.NoError(t, store.UnsDB().Exec(`INSERT INTO public.uns_record(collection_id,id,data,created_at,updated_at)
		VALUES ('expressions',?,?::jsonb,1,1)`, row.id, row.data).Error)
	}
	request := func(pipeline string, size int) (any, error) {
		body := fmt.Sprintf(`{"collectionId":"expressions","pipeline":%s,"page":{"size":%d}}`, pipeline, size)
		return service.novaRecordOperation(ctx, "aggregate", []byte(body))
	}
	query := func(t *testing.T, pipeline string, size int) []map[string]any {
		t.Helper()
		result, err := request(pipeline, size)
		assert.NoError(t, err)
		data, err := json.Marshal(result)
		assert.NoError(t, err)
		var decoded struct{ Items []map[string]any }
		assert.NoError(t, json.Unmarshal(data, &decoded))
		return decoded.Items
	}
	t.Run("JSON extraction, typed membership and distinct", func(t *testing.T) {
		items := query(t, `[
		{"$match":{"_id":"a-compose"}},
		{"$project":{"_id":0,
		  "encoded":{"$jsonExtractString":{"input":"$legacy","path":["encoded"],"encoding":"hex"}},
		  "exact":{"$jsonExtractText":{"input":"$note","path":["exact"]}},
		  "normalized":{"$normalizeUnicode":{"input":" Ａ ﬃ ","form":"NFKC"}},
		  "defaultTrim":{"$trim":{"input":"  "}},
		  "nullTrim":{"$trim":{"input":"  ","emptyAsNull":true}},
		  "match":{"$in":["$rank",{"$literal":[2,3]}]},
		  "lazy":{"$ifNull":["kept",{"$jsonExtractString":{"input":"invalid JSON","path":["a"]}}]}
		}}]`, 20)
		assert.Equal(t, []map[string]any{{
			"encoded": "f09f9aa700", "exact": "9007199254740993", "normalized": " A ffi ",
			"defaultTrim": "", "nullTrim": nil, "match": true, "lazy": "kept",
		}}, items)
		items = query(t, `[
		{"$group":{"_id":null,
		   "distinct":{"$countDistinct":{"$jsonExtractString":{"input":"$note","path":["key"]}}},
		   "present":{"$count":{}}}}
		]`, 20)
		assert.Equal(t, []map[string]any{{"_id": nil, "distinct": float64(1), "present": float64(4)}}, items)
	})

	t.Run("binary and optional ICU paging", func(t *testing.T) {
		ids := func(items []map[string]any) []string {
			values := make([]string, 0, len(items))
			for _, item := range items {
				values = append(values, item["_id"].(string))
			}
			return values
		}
		sort := func(collation string, after []any) string {
			suffix := ""
			if after != nil {
				cursor, err := json.Marshal(after)
				assert.NoError(t, err)
				suffix = `,"after":` + string(cursor)
			}
			return fmt.Sprintf(`[{"$sort":{"by":[["rank",-1],["label",1,%q],["_id",1,"binary"]]%s}}]`, collation, suffix)
		}
		assert.Equal(t, []string{"b-decompose", "a-compose", "c-null", "d-missing"}, ids(query(t, sort("binary", nil), 4)))
		var available bool
		assert.NoError(t, store.UnsDB().Raw("SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_collation WHERE collprovider='i')").Scan(&available).Error)
		if available {
			want := []string{"a-compose", "b-decompose", "c-null", "d-missing"}
			assert.Equal(t, want, ids(query(t, sort("unicode-en-US", nil), 4)))
			var anchor []any
			for _, id := range want {
				items := query(t, sort("unicode-en-US", anchor), 1)
				assert.Equal(t, []string{id}, ids(items))
				anchor = []any{items[0]["rank"], items[0]["label"], items[0]["_id"]}
			}
			assert.Empty(t, query(t, sort("unicode-en-US", anchor), 1))
			items := query(t, `[{"$match":{"_id":"a-compose"}},{"$project":{"_id":0,
				"lower":{"$toLower":{"input":"İΟΣ","collation":"unicode-en-US"}}}}]`, 1)
			assert.Equal(t, []map[string]any{{"lower": "i\u0307ος"}}, items)
			assert.NoError(t, store.UnsDB().Exec("ALTER COLLATION public.tier0_unicode_en_us RENAME TO locale_test_saved").Error)
		}
		_, err := request(sort("unicode-en-US", nil), 2)
		var fault *Fault
		assert.ErrorAs(t, err, &fault)
		assert.Equal(t, "DEPENDENCY_UNAVAILABLE", fault.Code)
		assert.Len(t, query(t, `[{"$sort":[["_id",1]]}]`, 4), 4)
	})
}
