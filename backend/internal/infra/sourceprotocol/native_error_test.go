package sourceprotocol

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"backend/internal/domain/sourcestream"
	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/eclipse/paho.mqtt.golang/packets"
	"github.com/simonvetter/modbus"
	"github.com/stretchr/testify/require"
)

func assertNativeDetail(t *testing.T, err error, code, message string) {
	t.Helper()
	require.Error(t, err)
	require.Equal(t, &sourcestream.NativeErrorDetail{Code: code, Message: message}, sourcestream.NativeErrorInfo(err))
}

func TestMQTTNativeConnackFailure(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_ = conn.SetDeadline(time.Now().Add(time.Second))
			_, err = packets.ReadPacket(conn)
			if err == nil {
				ack := packets.NewControlPacket(packets.Connack).(*packets.ConnackPacket)
				ack.ReturnCode = 5
				_ = ack.Write(conn)
			}
			_ = conn.Close()
		}
	}()
	t.Cleanup(func() { _ = listener.Close(); <-done })
	client := mqtt.NewClient(mqtt.NewClientOptions().AddBroker("tcp://" + listener.Addr().String()).SetClientID("native-code-control").SetAutoReconnect(false).SetConnectRetry(false))
	defer client.Disconnect(0)
	token := client.Connect()
	require.True(t, token.WaitTimeout(2*time.Second))
	require.Error(t, token.Error())
	runtime := New()
	defer runtime.Close()
	def := sourcestream.SourceDefinition{Name: "native", Protocol: sourcestream.MQTT, Endpoint: "mqtt://" + listener.Addr().String(), MQTT: &sourcestream.MQTTOptions{ClientID: "native", QoS: 1}}
	err = runtime.Probe(context.Background(), 991, def, sourcestream.Credential{})
	require.ErrorIs(t, err, sourcestream.ErrCredential)
	assertNativeDetail(t, err, strconv.Itoa(int(token.(*mqtt.ConnectToken).ReturnCode())), token.Error().Error())
}

func TestModbusNativeErrors(t *testing.T) {
	for _, remote := range []bool{false, true} {
		for _, operation := range []string{"read", "write"} {
			t.Run(strconv.FormatBool(remote)+"/"+operation, func(t *testing.T) {
				_, client, def, _ := remoteModbusFixture(t)
				var driver Driver = ModbusDriver{}
				if remote {
					driver = client
				}
				def.Modbus.Ranges[0].Address = 20
				input := map[string]any{"operation": operation}
				if operation == "write" {
					input["values"] = []int{3}
				}
				_, err := driver.Invoke(context.Background(), 991, def, sourcestream.Credential{}, "modbus:temperature", input)
				if operation == "write" {
					require.ErrorIs(t, err, sourcestream.ErrUnknownResult)
				} else {
					require.ErrorIs(t, err, ErrProtocol)
				}
				if !remote {
					require.ErrorIs(t, err, modbus.ErrIllegalDataAddress)
				}
				assertNativeDetail(t, err, "", modbus.ErrIllegalDataAddress.Error())
			})
		}
	}
}

func TestModbusNativeConnectionRefused(t *testing.T) {
	_, client, def, _ := remoteModbusFixture(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	def.Endpoint = "tcp://" + listener.Addr().String()
	require.NoError(t, listener.Close())
	for _, driver := range []Driver{ModbusDriver{}, client} {
		_, err = driver.Invoke(context.Background(), 992, def, sourcestream.Credential{}, "modbus:temperature", map[string]any{"operation": "read"})
		require.ErrorIs(t, err, ErrProtocol)
		detail := sourcestream.NativeErrorInfo(err)
		require.Equal(t, strconv.Itoa(int(syscall.ECONNREFUSED)), detail.Code)
		require.Contains(t, detail.Message, "connection refused")
		require.Contains(t, detail.Message, listener.Addr().String())
	}
}

func TestOPCUANativeErrorWire(t *testing.T) {
	detail := sourcestream.NativeErrorDetail{Code: "BadFutureStatus", Message: "server diagnostic for ns=2;s=Pump"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The unified runtime routes every protocol under its own prefix, so the
		// OPC UA driver speaks /opcua/... while the handler sees bare paths.
		path := strings.TrimPrefix(r.URL.Path, "/opcua")
		if path == "/readyz" {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if path == "/watch" {
			var request opcuaRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || !request.NamespaceIndexPinned || request.NamespaceURIs["2"] != "urn:plant" {
				http.Error(w, "missing namespace binding", http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "SourceStream.resourceScope", "diagnostic": detail})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"error": "SourceStream.resultUnknown", "diagnostic": detail})
	}))
	defer server.Close()
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
	}}
	defer transport.CloseIdleConnections()
	driver := &OPCUADriver{http: &http.Client{Transport: transport}}
	_, err := driver.Invoke(context.Background(), 992, sourcestream.SourceDefinition{}, sourcestream.Credential{}, "opcua:node", map[string]any{"operation": "write"})
	require.ErrorIs(t, err, sourcestream.ErrUnknownResult)
	assertNativeDetail(t, err, detail.Code, detail.Message)
	source := sourcestream.SourceDefinition{WatchNamespaceURIs: map[string]string{"2": "urn:plant"}, WatchNamespacePinned: true}
	err = driver.Watch(context.Background(), 992, source, sourcestream.Credential{}, nil)
	require.ErrorIs(t, err, ErrProtocol)
	assertNativeDetail(t, err, detail.Code, detail.Message)
}

func TestMQTTNativeConnectionRefused(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	require.NoError(t, listener.Close())
	runtime := New()
	defer runtime.Close()
	def := sourcestream.SourceDefinition{Name: "refused", Protocol: sourcestream.MQTT, Endpoint: "mqtt://" + address, MQTT: &sourcestream.MQTTOptions{ClientID: "refused", QoS: 1}}
	err = runtime.Probe(context.Background(), 993, def, sourcestream.Credential{})
	require.ErrorIs(t, err, ErrProtocol)
	require.ErrorIs(t, err, syscall.ECONNREFUSED)
	detail := sourcestream.NativeErrorInfo(err)
	require.Equal(t, strconv.Itoa(int(packets.ErrNetworkError)), detail.Code)
	require.Contains(t, detail.Message, "connection refused")
	require.Contains(t, detail.Message, address)
}
