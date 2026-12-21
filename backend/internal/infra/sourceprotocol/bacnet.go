package sourceprotocol

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/ulbios/bacnet"
	"github.com/ulbios/bacnet/services"

	"backend/internal/domain/sourcestream"
)

// bacnetHandler serves BACnet/IP controllers. The declared points address one
// object property each; present-value reads and writes use confirmed services
// over UDP. The transport is an interface so the handler is tested without a
// controller.
type bacnetHandler struct {
	mu    sync.Mutex
	conns map[int64]*bacnetConnection
}

type bacnetConnection struct {
	mu        sync.Mutex
	transport bacnetTransport
	address   string
	timeoutMs int
}

// bacnetTransport is the controller surface the handler uses.
type bacnetTransport interface {
	Read(objectType uint16, instance uint32, property uint8) (float64, error)
	Write(objectType uint16, instance uint32, property uint8, value float32) error
	Close() error
}

func NewBACnetHandler() FieldbusHandler {
	return &bacnetHandler{conns: make(map[int64]*bacnetConnection)}
}

func (h *bacnetHandler) Protocol() sourcestream.Protocol { return sourcestream.BACnet }

func (h *bacnetHandler) Close() {
	h.mu.Lock()
	connections := h.conns
	h.conns = make(map[int64]*bacnetConnection)
	h.mu.Unlock()
	for _, connection := range connections {
		_ = connection.transport.Close()
	}
}

func (h *bacnetHandler) Release(sourceID int64) {
	h.mu.Lock()
	connection := h.conns[sourceID]
	delete(h.conns, sourceID)
	h.mu.Unlock()
	if connection != nil {
		_ = connection.transport.Close()
	}
}

// bacnetAddress strips the scheme and applies the BACnet/IP default port.
func bacnetAddress(endpoint string) (string, error) {
	trimmed, native := strings.CutPrefix(endpoint, "bacnet-ip://")
	if !native {
		trimmed = strings.TrimPrefix(endpoint, "udp://")
	}
	host, port, err := net.SplitHostPort(trimmed)
	if err != nil {
		host, port = trimmed, "47808"
	}
	if host == "" || port == "" {
		return "", wireFailure(wireProtocolFailed, fmt.Errorf("bacnet: invalid endpoint %q", endpoint))
	}
	return net.JoinHostPort(host, port), nil
}

func (h *bacnetHandler) connection(request wireRequest) (*bacnetConnection, error) {
	if request.Definition.BACnet == nil {
		return nil, wireFailure(wireProtocolFailed, errors.New("bacnet: missing bacnet options"))
	}
	address, err := bacnetAddress(request.Definition.Endpoint)
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if existing := h.conns[request.SourceID]; existing != nil && existing.address == address && existing.timeoutMs == request.Definition.FieldbusTimeoutMs {
		return existing, nil
	}
	if existing := h.conns[request.SourceID]; existing != nil {
		_ = existing.transport.Close()
	}
	transport, err := newBACnetUDPTransport(address, request.Definition.FieldbusTimeout(5*time.Second))
	if err != nil {
		return nil, wireFailure(wireUnavailable, err)
	}
	connection := &bacnetConnection{address: address, timeoutMs: request.Definition.FieldbusTimeoutMs, transport: transport}
	h.conns[request.SourceID] = connection
	return connection, nil
}

// bacnetUDPTransport sends confirmed services over one UDP socket.
type bacnetUDPTransport struct {
	mu      sync.Mutex
	socket  net.PacketConn
	remote  *net.UDPAddr
	timeout time.Duration
}

func newBACnetUDPTransport(address string, timeout time.Duration) (*bacnetUDPTransport, error) {
	remote, err := net.ResolveUDPAddr("udp", address)
	if err != nil {
		return nil, err
	}
	// Port zero lets the OS pick the client port; a hardened deployment may
	// require binding to the site's BACnet port, so the endpoint keeps that
	// decision on the device side.
	socket, err := net.ListenPacket("udp", ":0")
	if err != nil {
		return nil, err
	}
	return &bacnetUDPTransport{socket: socket, remote: remote, timeout: timeout}, nil
}

func bacnetObjectTypeMatches(decoded, requested uint16) bool {
	if decoded == requested {
		return true
	}
	// github.com/ulbios/bacnet before the upstream bit-shift fix decodes
	// Analog Output and Analog Value object identifiers as 4 and 8.
	return requested == 1 && decoded == 4 || requested == 2 && decoded == 8
}

func (t *bacnetUDPTransport) Read(objectType uint16, instance uint32, property uint8) (float64, error) {
	request, err := bacnet.NewReadProperty(objectType, instance, property)
	if err != nil {
		return 0, wireFailure(wireProtocolFailed, err)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, err := t.socket.WriteTo(request, t.remote); err != nil {
		return 0, wireFailure(wireUnavailable, err)
	}
	deadline := time.Now().Add(t.timeout)
	_ = t.socket.SetReadDeadline(deadline)
	buffer := make([]byte, 1500)
	for {
		n, _, err := t.socket.ReadFrom(buffer)
		if err != nil {
			return 0, wireFailure(wireUnavailable, err)
		}
		message, err := bacnet.Parse(buffer[:n])
		if err != nil {
			continue
		}
		ack, ok := message.(*services.ComplexACK)
		if !ok {
			continue
		}
		decoded, err := ack.Decode()
		if err != nil {
			continue
		}
		// github.com/ulbios/bacnet before the upstream bit-shift fix decodes
		// Analog Output and Analog Value object identifiers as 4 and 8. Keep
		// the request identity as the authority, while retaining the normal
		// filter that rejects replies for another object/property.
		if !bacnetObjectTypeMatches(decoded.ObjectType, objectType) {
			continue
		}
		decoded.ObjectType = objectType
		// A stray reply from another device must not answer this read.
		if decoded.InstanceId != instance || decoded.PropertyId != property {
			continue
		}
		return float64(decoded.PresentValue), nil
	}
}

func (t *bacnetUDPTransport) Write(objectType uint16, instance uint32, property uint8, value float32) error {
	request, err := bacnet.NewWriteProperty(objectType, instance, property, value)
	if err != nil {
		return wireFailure(wireProtocolFailed, err)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, err := t.socket.WriteTo(request, t.remote); err != nil {
		return wireFailure(wireResultUnknown, err)
	}
	_ = t.socket.SetReadDeadline(time.Now().Add(t.timeout))
	buffer := make([]byte, 1500)
	for {
		n, _, err := t.socket.ReadFrom(buffer)
		if err != nil {
			return wireFailure(wireResultUnknown, err)
		}
		message, err := bacnet.Parse(buffer[:n])
		if err != nil {
			continue
		}
		if _, ok := message.(*services.SimpleACK); ok {
			return nil
		}
	}
}

func (t *bacnetUDPTransport) Close() error { return t.socket.Close() }

func (h *bacnetHandler) Probe(ctx context.Context, request wireRequest) error {
	options := request.Definition.BACnet
	if options == nil {
		return wireFailure(wireProtocolFailed, errors.New("bacnet: missing bacnet options"))
	}
	connection, err := h.connection(request)
	if err != nil {
		return err
	}
	if len(options.Points) == 0 {
		// Connection-only Sources verify endpoint and UDP transport without
		// pre-declaring points; Streams own the point table.
		return nil
	}
	point := options.Points[0]
	return runUnlessDone(ctx, func() error {
		connection.mu.Lock()
		defer connection.mu.Unlock()
		_, err := connection.transport.Read(point.ObjectType, point.Instance, point.Property)
		return err
	})
}

func (h *bacnetHandler) Discover(ctx context.Context, request wireRequest) ([]sourcestream.NativeResource, error) {
	options := request.Definition.BACnet
	if options == nil {
		return nil, wireFailure(wireProtocolFailed, errors.New("bacnet: missing bacnet options"))
	}
	resources := make([]sourcestream.NativeResource, 0, len(options.Points))
	for _, point := range options.Points {
		resources = append(resources, bacnetNativeResource(point))
	}
	return resources, nil
}

func bacnetNativeResource(point sourcestream.BACnetPoint) sourcestream.NativeResource {
	models := []sourcestream.AccessModel{sourcestream.Publish, sourcestream.RequestReply}
	if point.Writable {
		models = append(models, sourcestream.Subscribe)
	}
	metadata := map[string]any{
		"objectType": point.ObjectType, "instance": point.Instance,
		"property": point.Property, "writable": point.Writable,
	}
	if point.Unit != "" {
		metadata["unit"] = point.Unit
	}
	return sourcestream.NativeResource{ID: "bacnet:" + point.ID, Name: point.ID, Models: models, Metadata: metadata}
}

func bacnetPoint(definition sourcestream.RuntimeSource, reference string) (sourcestream.BACnetPoint, error) {
	if !strings.HasPrefix(reference, "bacnet:") || definition.BACnet == nil {
		return sourcestream.BACnetPoint{}, wireFailure(wireProtocolFailed, fmt.Errorf("bacnet: invalid resource %q", reference))
	}
	id := strings.TrimPrefix(reference, "bacnet:")
	for _, point := range definition.BACnet.Points {
		if point.ID == id {
			return point, nil
		}
	}
	return sourcestream.BACnetPoint{}, wireFailure(wireProtocolFailed, fmt.Errorf("bacnet: undeclared resource %q", reference))
}

func (h *bacnetHandler) Invoke(ctx context.Context, request wireRequest, reference string, input any) (any, error) {
	point, err := bacnetPoint(request.Definition, reference)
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
		var result float64
		err := runUnlessDone(ctx, func() error {
			connection.mu.Lock()
			defer connection.mu.Unlock()
			read, readErr := connection.transport.Read(point.ObjectType, point.Instance, point.Property)
			if readErr != nil {
				return readErr
			}
			result = read
			return nil
		})
		if err != nil {
			return nil, err
		}
		return result, nil
	case "write":
		if !point.Writable {
			return nil, wireFailure(wireProtocolFailed, fmt.Errorf("bacnet: point %q is not writable", point.ID))
		}
		number, ok := inputNumber(value)
		if !ok {
			return nil, wireFailure(wireProtocolFailed, fmt.Errorf("bacnet: point %q expects a number", point.ID))
		}
		err := runUnlessDone(ctx, func() error {
			connection.mu.Lock()
			defer connection.mu.Unlock()
			return connection.transport.Write(point.ObjectType, point.Instance, point.Property, float32(number))
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{"receipt": "operation-accepted", "deviceExecuted": false, "value": value}, nil
	default:
		return nil, wireFailure(wireProtocolFailed, fmt.Errorf("bacnet: unsupported operation %q", operation))
	}
}
