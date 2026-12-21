// Package fins implements the FINS/UDP memory area read command (0101).
package fins

import (
	"backend/internal/industrialread/wire"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
)

type Options struct {
	wire.Options
	SourceNode      int `json:"sourceNode"`
	DestinationNode int `json:"destinationNode"`
	DestinationUnit int `json:"destinationUnit,omitempty"`
}
type Driver struct{ options Options }

func New(raw json.RawMessage) (wire.Driver, error) {
	var o Options
	if err := wire.Decode(raw, &o); err != nil {
		return nil, err
	}
	if o.SourceNode < 1 || o.SourceNode > 254 || o.DestinationNode < 1 || o.DestinationNode > 254 || o.DestinationUnit < 0 || o.DestinationUnit > 255 {
		return nil, fmt.Errorf("invalid FINS node/unit")
	}
	return Driver{o}, nil
}
func parse(p wire.Point) (byte, uint16, error) {
	f := strings.Split(p.Address, ":")
	if len(f) != 2 {
		return 0, 0, fmt.Errorf("FINS address must be DM:offset, CIO:offset, W:offset or H:offset (words)")
	}
	area, ok := map[string]byte{"DM": 0x82, "CIO": 0xb0, "W": 0xb1, "H": 0xb2}[f[0]]
	n, e := strconv.Atoi(f[1])
	if !ok || e != nil || n < 0 || n > 65535 || p.Count < 1 || p.Count > 256 || n+p.Count > 65536 {
		return 0, 0, fmt.Errorf("invalid FINS word range")
	}
	return area, uint16(n), nil
}
func (Driver) Validate(p wire.Point) error { _, _, e := parse(p); return e }
func (d Driver) ValidateWrite(p wire.Point) error {
	if p.WriteType != "" {
		return fmt.Errorf("FINS uses configured words")
	}
	return d.Validate(p)
}
func (d Driver) Write(ctx context.Context, address string, p wire.Point, raw json.RawMessage) (any, error) {
	v, err := wire.Values[uint16](raw, p.Count)
	if err != nil {
		return nil, err
	}
	return d.transfer(ctx, address, p, v)
}
func (d Driver) Read(ctx context.Context, address string, p wire.Point) (any, error) {
	return d.transfer(ctx, address, p, nil)
}
func (d Driver) transfer(ctx context.Context, address string, p wire.Point, v []uint16) (result any, err error) {
	area, offset, err := parse(p)
	if err != nil {
		return nil, err
	}
	c, close, err := wire.Open(ctx, "udp", address)
	if err != nil {
		return nil, err
	}
	defer close()
	o := d.options
	req := []byte{0x80, 0, 2, 0, byte(o.DestinationNode), byte(o.DestinationUnit), 0, byte(o.SourceNode), 0, 1, 1, 1, area, 0, 0, 0, 0, 0}
	binary.BigEndian.PutUint16(req[13:15], offset)
	binary.BigEndian.PutUint16(req[16:], uint16(p.Count))
	if v != nil {
		req[11] = 2
		for _, word := range v {
			req = binary.BigEndian.AppendUint16(req, word)
		}
	}
	var transport io.ReadWriter = c
	if v != nil {
		attempt := &wire.WriteAttempt{ReadWriter: c}
		transport = attempt
		defer func() { err = attempt.Outcome(err) }()
	}
	if err = wire.Write(transport, req); err != nil {
		return nil, err
	}
	buf := make([]byte, 2048)
	n, err := transport.Read(buf)
	if err != nil {
		return nil, err
	}
	buf = buf[:n]
	if n < 14 || buf[0]&0x40 == 0 || buf[9] != req[9] || buf[10] != 1 || buf[11] != req[11] || buf[4] != req[7] || buf[7] != req[4] || buf[5] != 0 || buf[8] != req[5] {
		return nil, fmt.Errorf("invalid FINS response identity")
	}
	if code := binary.BigEndian.Uint16(buf[12:14]); code != 0 {
		return nil, wire.Rejectedf("FINS end code 0x%04x", code)
	}
	if v != nil {
		if n != 14 {
			return nil, fmt.Errorf("invalid FINS write acknowledgement")
		}
		return map[string]any{"written": len(v)}, nil
	}
	if n != 14+2*p.Count {
		return nil, fmt.Errorf("invalid FINS response length")
	}
	values := make([]uint16, p.Count)
	for i := range values {
		values[i] = binary.BigEndian.Uint16(buf[14+2*i:])
	}
	return values, nil
}
