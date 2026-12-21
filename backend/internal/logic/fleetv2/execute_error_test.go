package fleetv2

import (
	"backend/internal/domain/sourcestream"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"backend/internal/domain/cluster"
	"backend/internal/domain/unsv2"
	"backend/internal/repo"
	"github.com/stretchr/testify/require"
)

func TestWriteErrorEdgeConfigRevisionUsesFleetWireField(t *testing.T) {
	for _, tc := range []struct {
		name string
		data any
		want map[string]int64
	}{
		{name: "native revision", data: map[string]int64{"revision": 7, "private": 99}, want: map[string]int64{"currentRevision": 7}},
		{name: "wire revision", data: map[string]int64{"currentRevision": 0, "private": 99}, want: map[string]int64{"currentRevision": 0}},
		{name: "negative revision", data: map[string]int64{"revision": -1}},
		{name: "missing revision", data: map[string]int64{"private": 99}},
		{name: "untyped data", data: map[string]any{"revision": "private"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			WriteError(response, httptest.NewRequest(http.MethodPost, "/api/node/v1/fleet/execution/runtime/execute", nil),
				&unsv2.Fault{Code: "VERSION_CONFLICT", Data: tc.data})
			require.Equal(t, http.StatusConflict, response.Code)
			var result struct {
				Data map[string]int64 `json:"data"`
			}
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
			require.Equal(t, tc.want, result.Data)
			require.NotContains(t, response.Body.String(), "private")
		})
	}
}

// 通过真实 HTTP 编解码验证固定诊断与旧客户端的兼容性，而非仅检查内部 map。
func TestWriteErrorSourceDiagnosticsHTTP(t *testing.T) {
	const secret = "private-upstream-sql-password"
	for _, tc := range []struct {
		name, code, path, reason, stage string
		status                          int
		wantValidation                  bool
	}{
		{"sql", "SOURCE_SQL_OBJECT_NOT_FOUND", secret, secret, "source_query", 422, false},
		{"unknownSQL", "SOURCE_SQL_FAILED", secret, secret, "source_query", 422, false},
		{"dns", "SOURCE_DNS_FAILED", secret, secret, "source_dns", 422, false},
		{"tls", "SOURCE_TLS_FAILED", secret, secret, "source_tls", 422, false},
		{"file", "SOURCE_FILE_CHANGED", "cursor", "directoryChanged", "source_version", 422, true},
		{"mismatchedValidation", "SOURCE_FILE_CHANGED", "cursor", "invalidOrStale", "source_version", 422, false},
		{"resourceLimit", "SOURCE_RESOURCE_LIMIT", "file", "tooLarge", "source_budget", 422, true},
		{"unknownCode", "SOURCE_SQL_UNRECOGNIZED", secret, secret, "", 400, false},
		{"executionCode", "SCRIPT_TIMEOUT", secret, secret, "", 400, false},
		{"authorization", "FORBIDDEN", secret, secret, "", 403, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fault := &unsv2.Fault{Code: tc.code, Message: secret, Repair: secret, Path: tc.path, Reason: tc.reason, Data: map[string]any{"secret": secret}}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				WriteError(w, r, errors.Join(errors.New(secret), fault))
			}))
			defer server.Close()
			response, err := server.Client().Get(server.URL)
			require.NoError(t, err)
			defer response.Body.Close()
			raw, err := io.ReadAll(response.Body)
			require.NoError(t, err)
			require.Equal(t, tc.status, response.StatusCode)
			require.NotContains(t, string(raw), secret)
			var envelope struct {
				Code  int            `json:"code"`
				Msg   string         `json:"msg"`
				Data  any            `json:"data"`
				Error map[string]any `json:"error"`
			}
			require.NoError(t, json.Unmarshal(raw, &envelope))
			require.Equal(t, tc.status, envelope.Code)
			require.Nil(t, envelope.Data)
			require.Equal(t, tc.code, envelope.Error["code"])
			if tc.stage != "" {
				require.Equal(t, tc.stage, envelope.Error["stage"])
				require.Equal(t, envelope.Msg, envelope.Error["message"])
				require.NotEmpty(t, envelope.Error["repair"])
			} else {
				require.NotContains(t, envelope.Error, "stage")
				require.NotContains(t, envelope.Error, "message")
				require.NotContains(t, envelope.Error, "repair")
			}
			if tc.wantValidation {
				require.Equal(t, tc.path, envelope.Error["path"])
				require.Equal(t, tc.reason, envelope.Error["reason"])
			} else {
				require.NotContains(t, envelope.Error, "path")
				require.NotContains(t, envelope.Error, "reason")
			}
			// Cloud 当前只解码错误码；新增诊断必须保持这种读取方式兼容。
			var legacy struct {
				Code  int `json:"code"`
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal(raw, &legacy))
			require.Equal(t, tc.code, legacy.Error.Code)
			require.Equal(t, tc.status, legacy.Code)
		})
	}
}

func TestWriteErrorSourceDiagnosticDoesNotOverrideConflict(t *testing.T) {
	response := httptest.NewRecorder()
	WriteError(response, httptest.NewRequest(http.MethodPost, "/", nil), errors.Join(repo.ErrConflict, &unsv2.Fault{Code: "SOURCE_SQL_FAILED"}))
	require.Equal(t, http.StatusConflict, response.Code)
	require.Contains(t, response.Body.String(), `"code":"CONFLICT"`)
	require.NotContains(t, response.Body.String(), "source_query")
}

func TestWriteErrorRetainsOriginalRuntimeKeyForRecovery(t *testing.T) {
	response := httptest.NewRecorder()
	WriteError(response, httptest.NewRequest(http.MethodPost, "/api/node/v1/fleet/execution/runtime/execute", nil),
		&unsv2.Fault{Code: unsv2.RuntimeResultUnavailable, Message: "private database error", Repair: "private repair"})
	require.Equal(t, http.StatusServiceUnavailable, response.Code)
	var envelope struct {
		Error struct {
			Code   string `json:"code"`
			Repair string `json:"repair"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &envelope))
	require.Equal(t, unsv2.RuntimeResultUnavailable, envelope.Error.Code)
	require.Equal(t, unsv2.RuntimeResultReconcile, envelope.Error.Repair)
	require.NotContains(t, response.Body.String(), "private")
}

func TestWriteErrorRolloutGuardsUseSpecificConflictCodes(t *testing.T) {
	for _, code := range []string{"COLLECTION_DEFINITION_PENDING", "COLLECTION_REVISION_CONFLICT", "DUPLICATE"} {
		response := httptest.NewRecorder()
		WriteError(response, httptest.NewRequest(http.MethodPost, "/api/node/v1/fleet/execution/runtime/execute", nil),
			&unsv2.Fault{Code: code, Message: "private upstream detail"})
		require.Equal(t, http.StatusConflict, response.Code, code)
		require.Contains(t, response.Body.String(), `"code":"`+code+`"`)
		require.NotContains(t, response.Body.String(), "private upstream detail")
	}
}

func TestWriteErrorFleetRuntimePreservesCollectionConflicts(t *testing.T) {
	for _, tc := range []struct {
		code string
		err  error
	}{
		{"COLLECTION_DEFINITION_PENDING", cluster.ErrFleetDefinitionPending},
		{"COLLECTION_REVISION_CONFLICT", cluster.ErrFleetCollectionRevisionChanged},
	} {
		t.Run(tc.code, func(t *testing.T) {
			const privateDetail = "private peer detail"
			response := httptest.NewRecorder()
			WriteError(response, httptest.NewRequest(http.MethodPost, "/api/core/v2/fleet/runtime/execute", nil),
				errors.Join(tc.err, errors.New(privateDetail)))
			require.Equal(t, http.StatusConflict, response.Code)
			var envelope struct {
				Code  int `json:"code"`
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &envelope))
			require.Equal(t, http.StatusConflict, envelope.Code)
			require.Equal(t, tc.code, envelope.Error.Code)
			require.NotContains(t, response.Body.String(), privateDetail)
		})
	}
}

// 业务错误线上保留旧分类；新旧 Backend 可分别读取原生诊断和旧错误码。
func TestWriteErrorNativeSourceDiagnosticsHTTP(t *testing.T) {
	details := []*sourcestream.NativeErrorDetail{{Code: "FutureVendorCode47", Message: strings.Repeat("设备错误 SELECT 工单;\n", 600)}}
	if path := os.Getenv("EDGE_HTTP_ERROR_EVIDENCE"); path != "" {
		raw, err := os.ReadFile(path)
		require.NoError(t, err)
		var actual []*sourcestream.NativeErrorDetail
		require.NoError(t, json.Unmarshal(raw, &actual))
		details = append(details, actual...)
	}
	for index, detail := range details {
		fault := &unsv2.Fault{Code: "SOURCE_ERROR", Message: detail.Message, Diagnostic: detail}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { WriteError(w, r, fault) }))
		response, err := server.Client().Get(server.URL)
		require.NoError(t, err)
		raw, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		response.Body.Close()
		server.Close()
		require.Equal(t, 422, response.StatusCode)
		var envelope struct {
			Error struct {
				Code       string
				Diagnostic *sourcestream.NativeErrorDetail
			}
		}
		require.NoError(t, json.Unmarshal(raw, &envelope))
		require.Equal(t, "SOURCE_ERROR", envelope.Error.Code)
		require.Equal(t, detail, envelope.Error.Diagnostic)
		var legacy struct{ Error struct{ Code string } }
		require.NoError(t, json.Unmarshal(raw, &legacy))
		require.Equal(t, "SOURCE_ERROR", legacy.Error.Code)
		if index == 1 {
			if path := os.Getenv("EDGE_ERROR_WIRE_OUTPUT"); path != "" {
				require.NoError(t, os.WriteFile(path, raw, 0600))
			}
		}
	}
}
