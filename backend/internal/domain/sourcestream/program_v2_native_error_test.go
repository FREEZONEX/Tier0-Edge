package sourcestream_test

// 覆盖真实 executor 子进程和独立 PG 的原生诊断落账、Run/Runs 读取、成功捕获与幂等。
// HTTP 使用真实断连响应；设备协议错误由运行时夹具注入，真实协议链另由 sourceprotocol 验证。
import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	domain "backend/internal/domain/sourcestream"
	"backend/internal/repo"
	"backend/internal/streamexec"

	"github.com/stretchr/testify/require"
)

type nativeProgramRuntime struct {
	protocolFixture
	calls  atomic.Int32
	result any
	err    error
}

func (r *nativeProgramRuntime) Invoke(context.Context, int64, domain.RuntimeSource, domain.Credential, string, any) (any, error) {
	r.calls.Add(1)
	return r.result, r.err
}

func TestProgramV2ActualProcessNativeErrorDiagnostics(t *testing.T) {
	runtime := &nativeProgramRuntime{}
	s, store, _, ctx := actualUnstartedProgramServiceWithRuntime(t, runtime)
	require.NoError(t, s.StartProgramExecutions(ctx))
	var httpCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/disconnect") {
			w.Header().Set("Connection", "close")
			w.WriteHeader(http.StatusOK)
			return
		}
		httpCalls.Add(1)
		connection, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_ = connection.Close()
	}))
	t.Cleanup(server.Close)
	domain.ConfigureProgramHTTPTestTransport(t, s, server)
	hostSource(t, store, 9101, domain.SourceDefinition{Name: "diagnostic Modbus", Protocol: domain.ModbusTCP, Endpoint: "tcp://fixture:502", RuntimeLocation: "local", Modbus: &domain.ModbusOptions{UnitID: 1, PollIntervalMs: 1000, Ranges: []domain.ModbusRange{{ID: "value", Table: "holding-register", Address: 0, Quantity: 1}}}}, []domain.NativeResource{{ID: "modbus:value", Models: []domain.AccessModel{domain.Publish, domain.Subscribe}, Metadata: map[string]any{"table": "holding-register", "address": 0, "quantity": 1}}})
	hostSource(t, store, 9102, domain.SourceDefinition{Name: "diagnostic OPCUA", Protocol: domain.OPCUA, Endpoint: "opc.tcp://fixture:4840", RuntimeLocation: "local", OPCUA: &domain.OPCUAOptions{SecurityMode: "None", SecurityPolicy: "None", SamplingIntervalMs: 1000, NodeIDs: []string{"temperature", "method"}}}, []domain.NativeResource{{ID: "opcua:temperature", Models: []domain.AccessModel{domain.Publish, domain.Subscribe}, Metadata: map[string]any{"nodeClass": 2}}, {ID: "opcua:method", Models: []domain.AccessModel{domain.RequestReply}, Metadata: map[string]any{"nodeClass": 4}}})
	hostSource(t, store, 9103, domain.SourceDefinition{Name: "diagnostic MQTT", Protocol: domain.MQTT, Endpoint: "mqtt://fixture:1883", RuntimeLocation: "local", MQTT: &domain.MQTTOptions{ClientID: "diagnostics", QoS: 1, TopicFilters: []string{"factory/cmd"}}}, []domain.NativeResource{{ID: "mqtt:factory/cmd", Models: []domain.AccessModel{domain.Subscribe}}})
	httpDefinition := domain.SourceDefinition{Name: "diagnostic HTTP", Protocol: domain.HTTP, Endpoint: "http://fixture.internal/api", RuntimeLocation: "local", HTTP: &domain.HTTPConnection{Authentication: "none"}}
	hostSource(t, store, 9104, httpDefinition, []domain.NativeResource{})
	for _, id := range []int64{9101, 9102, 9103} {
		_, err := s.Probe(ctx, id, nil, 1000)
		require.NoError(t, err)
	}
	httpSource, err := repo.NewSourceStreamRepo(store).Source(ctx, 9104)
	require.NoError(t, err)
	_, err = s.HTTPProgramCall(ctx, httpSource, httpDefinition, streamexec.ProgramCall{Kind: "source.request", Options: json.RawMessage(`{"path":"health"}`)})
	require.NoError(t, err)
	require.NoError(t, repo.NewSourceStreamRepo(store).ObserveSource(ctx, httpSource.ID, httpSource.Revision, "healthy", "", nil))
	message := strings.Repeat("original vendor failure: 现场详情\n", 700)
	nativeErr := domain.WithNativeError(errors.New(message), &domain.NativeErrorDetail{Code: "new-vendor-code", Message: message})
	qualityMessage := "The node id refers to a node that does not exist in the server address space."
	quality := map[string]any{"good": false, "statusCode": "BadNodeIdUnknown", "statusMessage": qualityMessage}
	for _, tc := range []struct {
		name, source, ref, body, status, code, stage, message, operation string
		err                                                              error
		result                                                           any
	}{
		{name: "modbus_read", operation: "source.read", source: "9101", ref: "modbus:value", body: `return await source.read("modbus:value");`, status: "failed", code: "new-vendor-code", stage: "source_read", message: message, err: nativeErr},
		{name: "modbus_write", operation: "source.write", source: "9101", ref: "modbus:value", body: `return await source.write("modbus:value",{values:[1]});`, status: "unknown", code: "SOURCE_ERROR", stage: "source_operation", message: message, err: errors.New(message)},
		{name: "opcua_read", operation: "source.read", source: "9102", ref: "opcua:temperature", body: `return await source.read("opcua:temperature");`, status: "failed", code: "new-vendor-code", stage: "source_read", message: message, err: nativeErr},
		{name: "opcua_invoke", operation: "source.invoke", source: "9102", ref: "opcua:method", body: `return await source.invoke("opcua:method",{arguments:[]});`, status: "unknown", code: "new-vendor-code", stage: "source_operation", message: message, err: nativeErr},
		{name: "mqtt_publish", operation: "source.publish", source: "9103", ref: "mqtt:factory/cmd", body: `return await source.publish("mqtt:factory/cmd",{run:true});`, status: "unknown", code: "new-vendor-code", stage: "source_operation", message: message, err: nativeErr},
		{name: "http_get_disconnect", operation: "source.request", source: "9104", body: `return await source.request({method:"GET",path:"disconnect"});`, status: "failed", code: "SOURCE_ERROR", stage: "source_operation", message: `Get "http://fixture.internal/api/disconnect": EOF`},
		{name: "http_post_disconnect", operation: "source.request", source: "9104", body: `return await source.request({method:"POST",path:"disconnect",body:"once"});`, status: "unknown", code: "SOURCE_ERROR", stage: "source_operation", message: `Post "http://fixture.internal/api/disconnect": EOF`},
		{name: "caught_read", source: "9101", ref: "modbus:value", body: `try { await source.read("modbus:value"); } catch(e) {} return 42;`, status: "succeeded", err: nativeErr},
		{name: "opcua_quality_failed", operation: "source.read", source: "9102", ref: "opcua:temperature", body: `const value=await source.read("opcua:temperature"); if(!value.good) throw new Error("script rejected quality"); return value;`, status: "failed", code: "BadNodeIdUnknown", stage: "source_read", message: qualityMessage, result: quality},
		{name: "opcua_quality_handled", source: "9102", ref: "opcua:temperature", body: `const value=await source.read("opcua:temperature"); return {handled:!value.good};`, status: "succeeded", result: quality},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runtime.err, runtime.result = tc.err, tc.result
			before := runtime.calls.Load()
			beforeHTTP := httpCalls.Load()
			resources := []string{}
			if tc.ref != "" {
				resources = append(resources, tc.ref)
			}
			encodedResources, err := json.Marshal(resources)
			require.NoError(t, err)
			doc := actualProgramDocument(fmt.Sprintf(`module.exports=api=>{const source=api.sources.use({id:%q,resources:%s}); api.stream.onRequest({id:"run"},async()=>{%s});};`, tc.source, encodedResources, tc.body))
			doc["name"] = "native diagnostic " + tc.name
			view, err := s.SaveStream(ctx, 0, 0, doc)
			require.NoError(t, err)
			view, err = s.Deploy(ctx, view["id"].(int64), view["revision"].(int64), 0, 0)
			require.NoError(t, err)
			id, version := view["id"].(int64), view["activeVersion"].(int64)
			_, err = s.InvokeEntry(ctx, id, version, "run", tc.name, nil, 3000)
			if tc.status == "succeeded" {
				require.NoError(t, err)
			} else if tc.status == "unknown" {
				require.ErrorIs(t, err, domain.ErrUnknownResult)
			} else {
				require.ErrorIs(t, err, domain.ErrExecutionFailed)
			}
			runs, total, err := repo.NewSourceStreamRepo(store).Runs(ctx, repo.StreamRunFilter{StreamID: id})
			require.NoError(t, err)
			require.EqualValues(t, 1, total)
			require.Equal(t, tc.status, runs[0].Status)
			run, err := s.Run(ctx, runs[0].ID)
			require.NoError(t, err)
			listed, err := s.Runs(ctx, repo.StreamRunFilter{StreamID: id})
			require.NoError(t, err)
			require.Equal(t, []map[string]any{run}, listed["list"])
			if tc.status == "succeeded" {
				require.NotContains(t, run, "error")
				require.NotContains(t, run, "diagnostics")
				require.NotContains(t, runs[0].Summary, "hostError")
			} else {
				diagnostic := run["diagnostics"].(map[string]any)["hostError"].(*domain.RunError)
				require.Equal(t, 1, diagnostic.CallLine)
				require.Positive(t, diagnostic.CallColumn)
				require.Equal(t, &domain.RunError{Code: tc.code, Stage: tc.stage, Message: tc.message, Operation: tc.operation, SourceID: tc.source, CallLine: 1, CallColumn: diagnostic.CallColumn}, diagnostic)
				detail, err := s.RunDetail(ctx, runs[0].ID)
				require.NoError(t, err)
				require.NotEmpty(t, detail["diagnostics"].(map[string]any)["sourceName"])
				require.NotNil(t, detail["callExcerpt"])
				require.NotContains(t, run, "callExcerpt")
				if tc.name == "opcua_quality_failed" {
					require.NotNil(t, detail["failureExcerpt"])
				}
				require.Contains(t, runs[0].Summary, `"hostError"`)
			}
			if tc.status == "unknown" {
				var effects []repo.StreamProgramEffect
				require.NoError(t, store.UnsDB().Where("run_id=?", runs[0].ID).Find(&effects).Error)
				require.Len(t, effects, 1)
				require.Equal(t, "unknown", effects[0].Status)
			}
			_, replayErr := s.InvokeEntry(ctx, id, version, "run", tc.name, nil, 3000)
			if tc.status == "succeeded" {
				require.NoError(t, replayErr)
			} else if tc.status == "unknown" {
				require.ErrorIs(t, replayErr, domain.ErrUnknownResult)
			} else {
				require.ErrorIs(t, replayErr, domain.ErrExecutionFailed)
			}
			if tc.source == "9104" {
				require.Equal(t, beforeHTTP+1, httpCalls.Load(), "a failed request and its replay must not resend HTTP")
				require.Equal(t, before, runtime.calls.Load())
			} else {
				require.Equal(t, before+1, runtime.calls.Load(), "replay reuses the terminal run without dispatching again")
			}
			if dir := os.Getenv("TIER0_NATIVE_ERROR_EXPORT_DIR"); dir != "" {
				require.NoError(t, os.MkdirAll(dir, 0700))
				for name, value := range map[string]any{"run": run, "runs": listed} {
					encoded, err := json.MarshalIndent(value, "", "  ")
					require.NoError(t, err)
					require.NoError(t, os.WriteFile(filepath.Join(dir, tc.name+"-"+name+".json"), encoded, 0600))
				}
			}
		})
	}
}
