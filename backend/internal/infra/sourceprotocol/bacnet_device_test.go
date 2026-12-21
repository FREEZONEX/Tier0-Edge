package sourceprotocol

import (
	"context"
	"encoding/binary"
	"math"
	"net"
	"sync"
	"testing"
	"time"

	"backend/internal/domain/sourcestream"
	"github.com/stretchr/testify/require"
)

// bacnetSimulator is a minimal BACnet/IP device whose replies are assembled from
// hand-written octets, not from the library's encoders. Comparing it against the
// adapter therefore checks the request bytes the adapter sends and the way it
// reads a real ComplexACK/SimpleACK, not just a shared round trip.
type bacnetSimulator struct {
	conn     net.PacketConn
	mu       sync.Mutex
	value    float32
	reads    int
	writes   int
	closed   bool
	readDone chan struct{}
}

func startBACnetSimulator(t *testing.T, value float32) *bacnetSimulator {
	t.Helper()
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	simulator := &bacnetSimulator{conn: conn, value: value, readDone: make(chan struct{}, 8)}
	go simulator.serve()
	t.Cleanup(func() {
		simulator.mu.Lock()
		simulator.closed = true
		simulator.mu.Unlock()
		_ = conn.Close()
	})
	return simulator
}

func (s *bacnetSimulator) address() string { return s.conn.LocalAddr().String() }

// serve answers confirmed ReadProperty and WriteProperty requests for
// analogInput:1 present-value (property 85).
func (s *bacnetSimulator) serve() {
	buffer := make([]byte, 1500)
	for {
		n, remote, err := s.conn.ReadFrom(buffer)
		if err != nil {
			return
		}
		request := buffer[:n]
		// BVLC(4) + NPDU(2) + ConfirmedRequest(APDU: type, maxseg, invoke, service).
		if len(request) < 10 || request[0] != 0x81 || request[6]>>4 != 0x0 {
			continue
		}
		invoke := request[8]
		service := request[9]
		objectType, instance, property := parseConfirmedReadWrite(request[10:])
		s.mu.Lock()
		switch service {
		case 12: // readProperty
			s.reads++
			value := s.value
			s.mu.Unlock()
			reply := complexACK(invoke, objectType, instance, property, value)
			_, _ = s.conn.WriteTo(reply, remote)
			select {
			case s.readDone <- struct{}{}:
			default:
			}
		case 15: // writeProperty
			next, ok := parseRealValue(request[10:])
			if ok {
				s.writes++
				s.value = next
			}
			s.mu.Unlock()
			_, _ = s.conn.WriteTo(simpleACK(invoke, service), remote)
		default:
			s.mu.Unlock()
		}
	}
}

// parseConfirmedReadWrite pulls the context tags of a confirmed request:
// object identifier (context 0), property identifier (context 1).
func parseConfirmedReadWrite(data []byte) (objectType uint16, instance uint32, property uint8) {
	if len(data) < 6 {
		return 0, 0, 0
	}
	if data[0]>>4 == 0 && data[0]&0x0F == 0x0C { // context tag 0, length 4
		raw := binary.BigEndian.Uint32(data[1:5])
		objectType = uint16(raw >> 22)
		instance = raw & 0x3FFFFF
		if len(data) > 5 && data[5]>>4 == 1 {
			property = data[6]
		}
	}
	return objectType, instance, property
}

// parseRealValue finds the opening tag 3 ... closing tag 3 pair and reads the
// application Real inside it.
func parseRealValue(data []byte) (float32, bool) {
	for i := 0; i+5 < len(data); i++ {
		if data[i] == 0x3E && data[i+1] == 0x44 {
			bits := binary.BigEndian.Uint32(data[i+2 : i+6])
			return math.Float32frombits(bits), true
		}
	}
	return 0, false
}

// complexACK builds BVLC + NPDU + ComplexACK carrying one Real present-value.
func complexACK(invoke byte, objectType uint16, instance uint32, property uint8, value float32) []byte {
	apdu := []byte{
		0x30, invoke, 0x0C, // ComplexACK, invoke id, readProperty
		0x0C, 0, 0, 0, 0, // context 0: object identifier
		0x19, property, // context 1: property identifier (enumerated, 1 octet)
		0x3E,             // opening tag 3
		0x44, 0, 0, 0, 0, // application tag 4: Real, 4 octets
		0x3F, // closing tag 3
	}
	binary.BigEndian.PutUint32(apdu[4:8], uint32(objectType)<<22|(instance&0x3FFFFF))
	bits := math.Float32bits(value)
	binary.BigEndian.PutUint32(apdu[12:16], bits)
	return frame(apdu)
}

// simpleACK builds BVLC + NPDU + SimpleACK for one service.
func simpleACK(invoke byte, service byte) []byte {
	return frame([]byte{0x20, invoke, service})
}

// frame wraps an APDU in NPDU and BVLC headers.
func frame(apdu []byte) []byte {
	length := 4 + 2 + len(apdu)
	out := make([]byte, 0, length)
	out = append(out, 0x81, 0x0A, byte(length>>8), byte(length))
	out = append(out, 0x01, 0x00) // NPDU version 1, no routing
	return append(out, apdu...)
}

// TestBACnetAgainstHandWrittenDevice drives the adapter against octets a
// device independent of the library's encoder produced.
func TestBACnetAgainstHandWrittenDevice(t *testing.T) {
	simulator := startBACnetSimulator(t, 21.5)
	handler := NewBACnetHandler()
	t.Cleanup(handler.Close)
	request := wireRequest{
		SourceID: 21,
		Definition: sourcestream.SourceDefinition{
			Name: "BACnet integration", Protocol: sourcestream.BACnet,
			Endpoint: "bacnet-ip://" + simulator.address(), RuntimeLocation: "local",
			BACnet: &sourcestream.BACnetOptions{DeviceInstance: 1001, Points: []sourcestream.BACnetPoint{
				{ID: "temperature", ObjectType: 0, Instance: 1, Property: 85, Writable: true},
			}},
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	require.NoError(t, handler.Probe(ctx, request))
	value, err := handler.Invoke(ctx, request, "bacnet:temperature", map[string]any{"operation": "read"})
	require.NoError(t, err)
	require.Equal(t, 21.5, value)

	_, err = handler.Invoke(ctx, request, "bacnet:temperature", map[string]any{"operation": "write", "value": 42.5})
	require.NoError(t, err)
	simulator.mu.Lock()
	written := simulator.value
	writes := simulator.writes
	simulator.mu.Unlock()
	require.Equal(t, int32(1), int32(writes))
	require.Equal(t, float32(42.5), written)

	value, err = handler.Invoke(ctx, request, "bacnet:temperature", map[string]any{"operation": "read"})
	require.NoError(t, err)
	require.Equal(t, 42.5, value)
}
