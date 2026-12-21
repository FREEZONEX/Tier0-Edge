package sourcestream

// 使用独立真实 PG 复现 SQL effects 吞掉驱动错误；验证原诊断、unknown 优先级和幂等不重放。
import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"strconv"
	"testing"

	"backend/internal/contextx"
	"backend/internal/repo"
	"backend/internal/streamexec"
	"backend/internal/testkit"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestProgramV2SQLCallPreservesDriverFailure(t *testing.T) {
	for _, journalFails := range []bool{false, true} {
		t.Run(strconv.FormatBool(journalFails), func(t *testing.T) {
			store, dsn := testkit.NewTestDB(t)
			endpoint, err := url.Parse(dsn)
			require.NoError(t, err)
			password, _ := endpoint.User.Password()
			credential := Credential{Kind: "basic", Username: endpoint.User.Username(), Secret: password}
			endpoint.User = nil
			endpoint.RawQuery = ""
			endpoint.Scheme = "postgresql"
			ctx := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, ResourceKeys: map[string]struct{}{"uns.read": {}, "uns.source": {}, "uns.source.manage": {}, "uns.stream.execute": {}}})
			service := New(nil, nil, base64.StdEncoding.EncodeToString(make([]byte, 32)))
			defer service.Close()
			definition := SourceDefinition{Name: "SQL native effect", Protocol: EdgeSQL, Endpoint: endpoint.String(), RuntimeLocation: "local", SQL: &SQLConnection{TLSMode: "disable", Queries: map[string]string{"sample": "SELECT value FROM native_effect_missing"}}}
			created, err := service.CreateSource(ctx, definition, 0)
			require.NoError(t, err)
			sourceID := created["id"].(int64)
			_, err = service.SaveCredential(ctx, sourceID, created["revision"].(int64), credential, "")
			require.NoError(t, err)
			repository := repo.NewSourceStreamRepo(ctx)
			source, err := repository.Source(ctx, sourceID)
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal([]byte(source.Document), &definition))
			run := repo.StreamRun{ID: "sql-native-effect", StreamID: sourceID, VersionID: sourceID + 100, EntryID: "run", Model: "program", Status: "processing", Summary: `{}`}
			reserved, err := repository.ReserveRun(ctx, run)
			require.NoError(t, err)
			require.True(t, reserved)
			if journalFails {
				require.NoError(t, store.UnsDB().Exec(`CREATE FUNCTION reject_native_effect_finish() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'effect journal fixture unavailable' USING ERRCODE='P9001'; END $$; CREATE TRIGGER reject_native_effect_finish BEFORE UPDATE ON uns_stream_effect FOR EACH ROW WHEN (NEW.status='unknown') EXECUTE FUNCTION reject_native_effect_finish()`).Error)
			}
			call := streamexec.ProgramCall{ID: 1, Kind: "source.read", SourceID: strconv.FormatInt(sourceID, 10), ResourceRef: "sql:sample"}
			_, err = service.programV2SQLCall(ctx, source, definition, call, run.ID, run.EntryID)
			require.ErrorIs(t, err, ErrUnknownResult)
			var original *pgconn.PgError
			require.ErrorAs(t, err, &original)
			require.Equal(t, "42P01", original.Code)
			detail := NativeErrorInfo(err)
			require.Equal(t, "42P01", detail.Code)
			require.Contains(t, detail.Message, "native_effect_missing")
			require.Contains(t, detail.Message, "POSITION:")
			var effect repo.StreamProgramEffect
			require.NoError(t, store.UnsDB().Where("run_id=?", run.ID).Take(&effect).Error)
			want := "unknown"
			if journalFails {
				want = "dispatching"
			}
			require.Equal(t, want, effect.Status)
			require.NoError(t, store.UnsDB().Exec("CREATE TABLE native_effect_missing(value integer); INSERT INTO native_effect_missing VALUES (42)").Error)
			_, err = service.programV2SQLCall(ctx, source, definition, call, run.ID, run.EntryID)
			require.ErrorIs(t, err, ErrUnknownResult, "same effect must not re-execute after the original failure")
			require.NoError(t, store.UnsDB().Where("run_id=?", run.ID).Take(&effect).Error)
			require.Equal(t, want, effect.Status)
		})
	}
}

func TestSQLServerSourceNamedQueriesRemainStreamReadable(t *testing.T) {
	def := SourceDefinition{Name: "SQL Server source", Protocol: EdgeSQL, Endpoint: "sqlserver://db:1433/qa", RuntimeLocation: "local",
		SQL: &SQLConnection{TLSMode: "disable", Queries: map[string]string{"rows": "SELECT id FROM qa_rows"}}}
	require.NoError(t, def.Validate())
	resource := sqlConfiguredResource(def, "sql:rows")
	require.NotNil(t, resource)
	require.Equal(t, []AccessModel{Subscribe}, resource.Models)
	require.Equal(t, "potentialWrite", resource.Metadata["effect"])
	require.Equal(t, false, resource.Metadata["transactionReadOnly"])
	require.Equal(t, false, resource.Metadata["previewSupported"])
	require.Equal(t, true, resource.Metadata["streamReadSupported"])
	require.Equal(t, []string{"source.read"}, programV2NativeActions(def, resource))
}

func TestProgramV2SQLServerSourceNamedQueryIsDeclared(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := programV2ServiceContext("uns.stream.manage", "uns.source", "uns.read", "uns.source.manage")
	sourceDef := SourceDefinition{Name: "SQL Server source", Protocol: EdgeSQL, Endpoint: "sqlserver://db:1433/qa", RuntimeLocation: "local",
		SQL: &SQLConnection{TLSMode: "disable", Queries: map[string]string{"rows": "SELECT id FROM qa_rows"}}}
	require.NoError(t, sourceDef.Validate())
	document, err := json.Marshal(sourceDef)
	require.NoError(t, err)
	sourceRepo := repo.NewSourceStreamRepo(store)
	source, err := sourceRepo.CreateSource(context.Background(), repo.Source{ID: 8101, Name: sourceDef.Name, Protocol: string(sourceDef.Protocol), Document: string(document)})
	require.NoError(t, err)
	_, err = sourceRepo.ChangeSource(context.Background(), 8101, source.Revision, func(_ *gorm.DB, item *repo.Source) error {
		item.Resources, item.DesiredState, item.Health = `[]`, "enabled", "healthy"
		return nil
	})
	require.NoError(t, err)
	updated, err := sourceRepo.Source(context.Background(), 8101)
	require.NoError(t, err)

	definition := programV2Definition(`module.exports=api=>{const db=api.sources.use("db");api.stream.onRequest({id:"rows"},async()=>await db.read("sql:rows",{limit:1}));};`)
	definition.ProgramSources = []ProgramSourceBinding{{Alias: "db", SourceID: "8101", ConfigRevision: updated.ConfigRevision, Resources: []string{"sql:rows"}}}
	service := New(nil, programV2RealExecutor{}, "")
	_, snapshots, err := service.compileProgramV2(ctx, definition, false)
	require.NoError(t, err)
	require.Len(t, snapshots, 1)
	require.Equal(t, []string{"sql:rows"}, snapshots[0].DeclaredResources)
}

func TestStreamSQLAcquisitionIsScoped(t *testing.T) {
	for _, endpoint := range []string{"postgresql://db:5432/plant", "mysql://db:3306/plant", "sqlserver://db:1433/plant"} {
		t.Run(endpoint, func(t *testing.T) {
			source := SourceDefinition{Name: "Plant", Protocol: EdgeSQL, Endpoint: endpoint, RuntimeLocation: "local", SQL: &SQLConnection{TLSMode: "verify-full"}}
			require.NoError(t, source.Validate())
			acquisition := map[string]json.RawMessage{"queries": json.RawMessage(`{"reading":"SELECT 42"}`)}
			refs := []string{"sql:reading"}
			acquired, err := programAcquiredSource(source, refs, acquisition)
			require.NoError(t, err)
			require.Equal(t, "SELECT 42", acquired.streamQueries["reading"])
			require.Equal(t, endpoint == "sqlserver://db:1433/plant", potentiallyWritingSQL(acquired))
			require.Empty(t, source.streamQueries)
			require.Empty(t, edgeSQLResources(source, 1))
			_, err = programAcquiredSource(source, []string{"sql:unbound"}, acquisition)
			require.Error(t, err)
			source.SQL.Queries = map[string]string{"reading": "SELECT 1"}
			_, err = programAcquiredSource(source, refs, acquisition)
			require.Error(t, err)
			require.Equal(t, "SELECT 1", source.SQL.Queries["reading"])
		})
	}
}
