// Package cip reads atomic Logix tags using EtherNet/IP unconnected explicit messages.
// PCCC devices and implicit I/O are intentionally not advertised.
package cip

import (
	"backend/internal/industrialread/wire"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"
)

type Options struct {
	wire.Options
	Slot int `json:"slot"`
}
type Driver struct{ options Options }

var tagPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,39}(\.[A-Za-z_][A-Za-z0-9_]{0,39})*$`)

func New(raw json.RawMessage) (wire.Driver, error) {
	var o Options
	if e := wire.Decode(raw, &o); e != nil {
		return nil, e
	}
	if o.Slot < 0 || o.Slot > 31 {
		return nil, fmt.Errorf("CIP slot must be 0..31")
	}
	return Driver{o}, nil
}
func (Driver) Validate(p wire.Point) error {
	if len(p.Address) > 240 || !tagPattern.MatchString(p.Address) || p.Count < 1 || p.Count > 64 {
		return fmt.Errorf("CIP requires a symbolic tag/member path and 1..64 elements")
	}
	return nil
}
func exchange(c io.ReadWriter, command uint16, session uint32, payload []byte) (uint32, []byte, error) {
	le := binary.LittleEndian
	req := make([]byte, 24+len(payload))
	le.PutUint16(req, command)
	le.PutUint16(req[2:], uint16(len(payload)))
	le.PutUint32(req[4:], session)
	req[12] = 1
	copy(req[24:], payload)
	if n, e := c.Write(req); e != nil {
		return 0, nil, e
	} else if n != len(req) {
		return 0, nil, io.ErrShortWrite
	}
	h := make([]byte, 24)
	if _, e := io.ReadFull(c, h); e != nil {
		return 0, nil, e
	}
	size := int(le.Uint16(h[2:]))
	got := le.Uint32(h[4:])
	if le.Uint16(h) != command || !bytes.Equal(h[12:20], req[12:20]) || le.Uint32(h[20:]) != 0 || size > 4096 || session != 0 && got != session {
		return 0, nil, fmt.Errorf("invalid EtherNet/IP encapsulation response")
	}
	if status := le.Uint32(h[8:]); status != 0 {
		return 0, nil, wire.Rejectedf("EtherNet/IP encapsulation status 0x%x", status)
	}
	data := make([]byte, size)
	_, e := io.ReadFull(c, data)
	return got, data, e
}

var atomicTypes = map[string]uint16{"BOOL": 0xc1, "SINT": 0xc2, "INT": 0xc3, "DINT": 0xc4, "LINT": 0xc5, "USINT": 0xc6, "UINT": 0xc7, "UDINT": 0xc8, "ULINT": 0xc9, "REAL": 0xca, "LREAL": 0xcb}
var atomicWidths = map[uint16]int{0xc1: 1, 0xc2: 1, 0xc3: 2, 0xc4: 4, 0xc5: 8, 0xc6: 1, 0xc7: 2, 0xc8: 4, 0xc9: 8, 0xca: 4, 0xcb: 8}

func (d Driver) ValidateWrite(p wire.Point) error {
	if atomicTypes[p.WriteType] == 0 {
		return fmt.Errorf("a configured atomic CIP write type is required")
	}
	return d.Validate(p)
}
func (d Driver) Write(ctx context.Context, address string, p wire.Point, raw json.RawMessage) (any, error) {
	typ := atomicTypes[p.WriteType]
	var text string
	if json.Unmarshal(raw, &text) != nil || typ == 0 || len(text) != 2*p.Count*atomicWidths[typ] {
		return nil, fmt.Errorf("invalid CIP typed hex payload")
	}
	v, e := hex.DecodeString(text)
	if e != nil {
		return nil, e
	}
	return d.transfer(ctx, address, p, v)
}
func (d Driver) Read(ctx context.Context, address string, p wire.Point) (any, error) {
	return d.transfer(ctx, address, p, nil)
}
func (d Driver) transfer(ctx context.Context, address string, p wire.Point, input []byte) (result any, err error) {
	if e := d.Validate(p); e != nil {
		return nil, e
	}
	c, close, e := wire.Open(ctx, "tcp", address)
	if e != nil {
		return nil, e
	}
	defer close()
	session, registered, e := exchange(c, 0x65, 0, []byte{1, 0, 0, 0})
	if e != nil {
		return nil, e
	}
	if session == 0 || !bytes.Equal(registered, []byte{1, 0, 0, 0}) {
		return nil, fmt.Errorf("invalid EtherNet/IP registration")
	}
	path := []byte{}
	for _, part := range strings.Split(p.Address, ".") {
		path = append(path, 0x91, byte(len(part)))
		path = append(path, part...)
		if len(part)%2 != 0 {
			path = append(path, 0)
		}
	}
	service := byte(0x4c)
	if input != nil {
		service = 0x4d
	}
	read := append([]byte{service, byte(len(path) / 2)}, path...)
	if input != nil {
		read = binary.LittleEndian.AppendUint16(read, atomicTypes[p.WriteType])
	}
	read = binary.LittleEndian.AppendUint16(read, uint16(p.Count))
	read = append(read, input...)
	// Connection Manager Unconnected Send, route: backplane (1), configured slot.
	message := []byte{0x52, 2, 0x20, 6, 0x24, 1, 0x0a, 0x0e, byte(len(read)), byte(len(read) >> 8)}
	message = append(message, read...)
	if len(read)%2 != 0 {
		message = append(message, 0)
	}
	message = append(message, 1, 0, 1, byte(d.options.Slot))
	payload := []byte{0, 0, 0, 0, 0, 0, 2, 0, 0, 0, 0, 0, 0xb2, 0, byte(len(message)), byte(len(message) >> 8)}
	payload = append(payload, message...)
	var transport io.ReadWriter = c
	if input != nil {
		attempt := &wire.WriteAttempt{ReadWriter: c}
		transport = attempt
		defer func() { err = attempt.Outcome(err) }()
	}
	_, data, e := exchange(transport, 0x6f, session, payload)
	if e != nil {
		return nil, e
	}
	// CPF must contain exactly a null address and one unconnected response item.
	if len(data) < 16 || binary.LittleEndian.Uint32(data) != 0 || binary.LittleEndian.Uint16(data[6:]) != 2 || !bytes.Equal(data[8:14], []byte{0, 0, 0, 0, 0xb2, 0}) || int(binary.LittleEndian.Uint16(data[14:])) != len(data)-16 {
		return nil, fmt.Errorf("invalid CIP CPF response")
	}
	reply := data[16:]
	if len(reply) < 4 {
		return nil, fmt.Errorf("truncated CIP response")
	}
	// Successful routed replies contain the embedded service's response directly.
	if reply[0] != service|0x80 || reply[1] != 0 || len(reply) < 4+2*int(reply[3]) {
		return nil, fmt.Errorf("invalid CIP response identity")
	}
	if reply[2] != 0 {
		return nil, wire.Rejectedf("CIP service 0x%x rejected with status 0x%x", service, reply[2])
	}
	if reply[3] != 0 {
		return nil, fmt.Errorf("unexpected CIP additional status")
	}
	if input != nil {
		if len(reply) != 4 {
			return nil, fmt.Errorf("invalid CIP write acknowledgement")
		}
		return map[string]any{"written": p.Count}, nil
	}
	if len(reply) < 6 {
		return nil, fmt.Errorf("truncated CIP type")
	}
	typ := binary.LittleEndian.Uint16(reply[4:6])
	width := atomicWidths[typ]
	if width == 0 || len(reply) != 6+p.Count*width {
		return nil, fmt.Errorf("unsupported CIP type or fragmented/incorrect read size")
	}
	return map[string]any{"cipType": typ, "hex": hex.EncodeToString(reply[6:]), "encoding": "little-endian"}, nil
}
