package unsv2

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"backend/internal/contextx"

	assert "github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestNarrowRecordPagePreservesSortedWindow(t *testing.T) {
	store, s, ctx := batchReadFixture(t)
	db := store.UnsDB()
	assert.NoError(t, db.Exec(`
		INSERT INTO public.uns_record(collection_id,id,data,revision,created_at,updated_at,deleted_at) VALUES
		('data','a','{"value":2,"group":"A"}',1,1,1,NULL),
		('data','b','{"value":3,"group":"A"}',1,1,1,NULL),
		('data','c','{"group":"A"}',1,1,1,NULL),
		('data','d','{"value":null,"group":"A"}',1,1,1,NULL),
		('data','deleted','{"value":5,"group":"A"}',1,1,1,now()),
		('data','other','{"value":4,"group":"B"}',1,1,1,NULL)`).Error)

	var statements []string
	const callback = "test:narrow-record-page"
	assert.NoError(t, db.Callback().Row().After("gorm:row").Register(callback, func(tx *gorm.DB) {
		statement := tx.Statement.SQL.String()
		if strings.Contains(statement, "public.uns_record") {
			statements = append(statements, statement)
		}
	}))
	t.Cleanup(func() { assert.NoError(t, db.Callback().Row().Remove(callback)) })

	stages := []map[string]json.RawMessage{
		{"$match": json.RawMessage(`{"group":"A"}`)},
		{"$sort": json.RawMessage(`[["value",-1],["_id",-1]]`)},
		{"$skip": json.RawMessage(`1`)},
		{"$limit": json.RawMessage(`3`)},
		{"$project": json.RawMessage(`{"_id":1,"value":1}`)},
	}
	// A value-preserving $set forces the established pipeline path.
	ordinary := append([]map[string]json.RawMessage{stages[0], {"$set": json.RawMessage(`{"value":"$value"}`)}}, stages[1:]...)
	read := func(stages []map[string]json.RawMessage, page int) map[string]any {
		t.Helper()
		result, err := s.DataQuery(ctx, "records", DataQueries{Queries: []DataQuery{{
			QueryID: "test", CollectionID: "data", Pipeline: stages,
			Page: &PipelinePage{Size: 2, Mode: "offset", Page: page},
		}}})
		assert.NoError(t, err)
		return result.(map[string]any)["results"].([]map[string]any)[0]
	}
	first := read(stages, 1)
	assert.Equal(t, read(ordinary, 1), first)
	assert.Equal(t, []any{
		map[string]any{"_id": "first", "value": json.Number("2")},
		map[string]any{"_id": "a", "value": json.Number("2")},
	}, first["items"])
	assert.Equal(t, read(ordinary, 2), read(stages, 2))
	assert.Contains(t, statements[0], "SELECT b.collection_id,b.id,")
	assert.Contains(t, statements[0], "page_keys.id")
	assert.Contains(t, statements[0], "CROSS JOIN LATERAL")
	assert.NotContains(t, statements[1], "page_keys")
}

func TestProjectedFindKeepsCursorMetadataAndLegacyBudget(t *testing.T) {
	store, s, ctx := batchReadFixture(t)
	s.SetQueryCursorSecret("projected-find-test")
	db := store.UnsDB()
	assert.NoError(t, db.Exec(`
		INSERT INTO public.uns_record(collection_id,id,data,revision,created_at,updated_at) VALUES
		('data','missing','{"group":"A"}',2,3,4),
		('data','null','{"value":null,"group":"A"}',5,6,7)`).Error)

	read := func(cursor string) (map[string]any, error) {
		t.Helper()
		body, err := json.Marshal(map[string]any{
			"collectionId": "data", "limit": 2, "projection": map[string]any{"value": 1}, "cursor": cursor,
		})
		assert.NoError(t, err)
		result, err := s.Execute(ctx, "recordFind", body)
		if err != nil {
			return nil, err
		}
		return result.(map[string]any), nil
	}
	first, err := read("")
	assert.NoError(t, err)
	docs := first["items"].([]*RecordDocument)
	assert.Len(t, docs, 2)
	assert.Equal(t, "first", docs[0].ID)
	assert.JSONEq(t, `{"value":2}`, string(docs[0].Data))
	assert.Equal(t, "missing", docs[1].ID)
	assert.JSONEq(t, `{}`, string(docs[1].Data))
	cursor := first["pageInfo"].(map[string]any)["nextCursor"].(string)
	last, err := read(cursor)
	assert.NoError(t, err)
	nullDoc := last["items"].([]*RecordDocument)[0]
	assert.Equal(t, "null", nullDoc.ID)
	assert.EqualValues(t, 5, nullDoc.Revision)
	assert.JSONEq(t, `{"value":null}`, string(nullDoc.Data))

	// The omitted field is large only after Go's required JSON escaping.
	// A narrow wire DTO must not bypass the legacy standalone envelope limit.
	assert.NoError(t, db.Exec(`UPDATE public.uns_record SET data=jsonb_set(data,'{group}',to_jsonb(repeat('<',1500000))) WHERE collection_id='data' AND id='first'`).Error)
	_, err = read("")
	var fault *Fault
	assert.ErrorAs(t, err, &fault)
	assert.Equal(t, "RESPONSE_TOO_LARGE", fault.Code)
}

func TestRawRecordAggregatePreservesEncodedResponse(t *testing.T) {
	store, s, ctx := batchReadFixture(t)
	enable := WithRecordJSONResponse(ctx)
	assert.NoError(t, store.UnsDB().Exec(`
		UPDATE public.uns_record SET data=jsonb_build_object('value',9007199254740993,'group',?::text)
		WHERE collection_id='data' AND id='first'`, "<>&\u2028").Error)
	request := []byte(`{"collectionId":"data","pipeline":[{"$project":{"_id":1,"value":1,"group":1}}],"page":{"size":1}}`)
	batch := []byte(`{"queries":[{"id":"aggregate","op":"aggregate","collectionId":"data","pipeline":[{"$project":{"_id":1,"value":1,"group":1}}],"page":{"size":1}}]}`)
	tests := []struct {
		name string
		body []byte
	}{
		{"recordAggregatePipeline", request},
		{"recordQueryBatch", batch},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			legacy, err := s.Execute(ctx, test.name, test.body)
			assert.NoError(t, err)
			fast, err := s.Execute(enable, test.name, test.body)
			assert.NoError(t, err)
			legacyWire, err := json.Marshal(legacy)
			assert.NoError(t, err)
			fastWire, err := json.Marshal(fast)
			assert.NoError(t, err)
			assert.JSONEq(t, string(legacyWire), string(fastWire))
			assert.Len(t, fastWire, len(legacyWire))
			assert.Contains(t, string(fastWire), "9007199254740993")
			item := func(result any) any {
				out := result.(map[string]any)
				if test.name == "recordQueryBatch" {
					out = out["results"].(map[string]any)["aggregate"].(map[string]any)["data"].(map[string]any)
				}
				return out["items"].([]any)[0]
			}
			assert.IsType(t, map[string]any{}, item(legacy))
			assert.IsType(t, json.RawMessage{}, item(fast))
		})
	}
	mcp := contextx.WithSubject(ctx, contextx.Subject{MCPRestricted: true})
	assert.False(t, useRawAggregateResult(WithRecordJSONResponse(mcp), novaRecordRequest{}))

	// Both serialization paths count escaped output, even when the database
	// row and its lookahead fit the raw scan budget.
	assert.NoError(t, store.UnsDB().Exec(`UPDATE public.uns_record SET data=jsonb_set(data,'{group}',to_jsonb(repeat('<',1500000))) WHERE collection_id='data' AND id='first'`).Error)
	for _, test := range tests {
		for _, readCtx := range []context.Context{ctx, enable} {
			_, err := s.Execute(readCtx, test.name, test.body)
			var fault *Fault
			assert.ErrorAs(t, err, &fault)
			assert.Equal(t, "RESPONSE_TOO_LARGE", fault.Code)
		}
	}
}
