// Package rtu reads Modbus RTU frames through a transparent TCP serial gateway.
package rtu

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"

	"backend/internal/industrialread/wire"
)

type Options struct {
	wire.Options
	wire.SerialSettings
	Framing string `json:"framing,omitempty"`
	UnitID  int    `json:"unitId"`
}
type Driver struct{ options Options }

func New(raw json.RawMessage) (wire.Driver, error) {
	var o Options
	if err := wire.Decode(raw, &o); err != nil {
		return nil, err
	}
	if o.UnitID < 1 || o.UnitID > 247 {
		return nil, fmt.Errorf("RTU unitId must be 1..247")
	}
	if o.Framing != "" && o.Framing != "rtu" && o.Framing != "ascii" {
		return nil, fmt.Errorf("invalid Modbus serial framing")
	}
	return Driver{o}, nil
}
func parse(p wire.Point) (string, uint16, error) {
	f := strings.Split(p.Address, ":")
	if len(f) != 2 {
		return "", 0, fmt.Errorf("RTU address must be holding:offset, input:offset, coil:offset or discrete:offset")
	}
	a, e := strconv.Atoi(f[1])
	max := 125
	if f[0] == "coil" || f[0] == "discrete" {
		max = 2000
	}
	if e != nil || a < 0 || a > 65535 || p.Count < 1 || p.Count > max || a+p.Count > 65536 || (f[0] != "holding" && f[0] != "input" && f[0] != "coil" && f[0] != "discrete") {
		return "", 0, fmt.Errorf("invalid RTU range")
	}
	return f[0], uint16(a), nil
}
func (Driver) Validate(p wire.Point) error { _, _, e := parse(p); return e }
func (d Driver) Read(ctx context.Context, address string, p wire.Point) (any, error) {
	c, close, err := wire.Open(ctx, "tcp", address)
	if err != nil {
		return nil, err
	}
	defer close()
	return d.ReadFrame(c, p)
}

// ReadFrame is shared by transparent gateways and locally owned serial ports.
func (d Driver) ReadFrame(c io.ReadWriter, p wire.Point) (any, error) {
	table, offset, err := parse(p)
	if err != nil {
		return nil, err
	}
	function := map[string]byte{"coil": 1, "discrete": 2, "holding": 3, "input": 4}[table]
	request := []byte{byte(d.options.UnitID), function, byte(offset >> 8), byte(offset), byte(p.Count >> 8), byte(p.Count)}
	expected := p.Count * 2
	if function <= 2 {
		expected = (p.Count + 7) / 8
	}
	var response []byte
	if d.options.Framing == "ascii" {
		response, err = asciiExchange(c, request)
	} else {
		response, err = rtuExchange(c, request, expected)
	}
	if err != nil {
		return nil, err
	}
	if len(response) < 3 || response[0] != request[0] {
		return nil, fmt.Errorf("Modbus unit mismatch")
	}
	if response[1] == function|0x80 && len(response) == 3 {
		return nil, fmt.Errorf("Modbus exception 0x%02x", response[2])
	}
	if response[1] != function || int(response[2]) != expected || len(response) != 3+expected {
		return nil, fmt.Errorf("Modbus function or byte count mismatch")
	}
	tail := response[3:]
	if function <= 2 {
		values := make([]bool, p.Count)
		for i := range values {
			values[i] = tail[i/8]&(1<<uint(i%8)) != 0
		}
		return values, nil
	}
	values := make([]uint16, p.Count)
	for i := range values {
		values[i] = binary.BigEndian.Uint16(tail[2*i:])
	}
	return values, nil
}
func rtuExchange(c io.ReadWriter, request []byte, expected int) ([]byte, error) {
	crc := crc16(request)
	if err := wire.Write(c, append(request, byte(crc), byte(crc>>8))); err != nil {
		return nil, err
	}
	head := make([]byte, 3)
	if _, err := io.ReadFull(c, head); err != nil {
		return nil, err
	}
	size := int(head[2])
	if head[1]&0x80 != 0 {
		size = 0
	}
	if expected < 0 && head[1]&0x80 == 0 {
		size = 3
	} else if size != 0 && size != expected {
		return nil, fmt.Errorf("RTU byte count mismatch")
	}
	tail := make([]byte, size+2)
	if _, err := io.ReadFull(c, tail); err != nil {
		return nil, err
	}
	frame := append(head, tail...)
	data := frame[:len(frame)-2]
	if crc16(data) != binary.LittleEndian.Uint16(frame[len(data):]) {
		return nil, fmt.Errorf("RTU CRC mismatch")
	}
	return data, nil
}
func lrc(data []byte) byte {
	var total byte
	for _, v := range data {
		total += v
	}
	return -total
}
func asciiExchange(c io.ReadWriter, request []byte) ([]byte, error) {
	payload := append(request, lrc(request))
	frame := []byte(":" + strings.ToUpper(hex.EncodeToString(payload)) + "\r\n")
	if err := wire.Write(c, frame); err != nil {
		return nil, err
	}
	// An ASCII ADU contains at most 513 characters, including its delimiters.
	line, err := bufio.NewReaderSize(c, 514).ReadSlice('\n')
	if err != nil {
		return nil, err
	}
	if len(line) < 11 || len(line) > 513 || line[0] != ':' || !bytes.HasSuffix(line, []byte("\r\n")) {
		return nil, fmt.Errorf("invalid ASCII frame")
	}
	data, err := hex.DecodeString(string(line[1 : len(line)-2]))
	if err != nil || len(data) < 4 || lrc(data) != 0 {
		return nil, fmt.Errorf("invalid ASCII LRC")
	}
	return data[:len(data)-1], nil
}
func crc16(data []byte) uint16 {
	crc := uint16(0xffff)
	for _, v := range data {
		crc ^= uint16(v)
		for i := 0; i < 8; i++ {
			if crc&1 != 0 {
				crc = crc>>1 ^ 0xa001
			} else {
				crc >>= 1
			}
		}
	}
	return crc
}

func (d Driver) ValidateWrite(p wire.Point) error {
	table, _, e := parse(p)
	if e != nil || p.WriteType != "" || !(table == "holding" && p.Count <= 123 || table == "coil" && p.Count <= 1968) {
		return fmt.Errorf("invalid writable Modbus range")
	}
	return nil
}
func (d Driver) Write(ctx context.Context, address string, p wire.Point, raw json.RawMessage) (any, error) {
	c, close, e := wire.Open(ctx, "tcp", address)
	if e != nil {
		return nil, e
	}
	defer close()
	return d.WriteFrame(c, p, raw)
}
func (d Driver) WriteFrame(c io.ReadWriter, p wire.Point, raw json.RawMessage) (any, error) {
	if e := d.ValidateWrite(p); e != nil {
		return nil, e
	}
	table, offset, _ := parse(p)
	req := []byte{byte(d.options.UnitID), 16, byte(offset >> 8), byte(offset), byte(p.Count >> 8), byte(p.Count)}
	if table == "coil" {
		bits, e := wire.Values[bool](raw, p.Count)
		if e != nil {
			return nil, e
		}
		req[1] = 15
		packed := make([]byte, (len(bits)+7)/8)
		for i, b := range bits {
			if b {
				packed[i/8] |= 1 << uint(i%8)
			}
		}
		req = append(req, byte(len(packed)))
		req = append(req, packed...)
	} else {
		words, e := wire.Values[uint16](raw, p.Count)
		if e != nil {
			return nil, e
		}
		req = append(req, byte(len(words)*2))
		for _, v := range words {
			req = binary.BigEndian.AppendUint16(req, v)
		}
	}
	attempt := &wire.WriteAttempt{ReadWriter: c}
	var reply []byte
	var err error
	if d.options.Framing == "ascii" {
		reply, err = asciiExchange(attempt, req)
	} else {
		reply, err = rtuExchange(attempt, req, -1)
	}
	if err != nil {
		return nil, attempt.Outcome(err)
	}
	if len(reply) == 3 && reply[0] == req[0] && reply[1] == req[1]|0x80 {
		return nil, fmt.Errorf("Modbus exception 0x%02x", reply[2])
	}
	if !bytes.Equal(reply, req[:6]) {
		return nil, attempt.Outcome(fmt.Errorf("Modbus write acknowledgement mismatch"))
	}
	return map[string]any{"written": p.Count}, nil
}
