package sourceprotocol

import (
	"context"
	"errors"
	"math"
	"sync"
	"testing"
	"time"

	"backend/internal/domain/sourcestream"
	"github.com/stretchr/testify/require"
)

// fakeKNXTransport scripts one gateway.
type fakeKNXTransport struct {
	mu      sync.Mutex
	values  map[string][]byte
	reads   int
	writes  int
	closed  int
	readErr error
}

func (f *fakeKNXTransport) Read(ctx context.Context, group string, timeout time.Duration) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	if f.readErr != nil {
		return nil, f.readErr
	}
	value, ok := f.values[group]
	if !ok {
		return nil, errors.New("no value")
	}
	return value, nil
}

func (f *fakeKNXTransport) Write(group string, data []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes++
	f.values[group] = append([]byte(nil), data...)
	return nil
}

func (f *fakeKNXTransport) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed++
	return nil
}

func TestGatewayAddressDefaultsPort(t *testing.T) {
	address, err := gatewayAddress("knxnet-ip://192.168.1.10")
	require.NoError(t, err)
	require.Equal(t, "192.168.1.10:3671", address)
	address, err = gatewayAddress("knxnet-ip://192.168.1.10:13671")
	require.NoError(t, err)
	require.Equal(t, "192.168.1.10:13671", address)
	_, err = gatewayAddress("knxnet-ip://")
	require.Error(t, err)
}

func TestKNXCompactFalseResponseDecodesAValidZero(t *testing.T) {
	// cEMI L_Data.ind, addInfoLen=0, group frame, source 0x1101, destination 0x0801,
	// NPDU=1 (one-data-octet TPDU): TPCI=0, APCI=GroupResponse (1), low payload=0.
	frame := []byte{
		knxCemiLDataInd, 0x00,
		0xBC, 0xE0,
		0x11, 0x01,
		0x08, 0x01,
		0x01,
		0x00, 0x40,
	}
	_, _, apci, payload, group, ok := parseGroupCEMI(frame)
	require.True(t, ok)
	require.True(t, group)
	require.Equal(t, knxAPCIGroupResponse, apci)
	require.Equal(t, []byte{0}, payload)
	value, err := decodeKNXValue("1.001", payload)
	require.NoError(t, err)
	require.Equal(t, false, value)
}

func TestKNXFloat16RoundTrip(t *testing.T) {
	for _, value := range []float64{-273.0, -100.5, -1.25, 0, 0.01, 1.0, 21.5, 100.75, 670760} {
		raw := encodeKNXFloat16(value)
		decoded := decodeKNXFloat16(raw[0], raw[1])
		// The encoding keeps a 4-bit exponent, so its resolution is one
		// hundredth scaled by that exponent; compare within one step.
		quantum := 0.01
		scale := 1.0
		for quantum*scale < math.Abs(value) {
			scale *= 2
			if scale > 32768 {
				break
			}
		}
		require.InDelta(t, value, decoded, quantum*scale, "value %v encoded as %x", value, raw)
	}
	// The encoding carries the sign bit and a bounded mantissa.
	raw := encodeKNXFloat16(-21.5)
	require.Equal(t, byte(0x80), raw[0]&0x80)
}

func TestKNXValueEncoding(t *testing.T) {
	raw, err := encodeKNXValue("1.001", true)
	require.NoError(t, err)
	require.Equal(t, []byte{1}, raw)
	value, err := decodeKNXValue("1.001", []byte{0})
	require.NoError(t, err)
	require.Equal(t, false, value)

	raw, err = encodeKNXValue("5.001", float64(200))
	require.NoError(t, err)
	require.Equal(t, []byte{200}, raw)
	value, err = decodeKNXValue("5.001", raw)
	require.NoError(t, err)
	require.Equal(t, int64(200), value)

	raw, err = encodeKNXValue("12.001", float64(70000))
	require.NoError(t, err)
	value, err = decodeKNXValue("12.001", raw)
	require.NoError(t, err)
	require.Equal(t, int64(70000), value)

	raw, err = encodeKNXValue("13.001", float64(-70000))
	require.NoError(t, err)
	value, err = decodeKNXValue("13.001", raw)
	require.NoError(t, err)
	require.Equal(t, int64(-70000), value)

	raw, err = encodeKNXValue("14.056", float64(1234.5))
	require.NoError(t, err)
	value, err = decodeKNXValue("14.056", raw)
	require.NoError(t, err)
	require.Equal(t, 1234.5, value)

	// Type, range and width violations fail instead of being coerced.
	_, err = encodeKNXValue("1.001", "true")
	require.Error(t, err)
	_, err = encodeKNXValue("5.001", float64(300))
	require.Error(t, err)
	_, err = encodeKNXValue("13.001", float64(2147483648))
	require.Error(t, err)
	_, err = encodeKNXValue("2.001", float64(1))
	require.Error(t, err)
	_, err = decodeKNXValue("9.001", []byte{0x00})
	require.Error(t, err)
}

func knxFixture(t *testing.T, points []sourcestream.KNXPoint) (*knxHandler, *fakeKNXTransport, wireRequest) {
	t.Helper()
	handler := &knxHandler{tunnels: map[int64]*knxConnection{}}
	fake := &fakeKNXTransport{values: map[string][]byte{}}
	handler.tunnels[9] = &knxConnection{address: "10.0.0.9:3671", transport: fake}
	request := wireRequest{
		SourceID: 9,
		Definition: sourcestream.SourceDefinition{
			Name: "KNX fixture", Protocol: sourcestream.KNXnet, Endpoint: "knxnet-ip://10.0.0.9:3671", RuntimeLocation: "local",
			KNX: &sourcestream.KNXOptions{Points: points},
		},
	}
	return handler, fake, request
}

func TestKNXInvokeReadWrite(t *testing.T) {
	handler, fake, request := knxFixture(t, []sourcestream.KNXPoint{
		{ID: "temperature", GroupAddress: "1/2/3", DPT: "9.001", Unit: "°C"},
		{ID: "setpoint", GroupAddress: "1/2/4", DPT: "9.001", Writable: true},
		{ID: "lamp", GroupAddress: "0/0/1", DPT: "1.001"},
	})
	ctx := context.Background()
	require.NoError(t, handler.Probe(ctx, request))

	encoded, err := encodeKNXValue("9.001", float64(21.5))
	require.NoError(t, err)
	fake.values["1/2/3"] = encoded
	value, err := handler.Invoke(ctx, request, "knx:temperature", map[string]any{"operation": "read"})
	require.NoError(t, err)
	require.InDelta(t, 21.5, value.(float64), 0.02)

	_, err = handler.Invoke(ctx, request, "knx:setpoint", map[string]any{"operation": "write", "value": float64(19)})
	require.NoError(t, err)
	require.Equal(t, 1, fake.writes)
	require.NotEmpty(t, fake.values["1/2/4"])

	// A read-only point rejects a write before touching the bus.
	_, err = handler.Invoke(ctx, request, "knx:lamp", map[string]any{"operation": "write", "value": true})
	require.Error(t, err)
	require.Equal(t, 1, fake.writes)

	_, err = handler.Invoke(ctx, request, "knx:absent", map[string]any{"operation": "read"})
	require.Error(t, err)

	handler.Release(9)
	require.Equal(t, 1, fake.closed)
}

func TestKNXNativeResource(t *testing.T) {
	point := knxNativeResource(sourcestream.KNXPoint{ID: "co2", GroupAddress: "2/1/0", DPT: "9.008", Writable: true, Unit: "ppm"})
	require.Equal(t, "knx:co2", point.ID)
	require.Contains(t, point.Models, sourcestream.Subscribe)
	require.Equal(t, "2/1/0", point.Metadata["groupAddress"])
	require.Equal(t, "ppm", point.Metadata["unit"])
}

func TestKNXDiscoverDeclaredPoints(t *testing.T) {
	handler, _, request := knxFixture(t, []sourcestream.KNXPoint{
		{ID: "a", GroupAddress: "1/1/1", DPT: "1.001"},
		{ID: "b", GroupAddress: "1/1/2", DPT: "5.001"},
	})
	resources, err := handler.Discover(context.Background(), request)
	require.NoError(t, err)
	require.Len(t, resources, 2)
	require.Equal(t, "knx:a", resources[0].ID)
}

func TestKNXReadTimeoutIsUnavailable(t *testing.T) {
	handler, fake, request := knxFixture(t, []sourcestream.KNXPoint{{ID: "x", GroupAddress: "1/1/1", DPT: "1.001"}})
	fake.readErr = errors.New("no response")
	_, err := handler.Invoke(context.Background(), request, "knx:x", map[string]any{"operation": "read"})
	require.Error(t, err)
	require.Equal(t, wireProtocolFailed, wireCodeOf(err))
}
