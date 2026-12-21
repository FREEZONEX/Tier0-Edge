// Package instrument reads a line of instrument output or a single MT-SICS weight.
package instrument

import (
	"backend/internal/industrialread/wire"
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"
)

type options struct {
	wire.Options
	wire.SerialSettings
}
type driver struct{ scale bool }

func makeDriver(b json.RawMessage, scale bool) (wire.Driver, error) {
	var o options
	if e := wire.Decode(b, &o); e != nil {
		return nil, e
	}
	return driver{scale}, nil
}
func NewLine(b json.RawMessage) (wire.Driver, error)  { return makeDriver(b, false) }
func NewScale(b json.RawMessage) (wire.Driver, error) { return makeDriver(b, true) }
func (d driver) Validate(p wire.Point) error {
	expected := "line"
	if d.scale {
		expected = "weight"
	}
	if p.Count != 1 || (p.Address != expected && !(d.scale && p.Address == "tare")) {
		return errors.New("invalid instrument reading")
	}
	return nil
}
func (d driver) Read(ctx context.Context, address string, p wire.Point) (any, error) {
	c, close, e := wire.Open(ctx, "tcp", address)
	if e != nil {
		return nil, e
	}
	defer close()
	return d.ReadFrame(c, p)
}

var weight = regexp.MustCompile(`^[+-]?(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+)$`)

func (d driver) ReadFrame(c io.ReadWriter, p wire.Point) (any, error) {
	if e := d.Validate(p); e != nil {
		return nil, e
	}
	if d.scale {
		if p.Address == "tare" {
			return tareCommand(c, "TA")
		}
		if e := wire.Write(c, []byte("SI\r\n")); e != nil {
			return nil, e
		}
	}
	// Read through a bounded reader even if a device never sends its delimiter.
	line, e := bufio.NewReader(io.LimitReader(c, 4097)).ReadString('\n')
	if e != nil || len(line) > 4096 || !utf8.ValidString(line) {
		return nil, errors.New("invalid or incomplete instrument line")
	}
	line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
	if !d.scale {
		return map[string]string{"text": line}, nil
	}
	f := strings.Fields(line)
	if len(f) == 2 && f[0] == "S" {
		switch f[1] {
		case "+":
			return map[string]string{"quality": "overload", "raw": line}, nil
		case "-":
			return map[string]string{"quality": "underload", "raw": line}, nil
		case "I":
			return map[string]string{"quality": "unavailable", "raw": line}, nil
		}
	}
	if len(f) != 4 || f[0] != "S" || f[1] != "S" && f[1] != "D" || !weight.MatchString(f[2]) || len(f[3]) > 16 {
		return nil, errors.New("invalid MT-SICS weight response")
	}
	status := "stable"
	if f[1] == "D" {
		status = "dynamic"
	}
	return map[string]string{"quality": status, "value": f[2], "unit": f[3], "raw": line}, nil
}

func (d driver) ValidateWrite(p wire.Point) error {
	if p.Count != 1 || p.WriteType != "" || d.scale && p.Address != "tare" || !d.scale && p.Address != "line" {
		return errors.New("instrument point has no write operation")
	}
	return nil
}
func (d driver) Write(ctx context.Context, address string, p wire.Point, raw json.RawMessage) (any, error) {
	c, close, e := wire.Open(ctx, "tcp", address)
	if e != nil {
		return nil, e
	}
	defer close()
	return d.WriteFrame(c, p, raw)
}
func (d driver) WriteFrame(c io.ReadWriter, p wire.Point, raw json.RawMessage) (result any, err error) {
	attempt := &wire.WriteAttempt{ReadWriter: c}
	c = attempt
	defer func() { err = attempt.Outcome(err) }()
	if err := d.ValidateWrite(p); err != nil {
		return nil, err
	}
	if d.scale {
		var v struct {
			Value string `json:"value"`
			Unit  string `json:"unit"`
		}
		if wire.Decode(raw, &v) != nil || len(v.Value) > 32 || !weight.MatchString(v.Value) || !units.MatchString(v.Unit) {
			return nil, errors.New("invalid tare value or unit")
		}
		return tareCommand(c, "TA "+v.Value+" "+v.Unit)
	}
	var line string
	if json.Unmarshal(raw, &line) != nil || len(line) == 0 || len(line) > 4094 || strings.IndexFunc(line, func(r rune) bool { return r < 32 || r == 127 }) >= 0 {
		return nil, errors.New("expected one printable instrument line")
	}
	if err := wire.Write(c, []byte(line+"\r\n")); err != nil {
		return nil, err
	}
	return d.ReadFrame(c, p)
}

var units = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]{0,7}$`)

func tareCommand(c io.ReadWriter, command string) (any, error) {
	if err := wire.Write(c, []byte(command+"\r\n")); err != nil {
		return nil, err
	}
	line, err := bufio.NewReader(io.LimitReader(c, 257)).ReadString('\n')
	f := strings.Fields(line)
	if err != nil {
		return nil, err
	}
	if len(f) == 2 && f[0] == "TA" && (f[1] == "I" || f[1] == "+" || f[1] == "-") {
		return nil, wire.Rejectedf("tare command rejected (%s)", f[1])
	}
	if len(f) < 2 || f[0] != "TA" || f[1] != "A" {
		return nil, errors.New("invalid tare acknowledgement")
	}
	if len(f) == 2 && command != "TA" {
		return map[string]any{"accepted": true}, nil
	}
	if len(f) != 4 || !weight.MatchString(f[2]) || !units.MatchString(f[3]) {
		return nil, errors.New("invalid tare response")
	}
	return map[string]any{"value": f[2], "unit": f[3]}, nil
}
