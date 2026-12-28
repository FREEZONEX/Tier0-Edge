// Package ads supports ADS access by index group and offset, and configured symbol name.
package ads

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"

	"backend/internal/industrialread/wire"
)

type Options struct {
	WritePoints        []Point `json:"writePoints,omitempty"`
	OperationTimeoutMs int     `json:"operationTimeoutMs,omitempty"`
	TargetNetID        string  `json:"targetNetId"`
	SourceNetID        string  `json:"sourceNetId"`
	TargetPort         int     `json:"targetPort"`
	SourcePort         int     `json:"sourcePort"`
}
type Driver struct {
	options        Options
	target, source [6]byte
}

func netID(s string) ([]byte, error) {
	f := strings.Split(s, ".")
	if len(f) != 6 {
		return nil, fmt.Errorf("AMS Net ID requires six octets")
	}
	b := make([]byte, 6)
	for i, v := range f {
		n, e := strconv.ParseUint(v, 10, 8)
		if e != nil {
			return nil, fmt.Errorf("invalid AMS Net ID")
		}
		b[i] = byte(n)
	}
	return b, nil
}

func New(raw json.RawMessage) (*Driver, error) {
	var o Options
	if err := wire.Decode(raw, &o); err != nil {
		return nil, err
	}
	t, e := netID(o.TargetNetID)
	if e != nil {
		return nil, e
	}
	s, e := netID(o.SourceNetID)
	if e != nil {
		return nil, e
	}
	if o.TargetPort < 1 || o.TargetPort > 65535 || o.SourcePort < 1 || o.SourcePort > 65535 {
		return nil, fmt.Errorf("invalid AMS port")
	}
	if o.OperationTimeoutMs < 0 || o.OperationTimeoutMs > 10000 {
		return nil, fmt.Errorf("invalid operation timeout")
	}
	if err := validateWritePoints(o.WritePoints); err != nil {
		return nil, err
	}
	return &Driver{o, [6]byte(t), [6]byte(s)}, nil
}

func parse(p Point) (uint32, uint32, error) {
	f := strings.Split(p.Address, ":")
	if len(f) != 2 || !addressNumber.MatchString(f[0]) || !addressNumber.MatchString(f[1]) {
		return 0, 0, fmt.Errorf("ADS address must be indexGroup:indexOffset (decimal or 0x hex)")
	}
	g, e := strconv.ParseUint(f[0], 0, 32)
	a, e2 := strconv.ParseUint(f[1], 0, 32)
	if e != nil || e2 != nil || p.Count < 1 || p.Count > 1024 {
		return 0, 0, fmt.Errorf("invalid ADS byte range")
	}
	return uint32(g), uint32(a), nil
}

var addressNumber = regexp.MustCompile(`^(0|[1-9][0-9]*|0[xX][0-9a-fA-F]+)$`)
var symbolName = regexp.MustCompile(`^\.?[A-Za-z_][A-Za-z0-9_]*(\[-?[0-9]+(,-?[0-9]+)*\])*(\.[A-Za-z_][A-Za-z0-9_]*(\[-?[0-9]+(,-?[0-9]+)*\])*)*$`)

type Point = wire.ScalarPoint

func ValidatePoint(p Point) error {
	if !validType(p.DataType, p.Count) {
		return fmt.Errorf("invalid ADS type or width")
	}
	if name, ok := strings.CutPrefix(p.Address, "symbol:"); ok {
		if len(name) > 249 || !symbolName.MatchString(name) {
			return fmt.Errorf("invalid ADS symbol or size")
		}
		return nil
	}
	_, _, err := parse(p)
	return err
}

func words(values ...uint32) []byte {
	data := make([]byte, 4*len(values))
	for i, v := range values {
		binary.LittleEndian.PutUint32(data[i*4:], v)
	}
	return data
}

func (s *Session) request(command uint16, payload []byte, size int) ([]byte, error) {
	data, err := s.exchange(command, payload, size)
	if err == nil && len(data) != size {
		return nil, fmt.Errorf("invalid ADS read size")
	}
	return data, err
}

// Sum handle lookup may return fewer bytes if some names failed.
func (s *Session) exchange(command uint16, payload []byte, size int) (response []byte, err error) {
	le := binary.LittleEndian
	if err := s.conn.SetDeadline(s.requestDeadline()); err != nil {
		return nil, err
	}
	// A cancellation can race with resetting the socket deadline between batches.
	select {
	case <-s.done:
		return nil, context.Canceled
	default:
	}
	invoke := s.next()
	packet := make([]byte, 38+len(payload))
	le.PutUint32(packet[2:6], uint32(32+len(payload)))
	h := packet[6:38]
	copy(h, s.target[:])
	le.PutUint16(h[6:8], uint16(s.options.TargetPort))
	copy(h[8:14], s.source[:])
	le.PutUint16(h[14:16], uint16(s.options.SourcePort))
	le.PutUint16(h[16:18], command)
	le.PutUint16(h[18:20], 4)
	le.PutUint32(h[20:24], uint32(len(payload)))
	le.PutUint32(h[28:32], invoke)
	copy(packet[38:], payload)
	var writer io.Writer = s.conn
	if command == 3 {
		attempt := &wire.WriteAttempt{ReadWriter: s.conn}
		writer = attempt
		defer func() {
			switch err.(type) {
			case resultError, amsError:
			default:
				err = attempt.Outcome(err)
			}
		}()
	}
	if err := wire.Write(writer, packet); err != nil {
		return nil, err
	}
	var resp []byte
	for {
		var err error
		resp, err = s.frame(s.conn, size)
		if err != nil {
			return nil, err
		}
		if le.Uint16(resp[16:]) != 8 {
			break
		}
		if err = s.dispatch(resp[32:]); err != nil {
			return nil, err
		}
	}
	n := uint32(len(resp))
	if le.Uint16(resp[16:]) != command || le.Uint16(resp[18:]) != 5 || le.Uint32(resp[28:]) != invoke {
		return nil, fmt.Errorf("invalid ADS response identity")
	}
	if code := le.Uint32(resp[24:]); code != 0 {
		return nil, amsError(code)
	}
	if n < 36 {
		return nil, fmt.Errorf("truncated ADS result")
	}
	if code := le.Uint32(resp[32:]); code != 0 {
		return nil, resultError(code)
	}
	if command == 3 || command == 4 || command == 6 || command == 7 { // Fixed-size responses have no length field.
		if n != 36+uint32(size) {
			return nil, fmt.Errorf("invalid ADS fixed response size")
		}
		return resp[36:], nil
	}
	if n < 40 || le.Uint32(resp[36:]) != n-40 {
		return nil, fmt.Errorf("invalid ADS read size")
	}
	return resp[40:], nil
}

type amsError uint32

func (e amsError) Error() string { return fmt.Sprintf("AMS error 0x%x", uint32(e)) }

type resultError uint32

func (e resultError) Error() string { return fmt.Sprintf("ADS error 0x%x", uint32(e)) }

// Notifications may arrive between any request and its response.
func (s *Session) frame(r io.Reader, size int) ([]byte, error) {
	le := binary.LittleEndian
	var h [38]byte
	if _, err := io.ReadFull(r, h[:6]); err != nil {
		return nil, err
	}
	n := le.Uint32(h[2:])
	if le.Uint16(h[:]) != 0 || n < 32 || n > maxUpload+40 {
		return nil, fmt.Errorf("invalid AMS/TCP length")
	}
	if _, err := io.ReadFull(r, h[6:]); err != nil {
		return nil, err
	}
	if [6]byte(h[6:12]) != s.source || [6]byte(h[14:20]) != s.target || le.Uint16(h[12:]) != uint16(s.options.SourcePort) || le.Uint16(h[20:]) != uint16(s.options.TargetPort) || le.Uint32(h[26:]) != n-32 {
		return nil, fmt.Errorf("invalid ADS response identity")
	}
	if le.Uint16(h[22:]) == 8 {
		if le.Uint16(h[24:]) != 4 || le.Uint32(h[30:]) != 0 || n > 1<<20 {
			return nil, fmt.Errorf("invalid ADS notification header")
		}
	} else if n > uint32(40+size) {
		return nil, fmt.Errorf("invalid ADS response length")
	}
	data := make([]byte, n)
	copy(data, h[6:])
	_, err := io.ReadFull(r, data[32:])
	return data, err
}
