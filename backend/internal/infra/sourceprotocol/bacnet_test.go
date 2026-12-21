package sourceprotocol

import (
	"context"
	"errors"
	"sync"
	"testing"

	"backend/internal/domain/sourcestream"
	"github.com/stretchr/testify/require"
)

// fakeBACnetTransport scripts one controller.
type fakeBACnetTransport struct {
	mu      sync.Mutex
	values  map[string]float64
	reads   int
	writes  int
	closed  int
	readErr error
}

func (f *fakeBACnetTransport) key(objectType uint16, instance uint32, property uint8) string {
	return fmtKey(objectType, instance, property)
}

func fmtKey(objectType uint16, instance uint32, property uint8) string {
	return string(rune(objectType)) + "/" + string(rune(instance)) + "/" + string(rune(property))
}

func (f *fakeBACnetTransport) Read(objectType uint16, instance uint32, property uint8) (float64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	if f.readErr != nil {
		return 0, f.readErr
	}
	value, ok := f.values[f.key(objectType, instance, property)]
	if !ok {
		return 0, errors.New("no such object")
	}
	return value, nil
}

func (f *fakeBACnetTransport) Write(objectType uint16, instance uint32, property uint8, value float32) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes++
	f.values[f.key(objectType, instance, property)] = float64(value)
	return nil
}

func (f *fakeBACnetTransport) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed++
	return nil
}

func TestBACnetAddressDefaultsPort(t *testing.T) {
	address, err := bacnetAddress("bacnet-ip://10.1.2.3")
	require.NoError(t, err)
	require.Equal(t, "10.1.2.3:47808", address)
	address, err = bacnetAddress("bacnet-ip://10.1.2.3:57808")
	require.NoError(t, err)
	require.Equal(t, "10.1.2.3:57808", address)
	address, err = bacnetAddress("udp://10.1.2.3:47808")
	require.NoError(t, err)
	require.Equal(t, "10.1.2.3:47808", address)
	_, err = bacnetAddress("bacnet-ip://")
	require.Error(t, err)
}

func TestBACnetNativeResource(t *testing.T) {
	point := bacnetNativeResource(sourcestream.BACnetPoint{ID: "room_temp", ObjectType: 0, Instance: 1001, Property: 85, Unit: "°C"})
	require.Equal(t, "bacnet:room_temp", point.ID)
	require.NotContains(t, point.Models, sourcestream.Subscribe)
	require.Equal(t, uint16(0), point.Metadata["objectType"])
	require.Equal(t, "°C", point.Metadata["unit"])

	writable := bacnetNativeResource(sourcestream.BACnetPoint{ID: "setpoint", ObjectType: 2, Instance: 7, Property: 85, Writable: true})
	require.Contains(t, writable.Models, sourcestream.Subscribe)
}

func bacnetFixture(t *testing.T, points []sourcestream.BACnetPoint) (*bacnetHandler, *fakeBACnetTransport, wireRequest) {
	t.Helper()
	handler := &bacnetHandler{conns: map[int64]*bacnetConnection{}}
	fake := &fakeBACnetTransport{values: map[string]float64{}}
	handler.conns[11] = &bacnetConnection{address: "10.0.0.11:47808", transport: fake}
	request := wireRequest{
		SourceID: 11,
		Definition: sourcestream.SourceDefinition{
			Name: "BACnet fixture", Protocol: sourcestream.BACnet, Endpoint: "bacnet-ip://10.0.0.11:47808", RuntimeLocation: "local",
			BACnet: &sourcestream.BACnetOptions{DeviceInstance: 1001, Points: points},
		},
	}
	return handler, fake, request
}

func TestBACnetObjectTypeCompatibility(t *testing.T) {
	for _, tc := range []struct {
		decoded, requested uint16
		match              bool
	}{
		{0, 0, true}, {1, 1, true}, {2, 2, true},
		{4, 1, true}, {8, 2, true},
		{4, 2, false}, {8, 1, false}, {3, 1, false},
	} {
		require.Equal(t, tc.match, bacnetObjectTypeMatches(tc.decoded, tc.requested), tc)
	}
}

func TestBACnetInvokeReadWrite(t *testing.T) {
	handler, fake, request := bacnetFixture(t, []sourcestream.BACnetPoint{
		{ID: "temperature", ObjectType: 0, Instance: 1001, Property: 85},
		{ID: "setpoint", ObjectType: 2, Instance: 1001, Property: 85, Writable: true},
	})
	ctx := context.Background()
	fake.values[fake.key(0, 1001, 85)] = 21.5
	require.NoError(t, handler.Probe(ctx, request))

	value, err := handler.Invoke(ctx, request, "bacnet:temperature", map[string]any{"operation": "read"})
	require.NoError(t, err)
	require.Equal(t, 21.5, value)

	_, err = handler.Invoke(ctx, request, "bacnet:setpoint", map[string]any{"operation": "write", "value": float64(19)})
	require.NoError(t, err)
	require.Equal(t, 1, fake.writes)
	require.Equal(t, 19.0, fake.values[fake.key(2, 1001, 85)])

	// A read-only point rejects a write before touching the device.
	_, err = handler.Invoke(ctx, request, "bacnet:temperature", map[string]any{"operation": "write", "value": float64(1)})
	require.Error(t, err)
	require.Equal(t, 1, fake.writes)

	// A write without a numeric value is rejected.
	_, err = handler.Invoke(ctx, request, "bacnet:setpoint", map[string]any{"operation": "write", "value": "19"})
	require.Error(t, err)

	_, err = handler.Invoke(ctx, request, "bacnet:absent", map[string]any{"operation": "read"})
	require.Error(t, err)

	handler.Release(11)
	require.Equal(t, 1, fake.closed)
}

func TestBACnetProbeConnectionOnly(t *testing.T) {
	handler, _, request := bacnetFixture(t, nil)
	request.Definition.BACnet.Points = nil
	require.NoError(t, handler.Probe(context.Background(), request))
}

func TestBACnetDeviceFailureIsUnavailable(t *testing.T) {
	handler, fake, request := bacnetFixture(t, []sourcestream.BACnetPoint{{ID: "x", ObjectType: 0, Instance: 1, Property: 85}})
	fake.readErr = errors.New("timeout")
	_, err := handler.Invoke(context.Background(), request, "bacnet:x", map[string]any{"operation": "read"})
	require.Error(t, err)
	require.Equal(t, wireProtocolFailed, wireCodeOf(err))
}
