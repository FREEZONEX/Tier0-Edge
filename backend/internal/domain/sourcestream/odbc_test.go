package sourcestream

import (
	"encoding/json"
	"testing"

	"backend/internal/infra/odbc"
	"backend/internal/infra/oracleread"
	"backend/internal/streamexec"

	"github.com/stretchr/testify/require"
)

func TestODBCBindingBoundary(t *testing.T) {
	def := SourceDefinition{Protocol: EdgeSQL, RuntimeLocation: "local", Name: "Test", Endpoint: "odbc://Read_DB", SQL: &SQLConnection{}}
	require.NoError(t, def.Validate())
	require.True(t, def.connectionOnlySQL())
	for _, ep := range []string{"odbc://a:10", "odbc://read/d", "odbc://read?", "odbc://u@read", "odbc://dsn;Driver=x", "odbc://012345678901234567890123456789012"} {
		bad := def
		bad.Endpoint = ep
		require.Error(t, bad.Validate(), ep)
	}
	acq := map[string]json.RawMessage{"queries": json.RawMessage(`{"tags":"SELECT id,label FROM samples WHERE id > ? ORDER BY id"}`)}
	read, err := programAcquiredSource(def, []string{"sql:tags"}, acq)
	require.NoError(t, err)
	require.NotEmpty(t, read.streamQueries)
	_, err = programAcquiredSource(def, []string{"sql:tags"}, map[string]json.RawMessage{"queries": json.RawMessage(`{"tags":"call delete_all()"}`)})
	require.Error(t, err)
	def.SQL.UpdateTargets = map[string]odbc.UpdateTarget{"label": {Table: "samples", Columns: []string{"label"}, Keys: []string{"id"}}}
	def.SQL.InsertTargets = map[string]oracleread.InsertTarget{"add": {Table: "samples", Columns: []string{"id", "label"}}}
	def.SQL.Procedures = map[string]odbc.Procedure{"apply": {Procedure: "apply_label", Parameters: []string{"label"}}}
	require.NoError(t, def.Validate())
	require.False(t, def.connectionOnlySQL())
	_, err = programAcquiredSource(def, []string{"sql:tags"}, acq)
	require.Error(t, err)
	targets := sqlInsertResources(def)
	require.Len(t, targets, 3)
	for _, tt := range []struct{ ref, input string }{
		{"sql-update:label", `{"row":{"id":1,"label":"A"}}`},
		{"sql-insert:add", `{"rows":[{"id":2,"label":null}]}`},
		{"sql-call:apply", `{"parameters":{"label":"ok"}}`},
	} {
		r := sqlConfiguredResource(def, tt.ref)
		require.NotNil(t, r)
		require.Equal(t, []string{"source.write"}, programV2NativeActions(def, r))
		call := streamexec.ProgramCall{Kind: "source.write", ResourceRef: tt.ref, Input: json.RawMessage(tt.input)}
		arg, err := programV2Operation(def, r, call)
		require.NoError(t, err)
		require.True(t, arg.(odbc.Operation).Write())
		call.Input = json.RawMessage(`{"row":{"id":1},"sql":"DROP TABLE unexpected"}`)
		_, err = programV2Operation(def, r, call)
		require.Error(t, err)
	}
	require.Nil(t, sqlConfiguredResource(def, "sql-update:unknown"))
	def.SQL.Queries = map[string]string{"q": "select 1"}
	require.Error(t, def.Validate())
	def.SQL.Queries = nil
	def.Endpoint = "postgresql://localhost:5432/plant"
	require.Error(t, def.Validate())
}
