package sourceprotocol

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
	"time"

	"backend/internal/domain/sourcehealth"
	"backend/internal/domain/sourcestream"
	"github.com/stretchr/testify/require"
)

func TestIndustrialProbeAcrossFieldbusAdapter(t *testing.T) {
	const protocol = sourcestream.EtherNetIP
	runtime := NewFieldbusRuntime(industrialHandler{protocol})
	server := httptest.NewServer(http.StripPrefix("/"+string(protocol), runtime))
	t.Cleanup(server.Close)
	client := &RemoteFieldbus{protocol: protocol, http: &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
		},
	}}}
	t.Cleanup(client.http.CloseIdleConnections)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	endpoint := "tcp://" + listener.Addr().String()
	require.NoError(t, listener.Close())
	peer, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { peer.Close() })
	go func() {
		conn, err := peer.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		// Read RegisterSession, then respond with an invalid encapsulation header.
		conn.SetDeadline(time.Now().Add(3 * time.Second))
		if _, err := io.ReadFull(conn, make([]byte, 28)); err == nil {
			conn.Write(make([]byte, 24))
		}
	}()
	options := json.RawMessage(`{"slot":0,"points":[{"id":"temperature","address":"Temperature"}]}`)
	for _, tc := range []struct {
		name, endpoint, stage, code string
		options                     json.RawMessage
	}{
		{"refused", endpoint, "connect", "SOURCE_CONNECTION_REFUSED", options},
		{"invalid device response", "tcp://" + peer.Addr().String(), "pointRead", "SOURCE_POINT_READ_FAILED", options},
		{"invalid config", endpoint, "configuration", "SOURCE_CONFIG_INVALID", json.RawMessage(`{}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := client.Probe(t.Context(), 1, sourcestream.RuntimeSource{Protocol: protocol, Endpoint: tc.endpoint, Industrial: tc.options}, sourcestream.Credential{})
			require.Error(t, err)
			result := sourcehealth.New(sourcehealth.Connection, "protocol", time.Now(), err)
			require.Equal(t, tc.code, result.ErrorCode)
			require.Equal(t, tc.stage, result.Stage)
			require.NotContains(t, result.Message, strings.TrimPrefix(tc.endpoint, "tcp://"))
		})
	}
}

func TestFieldbusProbeKeepsTypedCauseAcrossPointRead(t *testing.T) {
	dns := industrialProbeError("SOURCE_POINT_READ_FAILED", &net.DNSError{Err: "private resolver text", Name: "private-device.invalid"})
	detail := fieldbusProbeDiagnostic(dns, sourcestream.NativeErrorInfo(dns))
	require.Equal(t, "SOURCE_DNS_FAILED", detail.Code)
	require.NotContains(t, detail.Message, "private")
}

func TestFieldbusProbeDistinguishesAdapterDialFailure(t *testing.T) {
	client := &RemoteFieldbus{protocol: sourcestream.EtherNetIP, http: &http.Client{Transport: &http.Transport{
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return nil, &net.OpError{Op: "dial", Net: "unix", Err: syscall.ECONNREFUSED}
		},
	}}}
	err := client.Probe(t.Context(), 1, sourcestream.RuntimeSource{Protocol: sourcestream.EtherNetIP}, sourcestream.Credential{})
	require.ErrorIs(t, err, sourcestream.ErrUnavailable)
	result := sourcehealth.New(sourcehealth.Connection, "protocol", time.Now(), err)
	require.Equal(t, "runtime", result.Stage)
	require.Equal(t, "SOURCE_RUNTIME_UNAVAILABLE", result.ErrorCode)
}
