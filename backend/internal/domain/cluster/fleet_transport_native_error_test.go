package cluster

// 使用本地真实 HTTP/TLS 验证业务传输错误和可选原生诊断；既有分类、旧节点响应及请求次数保持不变。
import (
	"backend/internal/config"
	"backend/internal/domain/sourcestream"
	"backend/internal/domain/unsv2"
	"backend/internal/fleetprotocol"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

type fleetRelayAgent struct {
	fakeFleetAgent
	mode string
}

func (agent *fleetRelayAgent) NetworkStatus(context.Context) (*fleetprotocol.NetworkStatus, error) {
	return &fleetprotocol.NetworkStatus{Mode: agent.mode}, nil
}

func (agent *fleetRelayAgent) EnrollNetwork(context.Context, fleetprotocol.NetworkEnrollRequest) (*fleetprotocol.NetworkStatus, error) {
	return nil, errors.New("not used for dialing")
}

func TestFleetOverlayRelayRespectsDirectMode(t *testing.T) {
	agent := &fleetRelayAgent{mode: fleetprotocol.NetworkModeDirect}
	service := &Service{cfg: config.ClusterConf{NetworkSOCKSAuth: true}, localAgent: agent}
	ctx := context.Background()
	useRelay, err := service.fleetOverlayProxyEnabled(ctx, "100.64.0.1:9443")
	require.NoError(t, err)
	require.False(t, useRelay, "customer VPN addresses use the normal route in direct mode")
	agent.mode = fleetprotocol.NetworkModeTailscale
	useRelay, err = service.fleetOverlayProxyEnabled(ctx, "100.64.0.1:9443")
	require.NoError(t, err)
	require.True(t, useRelay)
	useRelay, err = service.fleetOverlayProxyEnabled(ctx, "192.0.2.10:9443")
	require.NoError(t, err)
	require.False(t, useRelay)
}

func TestFleetTransportNativeFailures(t *testing.T) {
	t.Run("connection_refused", func(t *testing.T) {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		origin := "https://" + listener.Addr().String()
		require.NoError(t, listener.Close())
		ctx := context.WithValue(context.Background(), fleetTLSTargetKey{}, fleetTLSTarget{origin: origin, pin: strings.Repeat("a", 64)})
		_, err = (&Service{}).fleetHTTPHeaders(ctx, origin+"/runtime/execute", "", []byte(`{}`), nil)
		require.ErrorIs(t, err, ErrFleetPeerUnavailable)
		var original *url.Error
		require.ErrorAs(t, err, &original)
		require.Equal(t, original.Error(), sourcestream.NativeErrorInfo(err).Message)
		require.NotEmpty(t, sourcestream.NativeErrorInfo(err).Code)
	})
	for _, name := range []string{"body_interrupted", "invalid_json", "native_diagnostic", "legacy_peer", "duplicate_name", "unknown_result", "legacy_unknown_result", "stream_output_cloud", "stream_output_enterprise", "stream_output_private_msg"} {
		t.Run(name, func(t *testing.T) {
			detail := &sourcestream.NativeErrorDetail{Code: "FutureVendorCode47", Message: strings.Repeat("设备错误 SELECT 工单;\n", 600)}
			var requests atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				_, _ = io.Copy(io.Discard, r.Body)
				switch name {
				case "stream_output_cloud":
					w.WriteHeader(http.StatusConflict)
					_, _ = io.WriteString(w, `{"code":409,"msg":"STREAM_OUTPUT_EVENT_CONFLICT"}`)
				case "stream_output_enterprise":
					w.WriteHeader(http.StatusConflict)
					_, _ = io.WriteString(w, `{"code":409,"error":{"code":"STREAM_OUTPUT_EVENT_CONFLICT"}}`)
				case "stream_output_private_msg":
					w.WriteHeader(http.StatusConflict)
					_, _ = io.WriteString(w, `{"code":409,"msg":"private database details"}`)
				case "body_interrupted":
					w.Header().Set("Content-Length", "100")
					_, _ = io.WriteString(w, `{"code":`)
				case "invalid_json":
					_, _ = io.WriteString(w, `{"code":`)
				case "duplicate_name":
					w.WriteHeader(http.StatusConflict)
					_, _ = io.WriteString(w, `{"code":409,"error":{"code":"DUPLICATE"}}`)
				case "unknown_result", "legacy_unknown_result":
					status := http.StatusServiceUnavailable
					if name == "legacy_unknown_result" {
						status = http.StatusBadRequest
					}
					w.WriteHeader(status)
					_ = json.NewEncoder(w).Encode(map[string]any{"code": status, "error": map[string]string{"code": unsv2.RuntimeResultUnavailable}})
				default:
					failure := map[string]any{"code": "SOURCE_ERROR"}
					if name == "native_diagnostic" {
						failure["diagnostic"] = detail
					}
					w.WriteHeader(http.StatusUnprocessableEntity)
					_ = json.NewEncoder(w).Encode(map[string]any{"code": 422, "error": failure})
				}
			}))
			defer server.Close()
			ctx := context.WithValue(context.Background(), fleetTLSTargetKey{}, fleetTLSTarget{origin: server.URL, pin: digest(server.Certificate().RawSubjectPublicKeyInfo)})
			path := "/runtime/execute"
			if strings.HasPrefix(name, "stream_output_") {
				path = "/api/node/v1/fleet/execution/storage/target"
			}
			_, err := (&Service{}).fleetHTTPHeaders(ctx, server.URL+path, "", []byte(`{}`), nil)
			require.EqualValues(t, 1, requests.Load())
			switch name {
			case "stream_output_cloud", "stream_output_enterprise":
				require.Equal(t, "STREAM_OUTPUT_EVENT_CONFLICT", programCloudDeliveryError(err))
			case "stream_output_private_msg":
				require.Equal(t, "CLOUD_OUTPUT_UNAVAILABLE", programCloudDeliveryError(err))
				require.NotContains(t, err.Error(), "private database details")
			case "body_interrupted":
				require.ErrorIs(t, err, ErrInvalid)
				require.ErrorIs(t, err, io.ErrUnexpectedEOF)
				require.Equal(t, io.ErrUnexpectedEOF.Error(), sourcestream.NativeErrorInfo(err).Message)
			case "invalid_json":
				require.ErrorIs(t, err, ErrInvalid)
				var original *json.SyntaxError
				require.ErrorAs(t, err, &original)
				require.Equal(t, original.Error(), sourcestream.NativeErrorInfo(err).Message)
			case "duplicate_name":
				var fault *unsv2.Fault
				require.ErrorAs(t, err, &fault)
				require.Equal(t, "DUPLICATE", fault.Code)
			case "unknown_result", "legacy_unknown_result":
				var fault *unsv2.Fault
				require.ErrorAs(t, err, &fault)
				require.Equal(t, unsv2.RuntimeResultUnavailable, fault.Code)
				require.Equal(t, unsv2.RuntimeResultReconcile, fault.Repair)
			default:
				var peer *fleetPeerError
				require.ErrorAs(t, err, &peer)
				require.Equal(t, 422, peer.Status)
				require.Equal(t, "SOURCE_ERROR", peer.Code)
				if name == "native_diagnostic" {
					require.Equal(t, detail, sourcestream.NativeErrorInfo(err))
				} else {
					var native interface{ SourceError() (string, string) }
					require.False(t, errors.As(err, &native))
					require.Equal(t, "Fleet peer rejected operation: status=422 code=SOURCE_ERROR", err.Error())
				}
			}
		})
	}
}
