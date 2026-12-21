package sourceprotocol

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"backend/internal/domain/sourcestream"
)

// knxDeviceResponder acts as a bus device behind the simulated gateway: a
// second tunnel client of the same knxd built on the adapter's own knxnetip
// client. The gateway forwards group telegrams between tunnels, so the
// adapter's GroupValueRead reaches this responder and its GroupValueResponse
// reaches the adapter. Group writes update the responder's value table, which
// is the device-state change the round trip asserts on.
type knxDeviceResponder struct {
	client *knxTunnelClient

	mu     sync.Mutex
	values map[string][]byte
}

// startKNXDeviceResponder opens the second tunnel and answers reads in the
// background.
func startKNXDeviceResponder(t *testing.T, gateway string, initial map[string][]byte) *knxDeviceResponder {
	t.Helper()
	responder := &knxDeviceResponder{client: newKNXTunnelClient(gateway), values: initial}
	responder.client.onEvent(responder.handle)
	t.Cleanup(responder.close)
	if err := responder.client.ensureConnected(); err != nil {
		t.Fatalf("responder tunnel connect: %v", err)
	}
	return responder
}

// handle answers reads with the stored value and records writes. It runs on
// its own goroutine per telegram, so all shared state stays behind the mutex.
func (r *knxDeviceResponder) handle(event knxGroupEvent) {
	switch event.APCI {
	case knxAPCIGroupRead:
		r.mu.Lock()
		data := r.values[event.Group]
		r.mu.Unlock()
		if len(data) == 0 {
			data = []byte{0}
		}
		response := make([]byte, len(data))
		copy(response, data)
		_ = r.client.sendGroupRequest(knxAPCIGroupResponse, event.Group, response)
	case knxAPCIGroupWrite:
		stored := make([]byte, len(event.Payload))
		copy(stored, event.Payload)
		r.mu.Lock()
		r.values[event.Group] = stored
		r.mu.Unlock()
	}
}

// stored returns a copy of the responder's current value for one group address.
func (r *knxDeviceResponder) stored(group string) []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	data := r.values[group]
	copyOf := make([]byte, len(data))
	copy(copyOf, data)
	return copyOf
}

func (r *knxDeviceResponder) close() { _ = r.client.Close() }

// knxBusMonitor runs knxd's own vbusmonitor1 as the independent judge of what
// reached the bus. Assertions on its decoded output cannot be fooled by a bug
// in the adapter's own encoding or decoding.
type knxBusMonitor struct {
	cmd *exec.Cmd

	mu    sync.Mutex
	lines []string
}

// startKNXBusMonitor launches the monitor against the gateway's eibd socket.
// knxtool is a C program whose stdout becomes fully buffered on a pipe, so it
// runs under stdbuf -oL; without that the decodes only surface once 4 KiB of
// output accumulated, which makes the assertions time out intermittently.
func startKNXBusMonitor(t *testing.T) *knxBusMonitor {
	t.Helper()
	monitorPath := "/usr/lib/knxd/vbusmonitor1"
	if _, err := os.Stat(monitorPath); err != nil {
		t.Fatalf("knxd vbusmonitor1 is required as the independent judge: %v", err)
	}
	stdbufPath, err := exec.LookPath("stdbuf")
	if err != nil {
		t.Fatalf("stdbuf is required to keep the monitor unbuffered: %v", err)
	}
	cmd := exec.Command(stdbufPath, "-oL", monitorPath, "ip:localhost:6720")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("vbusmonitor stdout pipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start vbusmonitor1: %v", err)
	}
	monitor := &knxBusMonitor{cmd: cmd}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			line := scanner.Text()
			monitor.mu.Lock()
			monitor.lines = append(monitor.lines, line)
			monitor.mu.Unlock()
		}
	}()
	return monitor
}

// sawWrite reports whether the monitor already decoded an A_GroupValue_Write
// carrying exactly the expected payload to the given group address.
func (m *knxBusMonitor) sawWrite(group string, payload []byte) bool {
	want := append([]byte(nil), payload...)
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, line := range m.lines {
		if !strings.Contains(line, "to "+group+" ") {
			continue
		}
		if data, ok := knxMonitorWritePayload(line); ok && bytes.Equal(data, want) {
			return true
		}
	}
	return false
}

// awaitWrite waits until the monitor decoded an A_GroupValue_Write carrying
// exactly the expected payload to the given group address.
func (m *knxBusMonitor) awaitWrite(group string, payload []byte, timeout time.Duration) error {
	scanned := 0
	deadline := time.Now().Add(timeout)
	for {
		m.mu.Lock()
		fresh := m.lines[scanned:]
		scanned += len(fresh)
		m.mu.Unlock()
		for _, line := range fresh {
			if !strings.Contains(line, "to "+group+" ") {
				continue
			}
			if data, ok := knxMonitorWritePayload(line); ok && bytes.Equal(data, append([]byte(nil), payload...)) {
				return nil
			}
		}
		if time.Now().After(deadline) {
			m.mu.Lock()
			recent := append([]string(nil), m.lines...)
			m.mu.Unlock()
			if len(recent) > 10 {
				recent = recent[len(recent)-10:]
			}
			return fmt.Errorf("monitor saw no A_GroupValue_Write % x to %s within %s; recent decodes: %s",
				payload, group, timeout, strings.Join(recent, " || "))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// injectGroupValueWrite pushes one frame into the bus through knxd's own eibd
// socket, as an outside sender would.
func injectGroupValueWrite(t *testing.T, group string, payload []byte) error {
	t.Helper()
	args := []string{"ip:localhost:6720", group}
	for _, b := range payload {
		args = append(args, fmt.Sprintf("0x%02X", b))
	}
	_, err := exec.Command("/usr/lib/knxd/groupsocketwrite", args...).CombinedOutput()
	return err
}

// knxMonitorWritePayload extracts the payload bytes knxd printed after
// A_GroupValue_Write on one monitor line.
func knxMonitorWritePayload(line string) ([]byte, bool) {
	const marker = "A_GroupValue_Write "
	index := strings.Index(line, marker)
	if index < 0 {
		return nil, false
	}
	fields := strings.Fields(line[index+len(marker):])
	var data []byte
	for _, field := range fields {
		if len(field) != 2 {
			break
		}
		decoded, err := hex.DecodeString(field)
		if err != nil {
			break
		}
		data = append(data, decoded[0])
	}
	if len(data) == 0 {
		return nil, false
	}
	return data, true
}

// TestKNXAgainstSimulatedGateway exercises the adapter against an independent
// KNXnet/IP gateway (knxd in ets_router mode), a device responder on a second
// tunnel of the same client code, and knxd's bus monitor as the independent
// decoder of record. It is opt-in:
//
//	TEST_KNX_ENDPOINT=knxnet-ip://127.0.0.1:3671 go test -run TestKNXAgainstSimulatedGateway
func TestKNXAgainstSimulatedGateway(t *testing.T) {
	endpoint := os.Getenv("TEST_KNX_ENDPOINT")
	if endpoint == "" {
		t.Skip("set TEST_KNX_ENDPOINT to a KNXnet/IP gateway to run this integration check")
	}
	gateway, err := gatewayAddress(endpoint)
	require.NoError(t, err)

	monitor := startKNXBusMonitor(t)

	// The monitor needs a moment to attach to the gateway; injecting sentinel
	// frames until knxd decodes one proves the independent judge is live
	// before any traffic under test exists, so nothing can be missed.
	sentinel := []byte{0xAA}
	require.Eventually(t, func() bool {
		if err := injectGroupValueWrite(t, "1/2/6", sentinel); err != nil {
			return false
		}
		return monitor.sawWrite("1/2/6", sentinel)
	}, 5*time.Second, 100*time.Millisecond, "bus monitor must attach and decode sentinel writes")

	encodedTemperature := encodeKNXFloat16(21.5)
	responder := startKNXDeviceResponder(t, gateway, map[string][]byte{
		"1/2/3": {1},                                            // DPT 1.001 switch, on
		"1/2/4": {encodedTemperature[0], encodedTemperature[1]}, // DPT 9.001 room temperature
		"1/2/5": {50},                                           // DPT 5.001 brightness percentage
	})

	handler := NewKNXHandler()
	t.Cleanup(handler.Close)
	request := wireRequest{
		SourceID: 92,
		Definition: sourcestream.SourceDefinition{
			Name: "KNX integration", Protocol: sourcestream.KNXnet, Endpoint: endpoint, RuntimeLocation: "local",
			KNX: &sourcestream.KNXOptions{PollIntervalMs: 200, Points: []sourcestream.KNXPoint{
				{ID: "lamp", GroupAddress: "1/2/3", DPT: "1.001"},
				{ID: "temperature", GroupAddress: "1/2/4", DPT: "9.001", Writable: true, Unit: "°C"},
				{ID: "brightness", GroupAddress: "1/2/5", DPT: "5.001", Writable: true, Unit: "%"},
			}},
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Probe opens the tunnel; the gateway hands out one of its client addresses.
	require.NoError(t, handler.Probe(ctx, request))

	resources, err := handler.Discover(ctx, request)
	require.NoError(t, err)
	require.Len(t, resources, 3)
	declared := map[string]sourcestream.NativeResource{}
	for _, resource := range resources {
		declared[resource.ID] = resource
	}
	for _, id := range []string{"knx:lamp", "knx:temperature", "knx:brightness"} {
		resource, ok := declared[id]
		require.True(t, ok, "missing declared resource %s", id)
		require.Equal(t, sourcestream.RequestReply, resource.Models[1])
	}

	// Each point reads the responder's initial value through the bus.
	value, err := handler.Invoke(ctx, request, "knx:lamp", map[string]any{"operation": "read"})
	require.NoError(t, err)
	require.Equal(t, true, value)

	value, err = handler.Invoke(ctx, request, "knx:temperature", map[string]any{"operation": "read"})
	require.NoError(t, err)
	require.InDelta(t, 21.5, value.(float64), 0.02)

	value, err = handler.Invoke(ctx, request, "knx:brightness", map[string]any{"operation": "read"})
	require.NoError(t, err)
	require.Equal(t, int64(50), value)

	// Writing the temperature must reach the bus with the exact DPT9 bytes of
	// 23.5. The monitor decode is the independent verification of the wire
	// format; the responder table only proves the frame was routed.
	receipt, err := handler.Invoke(ctx, request, "knx:temperature", map[string]any{"operation": "write", "value": float64(23.5)})
	require.NoError(t, err)
	require.Equal(t, "operation-accepted", receipt.(map[string]any)["receipt"])

	expected23, err := encodeKNXValue("9.001", float64(23.5))
	require.NoError(t, err)
	require.NoError(t, monitor.awaitWrite("1/2/4", expected23, 2*time.Second),
		"knxd must decode the DPT9 write of 23.5 on the bus")
	require.Eventually(t, func() bool {
		return bytes.Equal(responder.stored("1/2/4"), expected23)
	}, 2*time.Second, 10*time.Millisecond, "responder value table must receive the write")

	value, err = handler.Invoke(ctx, request, "knx:temperature", map[string]any{"operation": "read"})
	require.NoError(t, err)
	require.InDelta(t, 23.5, value.(float64), 0.02)

	// A one-octet write keeps its full octet on the wire. knx-go truncated it
	// to six bits through its APCI packing; 0x80 used to arrive as 0x00.
	receipt, err = handler.Invoke(ctx, request, "knx:brightness", map[string]any{"operation": "write", "value": float64(128)})
	require.NoError(t, err)
	require.NoError(t, monitor.awaitWrite("1/2/5", []byte{0x80}, 2*time.Second),
		"knxd must decode the one-octet 0x80 write unchanged")
	require.Eventually(t, func() bool {
		return bytes.Equal(responder.stored("1/2/5"), []byte{0x80})
	}, 2*time.Second, 10*time.Millisecond)

	value, err = handler.Invoke(ctx, request, "knx:brightness", map[string]any{"operation": "read"})
	require.NoError(t, err)
	require.Equal(t, int64(128), value)

	// A negative DPT9 value keeps the sign bit of the high octet on the wire.
	expectedNegative := encodeKNXFloat16(-12.5)
	receipt, err = handler.Invoke(ctx, request, "knx:temperature", map[string]any{"operation": "write", "value": float64(-12.5)})
	require.NoError(t, err)
	require.NoError(t, monitor.awaitWrite("1/2/4", expectedNegative[:], 2*time.Second),
		"knxd must decode the negative DPT9 write with its sign octet")
	require.Eventually(t, func() bool {
		return bytes.Equal(responder.stored("1/2/4"), expectedNegative[:])
	}, 2*time.Second, 10*time.Millisecond)

	value, err = handler.Invoke(ctx, request, "knx:temperature", map[string]any{"operation": "read"})
	require.NoError(t, err)
	require.InDelta(t, -12.5, value.(float64), 0.02)

	// An outside sender injects a standard frame through knxd's own eibd
	// socket; the adapter must parse it the way the gateway decodes it.
	require.NoError(t, injectGroupValueWrite(t, "1/2/4", []byte{0x0C, 0x1A}),
		"groupsocketwrite must accept the standard frame injection")
	require.NoError(t, monitor.awaitWrite("1/2/4", []byte{0x0C, 0x1A}, 2*time.Second),
		"the injected frame must reach the bus unchanged")
	value, err = handler.Invoke(ctx, request, "knx:temperature", map[string]any{"operation": "read"})
	require.NoError(t, err)
	// 0x0C 0x1A decodes as mantissa 1050 with exponent 1, i.e. 21.0 degrees;
	// the read must return exactly what the bus carried.
	require.InDelta(t, 21.0, value.(float64), 0.02)

	// Watch streams one polled round of every declared point; the served
	// values are the responder's live table.
	runtime := NewFieldbusRuntime(handler)
	server := httptest.NewServer(runtime)
	t.Cleanup(server.Close)
	watchCtx, watchCancel := context.WithCancel(context.Background())
	defer watchCancel()
	body, err := json.Marshal(request)
	require.NoError(t, err)
	httpRequest, err := http.NewRequestWithContext(watchCtx, http.MethodPost, server.URL+"/watch", bytes.NewReader(body))
	require.NoError(t, err)
	httpRequest.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(httpRequest)
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)

	watched := map[string]any{}
	scanner := bufio.NewScanner(response.Body)
	for len(watched) < 3 && scanner.Scan() {
		var event struct {
			ResourceRef string          `json:"resourceRef"`
			Data        json.RawMessage `json:"data"`
			Error       string          `json:"error"`
		}
		require.NoError(t, json.Unmarshal(scanner.Bytes(), &event))
		require.Empty(t, event.Error)
		var parsed any
		require.NoError(t, json.Unmarshal(event.Data, &parsed))
		watched[event.ResourceRef] = parsed
	}
	require.Len(t, watched, 3)
	require.Equal(t, true, watched["knx:lamp"])
	require.InDelta(t, 21.0, watched["knx:temperature"].(float64), 0.02)
	require.InDelta(t, 128.0, watched["knx:brightness"].(float64), 0)
}
