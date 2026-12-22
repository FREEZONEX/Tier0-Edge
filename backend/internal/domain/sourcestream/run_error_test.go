package sourcestream

// 覆盖可信宿主诊断、脚本捕获后的成功/另抛异常、历史回执、提交恢复与真实持久账本。
import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"backend/internal/domain/unsmeta"
	"backend/internal/infra/edgesql"
	"backend/internal/repo"
	"backend/internal/streamexec"
	"backend/internal/testkit"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

func TestRunListCommonPaginationPreservesNativeReceipts(t *testing.T) {
	testkit.NewTestDB(t)
	ctx := context.Background()
	r := repo.NewSourceStreamRepo(ctx)
	at := time.Now().Add(-time.Minute).UnixMilli()
	for _, id := range []string{"page-a", "page-b"} {
		require.NoError(t, r.CreateRun(ctx, repo.StreamRun{ID: id, StreamID: 7001, EntryID: "sample", Model: "script", Status: "succeeded", Summary: `{"committed":true}`, DurationMs: 3, CreatedAt: at}))
	}
	s := &Service{}
	first, err := s.Runs(ctx, repo.StreamRunFilter{StreamID: 7001, Size: 1})
	require.NoError(t, err)
	require.Equal(t, first["list"], first["items"])
	require.EqualValues(t, 2, first["total"])
	require.Equal(t, 1, first["page"])
	items := first["items"].([]map[string]any)
	require.Equal(t, "succeeded", items[0]["status"])
	require.Equal(t, map[string]any{"committed": true}, items[0]["summary"])
	cursor := first["nextCursor"].(string)
	require.NotEmpty(t, cursor)
	second, err := s.Runs(ctx, repo.StreamRunFilter{StreamID: 7001, Size: 1, Cursor: cursor})
	require.NoError(t, err)
	require.Equal(t, "page-a", second["items"].([]map[string]any)[0]["id"])
	require.Empty(t, second["nextCursor"])
	require.NotContains(t, second, "page")
	require.NotContains(t, second, "total")
	_, err = s.Runs(repo.WithHiddenStreams(ctx, []int64{7001}), repo.StreamRunFilter{StreamID: 7001, Size: 1, Cursor: cursor})
	require.ErrorIs(t, err, ErrForbidden)
}

func TestStreamObservationUsesDurableCurrentRelease(t *testing.T) {
	testkit.NewTestDB(t)
	ctx := context.Background()
	r := repo.NewSourceStreamRepo(ctx)
	manifest := streamexec.ProgramManifest{Sources: []streamexec.ProgramSource{}, Topics: []streamexec.ProgramTopic{}, Entries: []streamexec.ProgramEntry{{ID: "request", Kind: "request"}}}
	doc := `{"script":"module.exports=api=>api.stream.onRequest({id:'request'},()=>({}));"}`
	stream, err := r.SaveProgramV2(ctx, repo.Stream{Name: "diagnostic-projection", Model: "program", Document: doc}, 0, manifest)
	require.NoError(t, err)
	s := New(nil, nil, "")
	defer s.Close()
	view, err := s.Observation(ctx, stream.ID)
	require.NoError(t, err)
	require.Equal(t, "notDeployed", view["diagnostics"].(map[string]any)["state"])
	stream, version, err := r.StageProgramV2(ctx, stream.ID, stream.Revision, 0, doc, manifest, []repo.StreamSourceSnapshot{})
	require.NoError(t, err)
	_, err = r.ActivateStagedProgramV2(ctx, stream.ID, stream.Revision, version.ID)
	require.NoError(t, err)
	view, err = s.Observation(ctx, stream.ID)
	require.NoError(t, err)
	require.Equal(t, "noEvidence", view["diagnostics"].(map[string]any)["state"])
	for _, sample := range []struct{ status, summary, state string }{
		{"succeeded", `{"phase":"uns-commit","targets":[]}`, "zeroOutput"},
		{"succeeded", `{"phase":"uns-commit","targets":[{"status":"succeeded"}]}`, "writeCommitted"},
		{"succeeded", `{"phase":"uns-commit","targets":[{"status":"pendingUpload"}],"commitScope":"localAcceptance"}`, "localAccepted"},
		{"partial-failure", `{"phase":"uns-commit","error":"private secret"}`, "commitBlocked"},
		{"result-unknown", `{"error":"private secret"}`, "outcomeUnknown"},
		{"unknown", `{"phase":"interrupted","error":"private secret"}`, "outcomeUnknown"},
	} {
		run := repo.StreamRun{ID: sample.state + sample.status, StreamID: stream.ID, VersionID: version.ID, Model: "program", Status: sample.status, Summary: sample.summary, CreatedAt: time.Now().Add(-time.Millisecond).UnixMilli()}
		require.NoError(t, r.CreateRun(ctx, run))
		view, err = s.Observation(ctx, stream.ID)
		require.NoError(t, err)
		diagnostic := view["diagnostics"].(map[string]any)
		require.Equal(t, sample.state, diagnostic["state"])
		encoded, err := json.Marshal(diagnostic)
		require.NoError(t, err)
		require.NotContains(t, string(encoded), "private secret")
	}
}

func TestProgramRunErrorProjection(t *testing.T) {
	legacy := runView(repo.StreamRun{Status: "failed", Summary: `["legacy"]`})
	require.Equal(t, []any{"legacy"}, legacy["summary"])
	legacyUnknown := runView(repo.StreamRun{Status: "result-unknown", Summary: `{"error":"SourceStream.resultUnknown"}`})
	require.Equal(t, "RESULT_UNKNOWN", legacyUnknown["error"].(*RunError).Code)
	legacyCommit := runView(repo.StreamRun{Status: "partial-failure", Summary: `{"phase":"uns-commit"}`})
	require.Equal(t, "SINK_COMMIT_FAILED", legacyCommit["error"].(*RunError).Code)

	for _, status := range []string{"succeeded", "processing", "accepted"} {
		view := runView(repo.StreamRun{Status: status, Summary: `{"errorCode":"SCRIPT_TIMEOUT","hostErrorCode":"SOURCE_READ_TIMEOUT"}`})
		require.NotContains(t, view, "error")
		require.NotContains(t, view, "diagnostics")
	}
	view := runView(repo.StreamRun{Status: "failed", Summary: `{"error":"SourceStream.executionFailed","errorCode":"private secret","hostErrorCode":"SOURCE_SQL_INVALID password"}`})
	require.Equal(t, "EXECUTION_FAILED", view["error"].(*RunError).Code)
	require.NotContains(t, view, "diagnostics")
	view = runView(repo.StreamRun{Status: "unknown", Summary: `{"errorCode":"SCRIPT_TIMEOUT","hostErrorCode":"SOURCE_READ_TIMEOUT"}`})
	require.Equal(t, "RESULT_UNKNOWN", view["error"].(*RunError).Code)
	observed := view["diagnostics"].(map[string]any)["hostError"].(*RunError)
	require.Equal(t, "SOURCE_READ_TIMEOUT", observed.Code)
	require.Empty(t, observed.SourceRequest)
	require.Contains(t, observed.Repair, "may have been caught")
}

func TestProgramHostErrorCaughtThenSuccessfulOrScriptFailure(t *testing.T) {
	for _, tail := range []string{"return 42;", `throw new Error("private script text SOURCE_SQL_AUTH_FAILED");`} {
		code := `module.exports=api=>{const s=api.sources.use("db");api.stream.onRequest({id:"run"},async()=>{try{await s.read("sql:orders");}catch(e){} ` + tail + `});}`
		request := streamexec.ProgramRequest{Code: code, TimeoutMs: 1000, CheckOnly: true, SourceAliases: map[string]streamexec.ProgramSource{"db": {ID: "11", Resources: []string{"sql:orders"}}}}
		registered, err := streamexec.ExecuteProgram(context.Background(), request, nil)
		require.NoError(t, err)
		request.CheckOnly = false
		request.EntryID = "run"
		request.Input = json.RawMessage(`{}`)
		request.Context = json.RawMessage(`{}`)
		request.ExpectedManifest = &registered.Manifest
		observed := &programHostDiagnostics{}
		driverError := &pgconn.PgError{Code: "42601", Message: "private query"}
		_, err = streamexec.ExecuteProgram(context.Background(), request, observed.wrap(func(context.Context, streamexec.ProgramCall) (json.RawMessage, error) {
			return nil, edgesql.SafeError(context.Background(), driverError)
		}))
		if tail == "return 42;" {
			require.NoError(t, err)
			require.NoError(t, observed.failure(err))
			continue
		}
		require.Error(t, err)
		failure := observed.failure(err)
		require.Equal(t, "SCRIPT_REJECTION", executionFailureCode(failure))
		require.Equal(t, 1, streamexec.ScriptFailureOf(failure).Line)
		var host observedProgramFailure
		require.ErrorAs(t, failure, &host)
		require.Equal(t, "42601", host.hostError.Code)
		require.Equal(t, driverError.Error(), host.hostError.Message)
	}
}

func TestProgramCommitErrorRecoveryClearsDiagnostic(t *testing.T) {
	summary := map[string]any{}
	recordCommitError(summary, &unsmeta.SchemaMismatchError{Path: "private-field", Reason: "private-value"})
	require.Equal(t, "COMPUTED_CONSTRAINT_FAILED", summary["errorCode"])
	recordCommitError(summary, errors.New("storage offline password=private"))
	require.Equal(t, "storage offline password=[REDACTED]", summary["error"])
	require.Equal(t, "SINK_COMMIT_FAILED", summary["errorCode"])
	recordCommitError(summary, fmt.Errorf("wrapped: %w", unsmeta.ErrCollectionStorageReplayUnverifiable))
	require.Equal(t, "COLLECTION_STORAGE_REPLAY_UNVERIFIABLE", summary["errorCode"])
	diagnostic := publicRunError("partial-failure", summary)
	require.Equal(t, "COLLECTION_STORAGE_REPLAY_UNVERIFIABLE", diagnostic.Code)
	require.Equal(t, "uns_commit", diagnostic.Stage)
	require.NotEmpty(t, diagnostic.Repair)
	recordCommitError(summary, nil)
	require.NotContains(t, summary, "errorCode")
	require.NotContains(t, summary, "error")
	for _, tc := range []struct {
		err                 error
		code, stage, detail string
	}{
		{invalid("file", "sizeMismatch"), "SOURCE_FILE_INCOMPLETE", "source_snapshot", "complete readable snapshot"},
		{invalid("cursor", "invalidOrStale"), "SOURCE_CURSOR_INVALID", "source_checkpoint", "continuation"},
		{ErrDeviceSession, "SOURCE_DEVICE_SESSION_FAILED", "source_session", "device session"},
		{ErrPreviewNoSample, "SOURCE_PREVIEW_NO_SAMPLE", "source_preview", "without a device sample"},
		{context.DeadlineExceeded, "SOURCE_READ_TIMEOUT", "source_read", "deadline"},
		{invalid("file", "corruptSnapshot"), "SOURCE_SNAPSHOT_CORRUPT", "source_snapshot", "integrity check"},
		{invalid("file", "ordinaryTableRequired"), "SOURCE_TABLE_MISSING", "source_snapshot", "snapshot table"},
		{invalid("file", "ambiguousBusinessKey"), "SOURCE_KEY_INVALID", "source_snapshot", "unambiguous business key"},
		{invalid("file", "teamcenterTicketRejected"), "SOURCE_FILE_AUTH_REJECTED", "source_auth", "rejected authorization"},
		{invalid("file", "strongVersionValidatorRequired"), "SOURCE_FILE_VERSION_UNAVAILABLE", "source_version", "stable version validator"},
		{invalid("resourceRef", "teamcenterPartialErrors"), "SOURCE_RESPONSE_PARTIAL", "source_response", "partial response"},
		{invalid("job", "bulkJobFailed"), "SOURCE_JOB_FAILED", "source_job", "job failed"},
		{invalid("job", "creationOutcomeUnknown"), "SOURCE_JOB_OUTCOME_UNKNOWN", "source_job", "outcome could not be confirmed"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			diagnostic := SourceReadDiagnostic(tc.err)
			require.NotNil(t, diagnostic)
			require.Equal(t, tc.code, diagnostic.Code)
			require.Equal(t, tc.stage, diagnostic.Stage)
			require.Contains(t, diagnostic.Message, tc.detail)
			require.NotEmpty(t, diagnostic.Repair)
			require.Empty(t, diagnostic.SourceRequest)
			fleet := SourceReadDiagnosticCode(tc.code)
			require.NotNil(t, fleet)
			require.Equal(t, diagnostic.Stage, fleet.Stage)
			require.Equal(t, diagnostic.Message, fleet.Message)
			require.Equal(t, diagnostic.Repair, fleet.Repair)
			if tc.code == "SOURCE_JOB_OUTCOME_UNKNOWN" {
				require.Contains(t, diagnostic.Repair, "Inspect the saved job and upstream system")
				require.Contains(t, diagnostic.Repair, "Do not automatically resend the job")
			}
		})
	}
}

func TestProgramObservedHTTPResponseIsNotRunOutcome(t *testing.T) {
	observed := &programHostDiagnostics{}
	host := observed.wrap(func(context.Context, streamexec.ProgramCall) (json.RawMessage, error) {
		return json.RawMessage(`{"status":403,"data":{"message":"gateway denied","accessToken":"secret"},"headers":{"token":"secret","other":"private header"}}`), nil
	})
	_, err := host(context.Background(), streamexec.ProgramCall{Kind: "source.request"})
	require.NoError(t, err)
	require.NoError(t, observed.failure(nil))
	var failure observedProgramFailure
	require.ErrorAs(t, observed.failure(streamexec.ErrExecution), &failure)
	require.Equal(t, "SOURCE_HTTP_403", failure.hostError.Code)
	encoded, err := json.Marshal(failure.hostError)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "secret")
	require.NotContains(t, string(encoded), "private header")
	require.Contains(t, string(encoded), "gateway denied")
}

func TestExecutionFailureClassifiesTerminalCause(t *testing.T) {
	for _, tc := range []struct {
		cause error
		code  string
	}{
		{ErrUnavailable, "RUNTIME_UNAVAILABLE"},
		{ErrForbidden, "EXECUTION_FORBIDDEN"},
		{streamexec.ErrSourceDenied, "EXECUTION_FORBIDDEN"},
		{ErrUnknownResult, "RESULT_UNKNOWN"},
	} {
		got := publicRunError("failed", map[string]any{"errorCode": executionFailureCode(tc.cause)})
		require.Equal(t, tc.code, got.Code)
	}
}

func TestProgramFailureDiagnosticDurable(t *testing.T) {
	_, _ = testkit.NewTestDB(t)
	ctx := context.Background()
	r := repo.NewSourceStreamRepo(ctx)
	run := repo.StreamRun{ID: "safe-diagnostic", CreatedAt: time.Now().Add(-time.Second).UnixMilli(), StreamID: 7001, VersionID: 7002, EntryID: "run", Model: "program", Status: "processing", Summary: `{}`}
	created, err := r.ReserveRun(ctx, run)
	require.NoError(t, err)
	require.True(t, created)
	s := &Service{}
	diagnostic := &RunError{Code: "vendor-new-code", Stage: "source_read", Message: strings.Repeat("原始诊断\n", 2000)}
	err = s.failProgramV2Run(ctx, run, observedProgramFailure{&streamexec.ScriptFailure{Kind: "rejection", Line: 17, Column: 4}, diagnostic})
	require.ErrorIs(t, err, ErrExecutionFailed)
	stored, err := r.Run(ctx, run.ID)
	require.NoError(t, err)
	view := runView(stored)
	require.GreaterOrEqual(t, stored.DurationMs, int64(1000))
	require.Equal(t, "failed", view["status"])
	require.Equal(t, "SCRIPT_REJECTION", view["error"].(*RunError).Code)
	require.Equal(t, "SCRIPT_REJECTION", stored.DiagnosticCode)
	require.Equal(t, float64(17), view["summary"].(map[string]any)["scriptFailure"].(map[string]any)["line"])
	var incidentCount int64
	require.NoError(t, repo.GetUnsConn(ctx).Table("public.uns_stream_diagnostic_minute").Where("stream_id=? AND error_code=?", run.StreamID, "SCRIPT_REJECTION").Count(&incidentCount).Error)
	require.EqualValues(t, 1, incidentCount)
	require.Equal(t, diagnostic, view["diagnostics"].(map[string]any)["hostError"].(*RunError))
	listed, _, err := r.Runs(ctx, repo.StreamRunFilter{StreamID: run.StreamID, Page: 1, Size: 10})
	require.NoError(t, err)
	require.Len(t, listed, 1)
	require.Equal(t, view, runView(listed[0]))
}

func TestProgramHostNativeDiagnosticAllOperations(t *testing.T) {
	message := strings.Repeat("原始消息 with SQL text\n", 1024)
	for _, operation := range []string{"source.read", "source.request", "source.write", "source.invoke", "source.publish"} {
		for _, code := range []string{"new-vendor-code", ""} {
			t.Run(operation+"/"+code, func(t *testing.T) {
				cause := errors.New(message)
				err := WithNativeError(cause, &NativeErrorDetail{Code: code, Message: message})
				observed := &programHostDiagnostics{}
				host := observed.wrap(func(context.Context, streamexec.ProgramCall) (json.RawMessage, error) { return nil, err })
				_, actual := host(context.Background(), streamexec.ProgramCall{Kind: operation})
				require.ErrorIs(t, actual, cause)
				var failure observedProgramFailure
				require.ErrorAs(t, observed.failure(streamexec.ErrExecution), &failure)
				wantCode := code
				if wantCode == "" {
					wantCode = "SOURCE_ERROR"
				}
				require.Equal(t, wantCode, failure.hostError.Code)
				require.Equal(t, message, failure.hostError.Message)
				wantStage := "source_operation"
				if operation == "source.read" {
					wantStage = "source_read"
				}
				require.Equal(t, wantStage, failure.hostError.Stage)
				encoded, marshalErr := json.Marshal(map[string]any{"hostError": failure.hostError, "hostErrorCode": "SOURCE_SQL_INVALID"})
				require.NoError(t, marshalErr)
				view := runView(repo.StreamRun{Status: "failed", Summary: string(encoded)})
				require.Equal(t, failure.hostError, view["diagnostics"].(map[string]any)["hostError"])
				for _, status := range []string{"succeeded", "processing", "accepted"} {
					require.NotContains(t, runView(repo.StreamRun{Status: status, Summary: string(encoded)}), "diagnostics")
				}
			})
		}
	}
}

func TestProgramObservedOPCUAQualityIsNotRunOutcome(t *testing.T) {
	observed := &programHostDiagnostics{}
	host := observed.wrap(func(context.Context, streamexec.ProgramCall) (json.RawMessage, error) {
		return json.RawMessage(`{"good":false,"statusCode":"BadNodeIdUnknown","statusMessage":"The node id refers to a node that does not exist in the server address space."}`), nil
	})
	_, err := host(context.Background(), streamexec.ProgramCall{Kind: "source.read", ResourceRef: "opcua:temperature"})
	require.NoError(t, err)
	require.NoError(t, observed.failure(nil), "a script can handle bad quality and still succeed")
	var failure observedProgramFailure
	require.ErrorAs(t, observed.failure(streamexec.ErrExecution), &failure)
	require.Equal(t, "BadNodeIdUnknown", failure.hostError.Code)
	require.Equal(t, "The node id refers to a node that does not exist in the server address space.", failure.hostError.Message)
}

func TestProgramNativeTimeoutKeepsUnknownClassification(t *testing.T) {
	err := WithNativeError(errors.Join(ErrUnknownResult, context.DeadlineExceeded), &NativeErrorDetail{Message: "device response timeout"})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorIs(t, err, ErrUnknownResult)
	require.Equal(t, "result-unknown", programV2CallCode(err))
	require.Equal(t, "RESULT_UNKNOWN", executionFailureCode(err))
}
