package sourceprotocol

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/robinson/gos7"

	"backend/internal/domain/sourcestream"
)

// s7Handler serves Siemens S7 controllers. One connection is kept per Source;
// the protocol facing part sits behind s7Transport so the point encoding and
// resource mapping are tested without a controller.
type s7Handler struct {
	mu    sync.Mutex
	conns map[int64]*s7Connection
}

type s7Connection struct {
	mu        sync.Mutex
	transport s7Transport
	address   string
	timeoutMs int
}

// s7Transport is the controller surface the handler uses.
type s7Transport interface {
	// Read reads one memory area slice.
	Read(area string, dbNumber, start, size int) ([]byte, error)
	// Write writes one memory area slice.
	Write(area string, dbNumber, start int, data []byte) error
	// Status checks the connection without touching a data block.
	Status() error
	Close() error
}

func NewS7Handler() FieldbusHandler {
	return &s7Handler{conns: make(map[int64]*s7Connection)}
}

func (h *s7Handler) Protocol() sourcestream.Protocol { return sourcestream.S7 }

func (h *s7Handler) Close() {
	h.mu.Lock()
	connections := h.conns
	h.conns = make(map[int64]*s7Connection)
	h.mu.Unlock()
	for _, connection := range connections {
		_ = connection.transport.Close()
	}
}

func (h *s7Handler) Release(sourceID int64) {
	h.mu.Lock()
	connection := h.conns[sourceID]
	delete(h.conns, sourceID)
	h.mu.Unlock()
	if connection != nil {
		_ = connection.transport.Close()
	}
}

// connection returns the Source's connection, opening it on first use.
func (h *s7Handler) connection(request wireRequest) (*s7Connection, error) {
	options := request.Definition.S7
	if options == nil {
		return nil, wireFailure(wireProtocolFailed, errors.New("s7: missing s7 options"))
	}
	address, err := s7Address(request.Definition.Endpoint)
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if connection := h.conns[request.SourceID]; connection != nil && connection.address == address && connection.timeoutMs == request.Definition.FieldbusTimeoutMs {
		return connection, nil
	}
	if existing := h.conns[request.SourceID]; existing != nil {
		_ = existing.transport.Close()
	}
	connection := &s7Connection{address: address, timeoutMs: request.Definition.FieldbusTimeoutMs, transport: newS7Transport(address, options.Rack, options.Slot, request.Definition.FieldbusTimeout(5*time.Second))}
	h.conns[request.SourceID] = connection
	return connection, nil
}

// s7Address strips the scheme and applies the protocol default port.
func s7Address(endpoint string) (string, error) {
	trimmed := strings.TrimPrefix(endpoint, "s7://")
	host, port, err := net.SplitHostPort(trimmed)
	if err != nil {
		// A missing port is the protocol default.
		host, port = trimmed, "102"
	}
	if host == "" || port == "" {
		return "", wireFailure(wireProtocolFailed, fmt.Errorf("s7: invalid endpoint %q", endpoint))
	}
	return net.JoinHostPort(host, port), nil
}

// s7ClientTransport drives one controller through gos7. The session handshake
// (COTP plus the S7 setup exchange) runs once per connection; repeating it on an
// established socket makes controllers drop the connection, so later operations
// reuse the session and only a detected loss triggers a fresh handshake.
type s7ClientTransport struct {
	mu        sync.Mutex
	client    gos7.Client
	handler   *gos7.TCPClientHandler
	connected bool
}

func newS7Transport(address string, rack, slot int, timeout time.Duration) *s7ClientTransport {
	handler := gos7.NewTCPClientHandler(address, rack, slot)
	handler.Timeout = timeout
	handler.IdleTimeout = 30 * time.Second
	return &s7ClientTransport{client: gos7.NewClient(handler), handler: handler}
}

// ensure connects once. A previous session that the controller closed (idle
// timeout, restart) is replaced by a new handshake.
func (t *s7ClientTransport) ensure() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.ensureLocked()
}

func (t *s7ClientTransport) ensureLocked() error {
	if t.connected {
		return nil
	}
	if err := t.handler.Connect(); err != nil {
		// A failed handshake can leave the underlying handler pointing at a
		// closed socket. Clear it so a later attempt performs a fresh dial.
		_ = t.handler.Close()
		return wireFailure(wireUnavailable, err)
	}
	t.connected = true
	return nil
}

// invalidate forgets the session so the next operation reconnects.
func (t *s7ClientTransport) invalidate() {
	t.mu.Lock()
	t.connected = false
	_ = t.handler.Close()
	t.mu.Unlock()
}

// Status checks the controller through the status service.
func (t *s7ClientTransport) Status() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.ensureLocked(); err != nil {
		return err
	}
	if _, err := t.client.PLCGetStatus(); err != nil {
		t.connected = false
		_ = t.handler.Close()
		return wireFailure(wireUnavailable, err)
	}
	return nil
}

// gos7 exposes PLC return codes only as ErrorText strings. Compare the
// library's exact messages for address, item and PDU limits. A transport
// failure must never fan out into a separate request per point.
func s7ReadRejected(err error) bool {
	switch err.Error() {
	case gos7.ErrorText(gos7.CPUError(0x05)), gos7.ErrorText(gos7.CPUError(0x0a)), gos7.ErrorText(gos7.CPUError(0x8500)):
		return true
	}
	return false
}

// read runs one idempotent read. A failure drops the session and the read is
// retried once on a fresh connection; a read has no device side effect.
func (t *s7ClientTransport) read(call func() error) error {
	for attempt := 0; attempt < 2; attempt++ {
		t.mu.Lock()
		if err := t.ensureLocked(); err != nil {
			t.mu.Unlock()
			return err
		}
		err := call()
		if err == nil {
			t.mu.Unlock()
			return nil
		}
		if s7ReadRejected(err) {
			t.mu.Unlock()
			return wireFailure(wirePointRejected, err)
		}
		t.connected = false
		_ = t.handler.Close()
		t.mu.Unlock()
		if attempt == 1 {
			return wireFailure(wireUnavailable, err)
		}
	}
	return wireFailure(wireUnavailable, errors.New("s7: read did not complete"))
}

func (t *s7ClientTransport) Read(area string, dbNumber, start, size int) ([]byte, error) {
	buffer := make([]byte, size)
	var readErr error
	err := t.read(func() error {
		switch area {
		case "db":
			readErr = t.client.AGReadDB(dbNumber, start, size, buffer)
		case "merker":
			readErr = t.client.AGReadMB(start, size, buffer)
		case "input":
			readErr = t.client.AGReadEB(start, size, buffer)
		case "output":
			readErr = t.client.AGReadAB(start, size, buffer)
		default:
			return wireFailure(wireProtocolFailed, fmt.Errorf("s7: unsupported area %q", area))
		}
		return readErr
	})
	if err != nil {
		return nil, err
	}
	return buffer, nil
}

func (t *s7ClientTransport) Write(area string, dbNumber, start int, data []byte) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.ensureLocked(); err != nil {
		return err
	}
	var err error
	size := len(data)
	switch area {
	case "db":
		err = t.client.AGWriteDB(dbNumber, start, size, data)
	case "merker":
		err = t.client.AGWriteMB(start, size, data)
	case "input":
		err = t.client.AGWriteEB(start, size, data)
	case "output":
		err = t.client.AGWriteAB(start, size, data)
	default:
		return wireFailure(wireProtocolFailed, fmt.Errorf("s7: unsupported area %q", area))
	}
	if err != nil {
		t.connected = false
		_ = t.handler.Close()
		// A write whose acknowledgement was lost may still have reached the
		// controller; the caller must verify the device instead of replaying.
		return wireFailure(wireResultUnknown, err)
	}
	return nil
}

func (t *s7ClientTransport) Close() error {
	t.mu.Lock()
	t.connected = false
	t.mu.Unlock()
	return t.handler.Close()
}

// Probe checks that the controller answers for this Source. A declared point is
// read first: it proves the COTP/S7comm exchange and the declared area exist,
// which the PLC status service does not (several controllers and simulators do
// not implement it). Without declared points, the status service is the only
// available check.
func (h *s7Handler) Probe(ctx context.Context, request wireRequest) error {
	if len(request.Definition.Industrial) != 0 {
		return (industrialHandler{sourcestream.S7}).Probe(ctx, request)
	}
	options := request.Definition.S7
	if options == nil {
		return wireFailure(wireProtocolFailed, errors.New("s7: missing s7 options"))
	}
	connection, err := h.connection(request)
	if err != nil {
		return err
	}
	return runUnlessDone(ctx, func() error {
		connection.mu.Lock()
		defer connection.mu.Unlock()
		if len(options.Points) == 0 {
			return connection.transport.Status()
		}
		point := options.Points[0]
		if _, err := connection.transport.Read(point.Area, point.DBNumber, point.Start, point.Size); err != nil {
			return err
		}
		return nil
	})
}

// Discover reports the declared points. The point set belongs to the Source
// configuration; discovery never invents controller addresses.
func (h *s7Handler) Discover(ctx context.Context, request wireRequest) ([]sourcestream.NativeResource, error) {
	if len(request.Definition.Industrial) != 0 {
		return (industrialHandler{sourcestream.S7}).Discover(ctx, request)
	}
	options := request.Definition.S7
	if options == nil {
		return nil, wireFailure(wireProtocolFailed, errors.New("s7: missing s7 options"))
	}
	resources := make([]sourcestream.NativeResource, 0, len(options.Points))
	for _, point := range options.Points {
		resources = append(resources, s7NativeResource(point))
	}
	return resources, nil
}

// s7NativeResource is one declared point as a native resource.
func s7NativeResource(point sourcestream.S7Point) sourcestream.NativeResource {
	models := []sourcestream.AccessModel{sourcestream.Publish, sourcestream.RequestReply}
	if point.Writable {
		models = append(models, sourcestream.Subscribe)
	}
	metadata := map[string]any{
		"area": point.Area, "start": point.Start, "size": point.Size,
		"dataType": point.DataType, "writable": point.Writable,
	}
	if point.Area == "db" {
		metadata["dbNumber"] = point.DBNumber
	}
	if point.Unit != "" {
		metadata["unit"] = point.Unit
	}
	return sourcestream.NativeResource{
		ID: "s7:" + point.ID, Name: point.ID, Models: models, Metadata: metadata,
	}
}

// s7Point finds a declared point by its resource reference.
func s7Point(definition sourcestream.RuntimeSource, reference string) (sourcestream.S7Point, error) {
	if !strings.HasPrefix(reference, "s7:") || definition.S7 == nil {
		return sourcestream.S7Point{}, wireFailure(wireProtocolFailed, fmt.Errorf("s7: invalid resource %q", reference))
	}
	id := strings.TrimPrefix(reference, "s7:")
	for _, point := range definition.S7.Points {
		if point.ID == id {
			return point, nil
		}
	}
	return sourcestream.S7Point{}, wireFailure(wireProtocolFailed, fmt.Errorf("s7: undeclared resource %q", reference))
}

// Invoke reads or writes one point.
func (h *s7Handler) Invoke(ctx context.Context, request wireRequest, reference string, input any) (any, error) {
	if len(request.Definition.Industrial) != 0 {
		return (industrialHandler{sourcestream.S7}).Invoke(ctx, request, reference, input)
	}
	point, err := s7Point(request.Definition, reference)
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
		var result any
		err := runUnlessDone(ctx, func() error {
			connection.mu.Lock()
			defer connection.mu.Unlock()
			raw, readErr := connection.transport.Read(point.Area, point.DBNumber, point.Start, point.Size)
			if readErr != nil {
				return readErr
			}
			decoded, decodeErr := decodeS7Point(point, raw)
			if decodeErr != nil {
				return decodeErr
			}
			result = decoded
			return nil
		})
		return result, err
	case "write":
		if !point.Writable {
			return nil, wireFailure(wireProtocolFailed, fmt.Errorf("s7: point %q is not writable", point.ID))
		}
		raw, err := encodeS7Point(point, value)
		if err != nil {
			return nil, err
		}
		err = runUnlessDone(ctx, func() error {
			connection.mu.Lock()
			defer connection.mu.Unlock()
			return connection.transport.Write(point.Area, point.DBNumber, point.Start, raw)
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{"receipt": "operation-accepted", "deviceExecuted": false, "value": value}, nil
	default:
		return nil, wireFailure(wireProtocolFailed, fmt.Errorf("s7: unsupported operation %q", operation))
	}
}

// runUnlessDone runs one bounded protocol call and reports cancellation rather
// than a device failure when the caller went away.
func runUnlessDone(ctx context.Context, call func() error) error {
	if err := ctx.Err(); err != nil {
		return wireFailure(wireUnavailable, err)
	}
	err := call()
	if err != nil && ctx.Err() != nil {
		return wireFailure(wireUnavailable, ctx.Err())
	}
	return err
}

// decodeS7Point decodes the raw controller bytes of one point.
func decodeS7Point(point sourcestream.S7Point, raw []byte) (any, error) {
	if len(raw) < point.Size {
		return nil, wireFailure(wireProtocolFailed, fmt.Errorf("s7: short read for %q", point.ID))
	}
	switch point.DataType {
	case "bool":
		return raw[0] != 0, nil
	case "byte":
		return int64(raw[0]), nil
	case "int16":
		return int64(int16(binary.BigEndian.Uint16(raw))), nil
	case "uint16":
		return int64(binary.BigEndian.Uint16(raw)), nil
	case "int32":
		return int64(int32(binary.BigEndian.Uint32(raw))), nil
	case "uint32":
		return int64(binary.BigEndian.Uint32(raw)), nil
	case "float32":
		return float64(math.Float32frombits(binary.BigEndian.Uint32(raw))), nil
	case "float64":
		return math.Float64frombits(binary.BigEndian.Uint64(raw)), nil
	case "string":
		text := strings.TrimRight(string(raw), "\x00")
		return text, nil
	default:
		return nil, wireFailure(wireProtocolFailed, fmt.Errorf("s7: unsupported data type %q", point.DataType))
	}
}

// inputNumber reads a JSON number out of an invoke value.
func inputBoolean(value any) (bool, bool) {
	flag, ok := value.(bool)
	return flag, ok
}

func inputNumber(value any) (float64, bool) {
	switch typed := value.(type) {
	case float64:
		return typed, true
	case float32:
		return float64(typed), true
	case int:
		return float64(typed), true
	case int64:
		return float64(typed), true
	case json.Number:
		parsed, err := typed.Float64()
		if err != nil {
			return 0, false
		}
		return parsed, true
	}
	return 0, false
}

// encodeS7Point encodes one value into the point's wire width. A type mismatch
// fails instead of being coerced silently, so a write never changes a value the
// caller did not mean.
func encodeS7Point(point sourcestream.S7Point, value any) ([]byte, error) {
	raw := make([]byte, point.Size)
	switch point.DataType {
	case "bool":
		flag, ok := inputBoolean(value)
		if !ok {
			return nil, wireFailure(wireProtocolFailed, fmt.Errorf("s7: point %q expects a boolean", point.ID))
		}
		if flag {
			raw[0] = 1
		}
	case "byte":
		number, ok := inputNumber(value)
		if !ok || number < 0 || number > 255 {
			return nil, wireFailure(wireProtocolFailed, fmt.Errorf("s7: point %q expects 0..255", point.ID))
		}
		raw[0] = byte(number)
	case "int16", "uint16":
		number, ok := inputNumber(value)
		if !ok {
			return nil, wireFailure(wireProtocolFailed, fmt.Errorf("s7: point %q expects a number", point.ID))
		}
		var encoded uint16
		if point.DataType == "int16" {
			if number < -32768 || number > 32767 {
				return nil, wireFailure(wireProtocolFailed, fmt.Errorf("s7: point %q out of range", point.ID))
			}
			encoded = uint16(int16(number))
		} else {
			if number < 0 || number > 65535 {
				return nil, wireFailure(wireProtocolFailed, fmt.Errorf("s7: point %q out of range", point.ID))
			}
			encoded = uint16(number)
		}
		binary.BigEndian.PutUint16(raw, encoded)
	case "int32", "uint32":
		number, ok := inputNumber(value)
		if !ok {
			return nil, wireFailure(wireProtocolFailed, fmt.Errorf("s7: point %q expects a number", point.ID))
		}
		var encoded uint32
		if point.DataType == "int32" {
			if number < -2147483648 || number > 2147483647 {
				return nil, wireFailure(wireProtocolFailed, fmt.Errorf("s7: point %q out of range", point.ID))
			}
			encoded = uint32(int32(number))
		} else {
			if number < 0 || number > 4294967295 {
				return nil, wireFailure(wireProtocolFailed, fmt.Errorf("s7: point %q out of range", point.ID))
			}
			encoded = uint32(number)
		}
		binary.BigEndian.PutUint32(raw, encoded)
	case "float32":
		number, ok := inputNumber(value)
		if !ok {
			return nil, wireFailure(wireProtocolFailed, fmt.Errorf("s7: point %q expects a number", point.ID))
		}
		binary.BigEndian.PutUint32(raw, math.Float32bits(float32(number)))
	case "float64":
		number, ok := inputNumber(value)
		if !ok {
			return nil, wireFailure(wireProtocolFailed, fmt.Errorf("s7: point %q expects a number", point.ID))
		}
		binary.BigEndian.PutUint64(raw, math.Float64bits(number))
	case "string":
		text, ok := value.(string)
		if !ok {
			return nil, wireFailure(wireProtocolFailed, fmt.Errorf("s7: point %q expects a string", point.ID))
		}
		if len(text) > point.Size {
			return nil, wireFailure(wireProtocolFailed, fmt.Errorf("s7: point %q string too long", point.ID))
		}
		copy(raw, text)
	default:
		return nil, wireFailure(wireProtocolFailed, fmt.Errorf("s7: unsupported data type %q", point.DataType))
	}
	return raw, nil
}

// watchPoll reads contiguous fields in the same area and DB together. Keep
// the original point order and decode with the same rules as direct reads.
// The watch owns its plan so a rejected block can be split on future rounds.
func (h *s7Handler) watchPoll(ctx context.Context, request wireRequest) func() (map[string]any, error) {
	points := request.Definition.S7.Points
	lengths := make([]int, len(points))
	for i := 0; i < len(points); {
		p := points[i]
		size := p.Size
		n := 1
		for ; i+n < len(points); n++ {
			next := points[i+n]
			if next.Area != p.Area || next.DBNumber != p.DBNumber || next.Start != p.Start+size || size+next.Size > 2048 {
				break
			}
			size += next.Size
		}
		lengths[i] = n
		i += n
	}
	return func() (map[string]any, error) {
		conn, err := h.connection(request)
		if err != nil {
			return nil, err
		}
		out := make(map[string]any, len(points))
		for i := 0; i < len(points); {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			n := lengths[i]
			group := points[i : i+n]
			p, last := group[0], group[n-1]
			size := last.Start + last.Size - p.Start
			conn.mu.Lock()
			raw, err := conn.transport.Read(p.Area, p.DBNumber, p.Start, size)
			conn.mu.Unlock()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if err != nil || len(raw) != size {
				if n > 1 && wireCodeOf(err) == wirePointRejected {
					for j := range group {
						lengths[i+j] = 1
					}
					continue
				}
				if err != nil {
					return nil, err
				}
				return nil, ErrProtocol
			}
			for _, point := range group {
				offset := point.Start - p.Start
				v, err := decodeS7Point(point, raw[offset:offset+point.Size])
				if err != nil {
					return nil, err
				}
				out["s7:"+point.ID] = v
			}
			i += n
		}
		return out, nil
	}
}
