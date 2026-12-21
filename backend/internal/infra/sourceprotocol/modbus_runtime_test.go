package sourceprotocol

// 私有 Unix socket + 真实 Modbus TCP：验证连接复用、Source 隔离、背压、
// 首轮完整采集就绪、配置释放、忙槽和写操作结果未知，不使用 HTTP 协议替身。
import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"backend/internal/domain/sourcestream"
	"backend/internal/infra/sourceruntime"
	"github.com/simonvetter/modbus"
	"github.com/stretchr/testify/require"
)

// mountedModbus puts the adapter behind the real source-runtime routing, so the
// driver's prefixed paths and the isolation wrapper are what gets exercised.
func mountedModbus(t *testing.T, runtime *ModbusRuntime) http.Handler {
	t.Helper()
	routed, err := sourceruntime.New(sourceruntime.Protocol{Name: "modbus", Handler: runtime})
	require.NoError(t, err)
	return routed
}

func remoteModbusFixture(t *testing.T) (*ModbusRuntime, *RemoteModbusDriver, sourcestream.SourceDefinition, *registerFixture) {
	t.Helper()
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	endpoint := "tcp://" + probe.Addr().String()
	require.NoError(t, probe.Close())
	fixture := &registerFixture{}
	fixture.registers[0] = 37
	device, err := modbus.NewServer(&modbus.ServerConfiguration{URL: endpoint, Timeout: time.Second, MaxClients: 10, Logger: log.New(io.Discard, "", 0)}, fixture)
	require.NoError(t, err)
	require.NoError(t, device.Start())
	t.Cleanup(func() { require.NoError(t, device.Stop()) })
	runtime := NewModbusRuntime()
	socket := filepath.Join(t.TempDir(), "r.sock")
	listener, err := net.Listen("unix", socket)
	require.NoError(t, err)
	server := &http.Server{Handler: mountedModbus(t, runtime), ReadHeaderTimeout: time.Second}
	go func() { _ = server.Serve(listener) }()
	client := NewRemoteModbus(socket)
	t.Cleanup(func() { client.Close(); runtime.Close(); _ = server.Close() })
	def := sourcestream.SourceDefinition{Name: "Protocol fixture", Protocol: sourcestream.ModbusTCP, Endpoint: endpoint, RuntimeLocation: "local", Modbus: &sourcestream.ModbusOptions{UnitID: 7, PollIntervalMs: 100, Ranges: []sourcestream.ModbusRange{
		{ID: "temperature", Table: "holding-register", Address: 0, Quantity: 1},
		{ID: "switch", Table: "coil", Address: 0, Quantity: 1},
	}}}
	return runtime, client, def, fixture
}

func TestRemoteModbusIPC(t *testing.T) {
	runtime, client, def, fixture := remoteModbusFixture(t)
	ctx, cancel := context.WithTimeout(WithSourceRevision(context.Background(), 1), 5*time.Second)
	defer cancel()
	credential := sourcestream.Credential{}
	require.NoError(t, client.Ready(ctx))
	require.NoError(t, client.Probe(ctx, 11, def, credential))
	resources, err := client.Discover(ctx, 11, def, credential, "")
	require.NoError(t, err)
	require.Len(t, resources, 2)
	read, err := client.Invoke(ctx, 11, def, credential, "modbus:temperature", map[string]any{"operation": "read"})
	require.NoError(t, err)
	require.Equal(t, float64(37), read.(map[string]any)["values"].([]any)[0])
	_, err = client.Invoke(ctx, 11, def, credential, "modbus:temperature", map[string]any{"operation": "write", "values": []int{42}})
	require.NoError(t, err)
	_, err = client.Invoke(ctx, 11, def, credential, "modbus:switch", map[string]any{"operation": "write", "values": []bool{true}})
	require.NoError(t, err)
	_, err = client.Invoke(ctx, 22, def, credential, "modbus:temperature", map[string]any{"operation": "read"})
	require.NoError(t, err)
	pool := runtime.runtime.drivers[sourcestream.ModbusTCP].(ModbusDriver).pool
	pool.mu.Lock()
	count := len(pool.entries)
	pool.mu.Unlock()
	require.Equal(t, 2, count, "operations reuse one lease per Source")
	client.ReleaseSource(11)
	pool.mu.Lock()
	count = len(pool.entries)
	pool.mu.Unlock()
	require.Equal(t, 1, count)
	fixture.mu.Lock()
	fixture.delayWrite = 250 * time.Millisecond
	fixture.mu.Unlock()
	short, stop := context.WithTimeout(ctx, 50*time.Millisecond)
	defer stop()
	_, err = client.Invoke(short, 22, def, credential, "modbus:temperature", map[string]any{"operation": "write", "values": []int{51}})
	require.ErrorIs(t, err, sourcestream.ErrUnknownResult)
	fixture.mu.Lock()
	require.Equal(t, uint16(51), fixture.registers[0])
	fixture.mu.Unlock()
}

func TestRemoteModbusWatch(t *testing.T) {
	_, client, def, _ := remoteModbusFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	accepted, ready := 0, 0
	ctx = sourcestream.WithWatchObserver(ctx, func(value bool) {
		if value {
			ready++
			require.Equal(t, 2, accepted)
			cancel()
		}
	})
	err := client.Watch(ctx, 1, def, sourcestream.Credential{}, func(event Input) error { accepted++; require.NotEmpty(t, event.ResourceRef); return nil })
	require.Error(t, err)
	require.Equal(t, 1, ready)
	require.Equal(t, 2, accepted)
}

func TestRemoteModbusWatchFailure(t *testing.T) {
	_, client, def, _ := remoteModbusFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ready := false
	ctx = sourcestream.WithWatchObserver(ctx, func(value bool) { ready = ready || value })
	stop := errors.New("durable ingress rejected")
	err := client.Watch(ctx, 1, def, sourcestream.Credential{}, func(Input) error { return stop })
	require.ErrorIs(t, err, stop)
	require.False(t, ready, "socket acceptance is not durable ingress acceptance")
}

func TestRemoteModbusReadPreservesDeviceTransportFailure(t *testing.T) {
	_, client, def, _ := remoteModbusFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	read := map[string]any{"operation": "read"}
	_, err := client.Invoke(ctx, 7, def, sourcestream.Credential{}, "modbus:temperature", read)
	require.NoError(t, err)

	badPoint := def.Connection()
	badPoint.Modbus.Ranges[0].Address = 20
	_, err = client.Invoke(ctx, 8, badPoint, sourcestream.Credential{}, "modbus:temperature", read)
	require.ErrorIs(t, err, ErrProtocol)
	require.NotErrorIs(t, err, sourcestream.ErrSourceTransportDisconnected)
	require.ErrorIs(t, err, sourcestream.ErrSourcePointRejected)

	disconnect, connections := startDisconnectProxy(t, def.Endpoint, "disconnect")
	def.Endpoint = disconnect
	_, err = client.Invoke(ctx, 9, def, sourcestream.Credential{}, "modbus:temperature", read)
	require.ErrorIs(t, err, ErrProtocol)
	require.ErrorIs(t, err, sourcestream.ErrSourceTransportDisconnected)
	require.EqualValues(t, 2, connections.Load(), "IPC reports failure only after the existing single reconnect")
}

func TestRemoteModbusUnavailable(t *testing.T) {
	client := NewRemoteModbus(filepath.Join(t.TempDir(), "absent.sock"))
	defer client.Close()
	require.ErrorIs(t, client.Ready(context.Background()), sourcestream.ErrUnavailable)
	_, err := client.Invoke(context.Background(), 1, sourcestream.SourceDefinition{}, sourcestream.Credential{}, "x", map[string]any{"operation": "write"})
	require.ErrorIs(t, err, sourcestream.ErrUnknownResult, "a mutating transport failure must never invite replay")
	runtime, live, def, _ := remoteModbusFixture(t)
	for i := 0; i < cap(runtime.ops); i++ {
		runtime.ops <- struct{}{}
	}
	require.ErrorIs(t, live.Probe(context.Background(), 1, def, sourcestream.Credential{}), sourcestream.ErrUnavailable)
	for i := 0; i < cap(runtime.ops); i++ {
		<-runtime.ops
	}
	require.NoError(t, live.Probe(context.Background(), 1, def, sourcestream.Credential{}))
}

func TestModbusManualPollCompletesOneRound(t *testing.T) {
	_, client, def, _ := remoteModbusFixture(t)
	runtime := New()
	runtime.Register(sourcestream.ModbusTCP, client)
	defer runtime.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var seen []string
	require.NoError(t, runtime.PollOnce(ctx, 1, def, sourcestream.Credential{}, func(in Input) error { seen = append(seen, in.ResourceRef); return nil }))
	require.Len(t, seen, 2)
	require.NotEqual(t, seen[0], seen[1])
	require.NoError(t, ctx.Err())
}

func TestRemoteModbusDeadlineBeforeFirstSample(t *testing.T) {
	_, driver, def, fixture := remoteModbusFixture(t)
	def.WatchOnce = true
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	// Hold the first response. Neither an event nor an ACK is available.
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	result := make(chan error, 1)
	go func() {
		result <- driver.Watch(ctx, 7, def, sourcestream.Credential{}, func(Input) error { return errors.New("unexpected event") })
	}()
	select {
	case err := <-result:
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(2 * time.Second):
		t.Fatal("deadline did not unblock the pending Modbus request")
	}
}
