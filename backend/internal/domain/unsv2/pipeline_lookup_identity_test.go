package unsv2

import (
	"context"
	"encoding/json"
	"testing"

	"backend/internal/domain/unsmeta"

	assert "github.com/stretchr/testify/require"
)

func TestPipelineGuardedIdentityLookupMatchesLegacy(t *testing.T) {
	store, service, ctx := batchReadFixture(t)
	_, err := unsmeta.New().Save(ctx, "identity", "collection", 0, unsmeta.Document{
		Name: "Identity", RecordSchema: &unsmeta.Schema{
			Type: "object", Properties: map[string]unsmeta.Schema{"value": {Type: "number"}},
		},
	})
	assert.NoError(t, err)
	db := store.UnsDB()
	assert.NoError(t, db.Exec(`INSERT INTO public.uns_record
		(collection_id,id,data,created_at,updated_at,deleted_at) VALUES
		('data','missing','{}',1,1,NULL),
		('data','deleted','{}',1,1,NULL),
		('identity','first','{"value":7}',1,1,NULL),
		('identity','deleted','{"value":9}',1,1,now())`).Error)

	pipeline := func(children, terminal string) []map[string]json.RawMessage {
		t.Helper()
		var stages []map[string]json.RawMessage
		assert.NoError(t, json.Unmarshal([]byte(`[{"$lookup":{"collectionId":"identity",
			"localField":"_id","foreignField":"_id","as":"linked","pipeline":[`+children+`]}},`+terminal+`]`),
			&stages))
		return stages
	}
	compile := func(ctx context.Context, pipeline []map[string]json.RawMessage) (pipelinePlan, error) {
		t.Helper()
		compiler := &pipelineCompiler{ctx: ctx}
		source, err := compiler.source("records", "data", "")
		if err != nil {
			return source, err
		}
		return compiler.compile(source, pipeline, 0)
	}
	execute := func(stages []map[string]json.RawMessage) []string {
		t.Helper()
		plan, err := compile(ctx, stages)
		assert.NoError(t, err)
		var documents []string
		assert.NoError(t, db.Raw("SELECT doc::text FROM ("+plan.sql+") result ORDER BY ord", plan.args...).Scan(&documents).Error)
		return documents
	}
	const project = `{"$project":{"_id":1,"value":1}}`
	const emptyMatch = `{"$match":{}}`
	const output = `{"$project":{"_id":1,"linked":1}}`
	fast := pipeline(project, output)
	control := pipeline(emptyMatch+","+project, output)
	documents := execute(fast)
	assert.Equal(t, execute(control), documents)
	assert.Equal(t, []string{
		`{"_id": "deleted", "linked": []}`,
		`{"_id": "first", "linked": [{"_id": "first", "value": 7}]}`,
		`{"_id": "missing", "linked": []}`,
	}, documents)
	assert.Equal(t, execute(pipeline(emptyMatch, output)), execute(pipeline("", output)))
	narrow, err := compile(ctx, fast)
	assert.NoError(t, err)
	legacy, err := compile(ctx, control)
	assert.NoError(t, err)
	assert.Contains(t, narrow.sql, "_budget AS MATERIALIZED")
	assert.Contains(t, narrow.sql, "_evaluated AS MATERIALIZED")
	assert.NotContains(t, narrow.sql, "_candidates AS MATERIALIZED")
	assert.Contains(t, legacy.sql, "_candidates AS MATERIALIZED")

	restricted := WithDataQueryFieldPolicy(ctx, func(path string, _ *unsmeta.Schema) error {
		if path == "value" {
			return pipelineError("restricted identity value")
		}
		return nil
	})
	_, err = compile(restricted, fast)
	assert.ErrorContains(t, err, "restricted identity value")

	// Three parent rows divide the shared budget below 3 MiB. The narrow
	// projection fits, but the raw child must still trip the input guard.
	assert.NoError(t, db.Exec(`UPDATE public.uns_record SET data=data || jsonb_build_object('padding',repeat('x',3145728))
		WHERE collection_id='identity' AND id='first'`).Error)
	assertBudget := func(children, marker string) {
		t.Helper()
		stages := pipeline(children, `{"$count":"rows"}`)
		plan, err := compile(ctx, stages)
		assert.NoError(t, err)
		var documents []string
		assert.ErrorContains(t, db.Raw("SELECT doc::text FROM ("+plan.sql+") result", plan.args...).Scan(&documents).Error, marker)
		_, err = service.DataQuery(ctx, "records", DataQueries{Queries: []DataQuery{{
			QueryID: "guarded", CollectionID: "data", Pipeline: stages,
		}}})
		var fault *Fault
		assert.ErrorAs(t, err, &fault)
		assert.Equal(t, "LOOKUP_BUDGET_EXCEEDED", fault.Code, fault.Message)
	}
	assertBudget(project, "lookup budget exceeded: foreign input: 1")
	assertBudget(emptyMatch+","+project, "lookup budget exceeded: foreign input: 1")

	assert.NoError(t, db.Exec(`UPDATE public.uns_record SET data=data-'padding'
		WHERE collection_id='identity' AND id='first'`).Error)
	assert.NoError(t, db.Exec(`INSERT INTO public.uns_record
		(collection_id,id,data,created_at,updated_at)
		SELECT 'data','identity-limit-'||i,'{}',1,1 FROM generate_series(1,998) i`).Error)
	assertBudget(project, "lookup budget exceeded: outer input: 1001")
	assertBudget(emptyMatch+","+project, "lookup budget exceeded: outer input: 1001")
}
