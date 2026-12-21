package unsv2

import (
	"context"
	"encoding/json"
	"testing"

	"backend/internal/domain/unsmeta"

	assert "github.com/stretchr/testify/require"
)

func TestPipelineLookupExistsAndLegacyArrayBudget(t *testing.T) {
	store, service, ctx := batchReadFixture(t)
	stages := func(raw string) []map[string]json.RawMessage {
		t.Helper()
		var result []map[string]json.RawMessage
		assert.NoError(t, json.Unmarshal([]byte(raw), &result))
		return result
	}
	query := func(ctx context.Context, pipeline []map[string]json.RawMessage, page *PipelinePage) (map[string]any, error) {
		t.Helper()
		result, err := service.DataQuery(ctx, "records", DataQueries{Queries: []DataQuery{{
			QueryID: "test", CollectionID: "data", Pipeline: pipeline, Page: page,
		}}})
		if err != nil {
			return nil, err
		}
		return result.(map[string]any)["results"].([]map[string]any)[0], nil
	}
	const match = `{"$match":{"_id":"first"}}`
	const hit = `{"$lookup":{"collectionId":"data","localField":"_id","foreignField":"_id","as":"hit","result":"exists",
		"let":{"group":"$group","threshold":{"$literal":1}},
		"pipeline":[{"$match":{"$expr":{"$and":[{"$eq":["$group","$$group"]},{"$gt":["$value","$$threshold"]}]}}},
		{"$project":{"selected":"$value"}},{"$match":{"selected":{"$gt":1}}}]}}`
	const miss = `{"$lookup":{"collectionId":"data","localField":"_id","foreignField":"_id","as":"miss","result":"exists",
		"let":{"threshold":{"$literal":3}},
		"pipeline":[{"$match":{"$expr":{"$gt":["$value","$$threshold"]}}}]}}`
	const project = `{"$project":{"_id":1,"hit":1,"miss":1}}`
	pipeline := stages("[" + match + "," + hit + "," + miss + "," + project + "]")
	pagination := &PipelinePage{Size: 10, Mode: "offset"}
	page, err := query(ctx, pipeline, pagination)
	assert.NoError(t, err)
	assert.Equal(t, []any{map[string]any{"_id": "first", "hit": true, "miss": false}}, page["items"])

	denied := WithDataQueryFieldPolicy(ctx, func(path string, schema *unsmeta.Schema) error {
		if path == "value" {
			return pipelineError("restricted value")
		}
		return nil
	})
	_, err = query(denied, pipeline, pagination)
	assert.ErrorContains(t, err, "restricted value")

	db := store.UnsDB()
	assert.NoError(t, db.Exec(`UPDATE public.uns_record SET data=data || jsonb_build_object('padding',repeat('z',8388608))
		WHERE collection_id='data' AND id='first'`).Error)
	_, err = query(ctx, pipeline, pagination)
	var fault *Fault
	assert.ErrorAs(t, err, &fault)
	assert.Equal(t, "LOOKUP_BUDGET_EXCEEDED", fault.Code)
	assert.Contains(t, fault.Reason, "boolean lookup")
	assert.NoError(t, db.Exec(`UPDATE public.uns_record SET data=data-'padding'
		WHERE collection_id='data' AND id='first'`).Error)

	// An early, always-empty foreign filter must not make ordinary array
	// lookups bypass the existing outer row budget.
	assert.NoError(t, db.Exec(`INSERT INTO public.uns_record
		(collection_id,id,data,created_at,updated_at)
		SELECT 'data','array-limit-'||i,'{"group":"A","value":1}',1,1 FROM generate_series(1,1000) i`).Error)
	array := stages(`[{"$lookup":{"collectionId":"data","localField":"_id","foreignField":"_id","as":"items",
		"pipeline":[{"$match":{"group":"no-match"}},{"$project":{"_id":1}}]}},{"$count":"rows"}]`)
	plan, err := compileDataQueryPage(ctx, "records", DataQuery{CollectionID: "data", Pipeline: array}, nil)
	assert.NoError(t, err)
	var documents []string
	assert.ErrorContains(t, db.Raw("SELECT doc::text FROM ("+plan.sql+") result", plan.args...).Scan(&documents).Error,
		"lookup budget exceeded: outer input: 1001")
	_, err = query(ctx, array, nil)
	assert.ErrorAs(t, err, &fault)
	assert.Equal(t, "LOOKUP_BUDGET_EXCEEDED", fault.Code, fault.Message)
	assert.Contains(t, fault.Reason, "1000 outer rows")
}

func TestPipelineFilterBudgetTracksExpressionsAndFiltersSeparately(t *testing.T) {
	schema := &unsmeta.Schema{Type: "object", Properties: map[string]unsmeta.Schema{"value": {Type: "number"}}}
	match := map[string]any{"value": map[string]any{"$gt": json.Number("1")}}
	compiler := pipelineCompiler{ctx: context.Background(), nodes: 200}
	_, err := compiler.predicate(match, "p.doc", schema, 0)
	assert.NoError(t, err)
	assert.Equal(t, 203, compiler.nodes)
	assert.Equal(t, 3, compiler.filterNodes)

	compiler.filterNodes = pipelineFilterMaxNodes - 2
	_, err = compiler.predicate(match, "p.doc", schema, 0)
	assert.ErrorContains(t, err, "filter exceeds 128 nodes")
	compiler.filterNodes = 0
	compiler.nodes = pipelineExpressionMaxNodes - 2
	_, err = compiler.predicate(match, "p.doc", schema, 0)
	assert.ErrorContains(t, err, "filter exceeds 128 nodes")
}

func TestPipelineBranchAndFirstPerKeyRetainOrder(t *testing.T) {
	store, _, ctx := batchReadFixture(t)
	db := store.UnsDB()
	assert.NoError(t, db.Exec(`INSERT INTO public.uns_record(collection_id,id,data,created_at,updated_at) VALUES
		('data','a','{"group":"A","value":5}',1,1),
		('data','b','{"group":"A","value":5}',1,1),
		('data','empty','{"group":"B"}',1,1),
		('data','null','{"group":"B","value":null}',1,1)`).Error)
	run := func(raw string) (pipelinePlan, []string) {
		t.Helper()
		var stages []map[string]json.RawMessage
		assert.NoError(t, json.Unmarshal([]byte(raw), &stages))
		compiler := &pipelineCompiler{ctx: ctx}
		source, err := compiler.source("records", "data", "")
		assert.NoError(t, err)
		plan, err := compiler.compile(source, stages, 0)
		assert.NoError(t, err)
		var documents []string
		assert.NoError(t, db.Raw("SELECT doc::text FROM ("+plan.sql+") result ORDER BY ord", plan.args...).Scan(&documents).Error)
		return plan, documents
	}
	const sort = `{"$sort":[["value",-1],["_id",-1]]}`
	const group = `{"$group":{"_id":"$group","firstId":{"$first":"$_id"},"value":{"$first":"$value"}}}`
	plan, winners := run("[" + sort + "," + group + "]")
	_, control := run(`[{"$set":{"unused":true}},` + sort + "," + group + "]")
	assert.Equal(t, control, winners)
	assert.Len(t, winners, 2)
	assert.JSONEq(t, `{"_id":"A","firstId":"b","value":5}`, winners[0])
	assert.JSONEq(t, `{"_id":"B","firstId":"null","value":null}`, winners[1])
	assert.Contains(t, plan.sql, "SELECT DISTINCT ON (group_key)")

	branch, joined := run(`[{"$match":{"group":"A"}},{"$branch":[[{"$project":{"_id":1}}],[
		{"$match":{"value":5}},{"$sort":[["_id",-1]]},{"$project":{"_id":1}}]]}]`)
	assert.Contains(t, branch.sql, "AS MATERIALIZED")
	assert.Equal(t, []string{`{"_id": "a"}`, `{"_id": "b"}`, `{"_id": "first"}`, `{"_id": "b"}`, `{"_id": "a"}`}, joined)
}
