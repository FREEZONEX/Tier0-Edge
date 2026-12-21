// Package dlt645 reads DL/T 645-2007 data through a transparent TCP serial gateway.
package dlt645

import (
	"backend/internal/industrialread/wire"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
)

type Options struct {
	wire.Options
	MeterAddress string `json:"meterAddress"`
}
type Driver struct{ meter []byte }

var meterPattern = regexp.MustCompile(`^[0-9]{12}$`)

func New(raw json.RawMessage) (wire.Driver, error) {
	var o Options
	if e := wire.Decode(raw, &o); e != nil {
		return nil, e
	}
	if !meterPattern.MatchString(o.MeterAddress) {
		return nil, fmt.Errorf("DL/T 645 meterAddress must be 12 decimal digits")
	}
	meter, _ := hex.DecodeString(o.MeterAddress)
	reverse(meter)
	return Driver{meter}, nil
}
func reverse(b []byte) {
	for i, j := 0, len(b)-1; i < j; i, j = i+1, j-1 {
		b[i], b[j] = b[j], b[i]
	}
}
func identifier(p wire.Point) ([]byte, error) {
	b, e := hex.DecodeString(p.Address)
	if e != nil || len(b) != 4 || p.Count != 1 {
		return nil, fmt.Errorf("DL/T 645 address must be an 8-digit hex data identifier, count 1")
	}
	reverse(b)
	return b, nil
}
func (Driver) Validate(p wire.Point) error { _, e := identifier(p); return e }
func checksum(b []byte) (sum byte) {
	for _, v := range b {
		sum += v
	}
	return
}
func (d Driver) Read(ctx context.Context, address string, p wire.Point) (any, error) {
	id, err := identifier(p)
	if err != nil {
		return nil, err
	}
	c, close, err := wire.Open(ctx, "tcp", address)
	if err != nil {
		return nil, err
	}
	defer close()
	req := []byte{0x68}
	req = append(req, d.meter...)
	req = append(req, 0x68, 0x11, 4)
	for _, b := range id {
		req = append(req, b+0x33)
	}
	req = append(req, checksum(req), 0x16)
	if err = wire.Write(c, append([]byte{0xfe, 0xfe, 0xfe, 0xfe}, req...)); err != nil {
		return nil, err
	}
	head := make([]byte, 10)
	found := false
	for i := 0; i < 16; i++ {
		if _, err = io.ReadFull(c, head[:1]); err != nil {
			return nil, err
		}
		if head[0] == 0x68 {
			found = true
			break
		}
		if head[0] != 0xfe {
			return nil, fmt.Errorf("invalid DL/T 645 prefix")
		}
	}
	if !found {
		return nil, fmt.Errorf("missing DL/T 645 start")
	}
	if _, err = io.ReadFull(c, head[1:]); err != nil {
		return nil, err
	}
	if head[7] != 0x68 || !bytes.Equal(head[1:7], d.meter) {
		return nil, fmt.Errorf("DL/T 645 response meter mismatch")
	}
	tail := make([]byte, int(head[9])+2)
	if _, err = io.ReadFull(c, tail); err != nil {
		return nil, err
	}
	frame := append(head, tail...)
	if tail[len(tail)-1] != 0x16 || checksum(frame[:len(frame)-2]) != tail[len(tail)-2] {
		return nil, fmt.Errorf("DL/T 645 checksum/terminator mismatch")
	}
	if head[8]&0x40 != 0 {
		return nil, fmt.Errorf("DL/T 645 meter rejected read")
	}
	if head[8] != 0x91 {
		return nil, fmt.Errorf("DL/T 645 response requires unsupported continuation or has wrong command")
	}
	data := tail[:len(tail)-2]
	for i := range data {
		data[i] -= 0x33
	}
	if len(data) < 5 || !bytes.Equal(data[:4], id) {
		return nil, fmt.Errorf("invalid DL/T 645 data identifier/length")
	}
	return map[string]any{"hex": hex.EncodeToString(data[4:]), "encoding": "dlt645-little-endian"}, nil
}
