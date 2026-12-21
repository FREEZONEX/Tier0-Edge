package sourceprotocol

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"backend/internal/domain/sourcestream"
)

// knxHandler serves KNX installations through a KNXnet/IP tunnel. Group
// addresses are read with a GroupValueRead on the bus and written with a
// GroupValueWrite; the data point type of each address is declared, because the
// wire carries raw octets only.
type knxHandler struct {
	mu      sync.Mutex
	tunnels map[int64]*knxConnection
}

type knxConnection struct {
	mu        sync.Mutex
	transport knxTransport
	address   string
}

// knxTransport is the gateway surface the handler uses.
type knxTransport interface {
	// Read requests one group address and waits for its response.
	Read(ctx context.Context, group string, timeout time.Duration) ([]byte, error)
	// Write sends one group address value.
	Write(group string, data []byte) error
	Close() error
}

func NewKNXHandler() FieldbusHandler { return &knxHandler{tunnels: make(map[int64]*knxConnection)} }

func (h *knxHandler) Protocol() sourcestream.Protocol { return sourcestream.KNXnet }

func (h *knxHandler) Close() {
	h.mu.Lock()
	connections := h.tunnels
	h.tunnels = make(map[int64]*knxConnection)
	h.mu.Unlock()
	for _, connection := range connections {
		_ = connection.transport.Close()
	}
}

func (h *knxHandler) Release(sourceID int64) {
	h.mu.Lock()
	connection := h.tunnels[sourceID]
	delete(h.tunnels, sourceID)
	h.mu.Unlock()
	if connection != nil {
		_ = connection.transport.Close()
	}
}

// gatewayAddress strips the scheme and applies the KNXnet/IP default port.
func gatewayAddress(endpoint string) (string, error) {
	trimmed := strings.TrimPrefix(endpoint, "knxnet-ip://")
	host, port, err := net.SplitHostPort(trimmed)
	if err != nil {
		host, port = trimmed, "3671"
	}
	if host == "" || port == "" {
		return "", wireFailure(wireProtocolFailed, fmt.Errorf("knx: invalid endpoint %q", endpoint))
	}
	return net.JoinHostPort(host, port), nil
}

func (h *knxHandler) connection(request wireRequest) (*knxConnection, error) {
	if request.Definition.KNX == nil {
		return nil, wireFailure(wireProtocolFailed, errors.New("knx: missing knx options"))
	}
	address, err := gatewayAddress(request.Definition.Endpoint)
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if existing := h.tunnels[request.SourceID]; existing != nil && existing.address == address {
		return existing, nil
	}
	if existing := h.tunnels[request.SourceID]; existing != nil {
		_ = existing.transport.Close()
	}
	tunnel, err := newGroupTunnelTransport(address)
	if err != nil {
		return nil, wireFailure(wireUnavailable, err)
	}
	connection := &knxConnection{address: address, transport: tunnel}
	h.tunnels[request.SourceID] = connection
	return connection, nil
}

// groupTunnelTransport keeps one tunnel open and routes responses to waiters.
// It is a thin shell over the self-contained knxnetip tunnelling client, which
// reconnects lazily after a gateway or heartbeat failure.
type groupTunnelTransport struct {
	client *knxTunnelClient
}

func newGroupTunnelTransport(address string) (*groupTunnelTransport, error) {
	return &groupTunnelTransport{client: newKNXTunnelClient(address)}, nil
}

func (t *groupTunnelTransport) Probe(ctx context.Context) error {
	return t.client.checkTunnel(ctx, true)
}

func (t *groupTunnelTransport) Read(ctx context.Context, group string, timeout time.Duration) ([]byte, error) {
	return t.client.ReadGroup(ctx, group, timeout)
}

func (t *groupTunnelTransport) Write(group string, data []byte) error {
	return t.client.WriteGroup(group, data)
}

func (t *groupTunnelTransport) Close() error {
	return t.client.Close()
}

func (h *knxHandler) Probe(ctx context.Context, request wireRequest) error {
	if len(request.Definition.Industrial) != 0 {
		return (industrialHandler{sourcestream.KNXnet}).Probe(ctx, request)
	}
	connection, err := h.connection(request)
	if err != nil {
		return err
	}
	// A lazy transport is not connected until the gateway accepts CONNECT.
	// Probe the tunnel itself without sending a telegram to the bus.
	if tunnel, ok := connection.transport.(interface{ Probe(context.Context) error }); ok {
		if err := tunnel.Probe(ctx); err != nil {
			return wireFailure(wireUnavailable, err)
		}
	}
	return nil
}

func (h *knxHandler) Discover(ctx context.Context, request wireRequest) ([]sourcestream.NativeResource, error) {
	if len(request.Definition.Industrial) != 0 {
		return (industrialHandler{sourcestream.KNXnet}).Discover(ctx, request)
	}
	options := request.Definition.KNX
	if options == nil {
		return nil, wireFailure(wireProtocolFailed, errors.New("knx: missing knx options"))
	}
	resources := make([]sourcestream.NativeResource, 0, len(options.Points))
	for _, point := range options.Points {
		resources = append(resources, knxNativeResource(point))
	}
	return resources, nil
}

func knxNativeResource(point sourcestream.KNXPoint) sourcestream.NativeResource {
	models := []sourcestream.AccessModel{sourcestream.Publish, sourcestream.RequestReply}
	if point.Writable {
		models = append(models, sourcestream.Subscribe)
	}
	metadata := map[string]any{
		"groupAddress": point.GroupAddress, "dpt": point.DPT, "writable": point.Writable,
	}
	if point.Unit != "" {
		metadata["unit"] = point.Unit
	}
	return sourcestream.NativeResource{ID: "knx:" + point.ID, Name: point.ID, Models: models, Metadata: metadata}
}

func knxPoint(definition sourcestream.RuntimeSource, reference string) (sourcestream.KNXPoint, error) {
	if !strings.HasPrefix(reference, "knx:") || definition.KNX == nil {
		return sourcestream.KNXPoint{}, wireFailure(wireProtocolFailed, fmt.Errorf("knx: invalid resource %q", reference))
	}
	id := strings.TrimPrefix(reference, "knx:")
	for _, point := range definition.KNX.Points {
		if point.ID == id {
			return point, nil
		}
	}
	return sourcestream.KNXPoint{}, wireFailure(wireProtocolFailed, fmt.Errorf("knx: undeclared resource %q", reference))
}

func (h *knxHandler) Invoke(ctx context.Context, request wireRequest, reference string, input any) (any, error) {
	if len(request.Definition.Industrial) != 0 {
		return (industrialHandler{sourcestream.KNXnet}).Invoke(ctx, request, reference, input)
	}
	point, err := knxPoint(request.Definition, reference)
	if err != nil {
		return nil, err
	}
	connection, err := h.connection(request)
	if err != nil {
		return nil, err
	}
	operation := "read"
	var value any
	if object, ok := input.(map[string]any); ok {
		if declared, ok := object["operation"].(string); ok && declared != "" {
			operation = declared
		}
		value = object["value"]
	}
	switch operation {
	case "read":
		connection.mu.Lock()
		defer connection.mu.Unlock()
		raw, err := connection.transport.Read(ctx, point.GroupAddress, request.Definition.FieldbusTimeout(5*time.Second))
		if err != nil {
			return nil, err
		}
		return decodeKNXValue(point.DPT, raw)
	case "write":
		if !point.Writable {
			return nil, wireFailure(wireProtocolFailed, fmt.Errorf("knx: point %q is not writable", point.ID))
		}
		raw, err := encodeKNXValue(point.DPT, value)
		if err != nil {
			return nil, err
		}
		if err := runUnlessDone(ctx, func() error {
			connection.mu.Lock()
			defer connection.mu.Unlock()
			// A point read can hold the connection past the write's deadline.
			if err := ctx.Err(); err != nil {
				return err
			}
			return connection.transport.Write(point.GroupAddress, raw)
		}); err != nil {
			return nil, err
		}
		return map[string]any{"receipt": "operation-accepted", "deviceExecuted": false, "value": value}, nil
	default:
		return nil, wireFailure(wireProtocolFailed, fmt.Errorf("knx: unsupported operation %q", operation))
	}
}

// knxPrimaryDPT returns the main type of a data point type string.
func knxPrimaryDPT(dpt string) (int, error) {
	main, _, _ := strings.Cut(dpt, ".")
	primary, err := strconv.Atoi(main)
	if err != nil || primary < 1 {
		return 0, wireFailure(wireProtocolFailed, fmt.Errorf("knx: invalid dpt %q", dpt))
	}
	return primary, nil
}

// encodeKNXValue encodes a value for the main type of a data point type.
// Only the widely deployed main types are supported; an undeclared type fails
// instead of guessing an encoding.
func encodeKNXValue(dpt string, value any) ([]byte, error) {
	primary, err := knxPrimaryDPT(dpt)
	if err != nil {
		return nil, err
	}
	switch primary {
	case 1:
		flag, ok := inputBoolean(value)
		if !ok {
			return nil, wireFailure(wireProtocolFailed, fmt.Errorf("knx: dpt %s expects a boolean", dpt))
		}
		if flag {
			return []byte{1}, nil
		}
		return []byte{0}, nil
	case 5:
		number, ok := inputNumber(value)
		if !ok || number < 0 || number > 255 {
			return nil, wireFailure(wireProtocolFailed, fmt.Errorf("knx: dpt %s expects 0..255", dpt))
		}
		return []byte{byte(number)}, nil
	case 9:
		number, ok := inputNumber(value)
		if !ok {
			return nil, wireFailure(wireProtocolFailed, fmt.Errorf("knx: dpt %s expects a number", dpt))
		}
		raw := encodeKNXFloat16(number)
		return []byte{raw[0], raw[1]}, nil
	case 12:
		number, ok := inputNumber(value)
		if !ok || number < 0 || number > 4294967295 {
			return nil, wireFailure(wireProtocolFailed, fmt.Errorf("knx: dpt %s expects 0..4294967295", dpt))
		}
		raw := make([]byte, 4)
		binary.BigEndian.PutUint32(raw, uint32(number))
		return raw, nil
	case 13:
		number, ok := inputNumber(value)
		if !ok || number < -2147483648 || number > 2147483647 {
			return nil, wireFailure(wireProtocolFailed, fmt.Errorf("knx: dpt %s expects a 32-bit integer", dpt))
		}
		raw := make([]byte, 4)
		binary.BigEndian.PutUint32(raw, uint32(int32(number)))
		return raw, nil
	case 14:
		number, ok := inputNumber(value)
		if !ok {
			return nil, wireFailure(wireProtocolFailed, fmt.Errorf("knx: dpt %s expects a number", dpt))
		}
		raw := make([]byte, 4)
		binary.BigEndian.PutUint32(raw, math.Float32bits(float32(number)))
		return raw, nil
	default:
		return nil, wireFailure(wireProtocolFailed, fmt.Errorf("knx: unsupported dpt main type %d", primary))
	}
}

// decodeKNXValue decodes a group value for the main type of a data point type.
func decodeKNXValue(dpt string, raw []byte) (any, error) {
	primary, err := knxPrimaryDPT(dpt)
	if err != nil {
		return nil, err
	}
	require := func(width int) error {
		if len(raw) < width {
			return wireFailure(wireProtocolFailed, fmt.Errorf("knx: dpt %s expects %d bytes, got %d", dpt, width, len(raw)))
		}
		return nil
	}
	switch primary {
	case 1:
		if err := require(1); err != nil {
			return nil, err
		}
		return raw[0]&0x01 == 1, nil
	case 5:
		if err := require(1); err != nil {
			return nil, err
		}
		return int64(raw[0]), nil
	case 9:
		if err := require(2); err != nil {
			return nil, err
		}
		return decodeKNXFloat16(raw[0], raw[1]), nil
	case 12:
		if err := require(4); err != nil {
			return nil, err
		}
		return int64(binary.BigEndian.Uint32(raw)), nil
	case 13:
		if err := require(4); err != nil {
			return nil, err
		}
		return int64(int32(binary.BigEndian.Uint32(raw))), nil
	case 14:
		if err := require(4); err != nil {
			return nil, err
		}
		return float64(math.Float32frombits(binary.BigEndian.Uint32(raw))), nil
	default:
		return nil, wireFailure(wireProtocolFailed, fmt.Errorf("knx: unsupported dpt main type %d", primary))
	}
}

// encodeKNXFloat16 encodes a KNX 2-octet float: a 4-bit exponent and an 11-bit
// mantissa in hundredths. A negative mantissa is carried as an offset by 2048
// with the sign bit set, which is how KNX transmitters represent it.
func encodeKNXFloat16(value float64) [2]byte {
	limited := value
	if limited > 670760.96 {
		limited = 670760.96
	} else if limited < -671088.64 {
		limited = -671088.64
	}
	mantissa := int(limited * 100)
	exponent := 0
	for mantissa > 2047 || mantissa < -2048 {
		mantissa /= 2
		exponent++
	}
	var high, low byte
	high = byte(exponent&15) << 3
	if mantissa < 0 {
		mantissa += 2048
		high |= 1 << 7
	}
	unsigned := uint(mantissa)
	high |= byte(unsigned>>8) & 7
	low = byte(unsigned)
	return [2]byte{high, low}
}

// decodeKNXFloat16 decodes a KNX 2-octet float.
func decodeKNXFloat16(high, low byte) float64 {
	mantissa := int(high&7)<<8 | int(low)
	if high&128 == 128 {
		mantissa -= 2048
	}
	exponent := (high >> 3) & 15
	return 0.01 * float64(mantissa) * float64(uint(1)<<exponent)
}
