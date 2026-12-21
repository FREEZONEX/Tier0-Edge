// Package cnc reads code-owned status selections using LSV2 or a licensed FOCAS SDK.
package cnc

import (
	"backend/internal/industrialread/wire"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"time"
)

type protocol uint8

const (
	heidenhain protocol = iota
	fanuc
)

func NewHeidenhain(raw json.RawMessage) (wire.Driver, error) {
	var o wire.Options
	return heidenhain, wire.Decode(raw, &o)
}
func NewFanuc(raw json.RawMessage) (wire.Driver, error) {
	var o wire.Options
	return fanuc, wire.Decode(raw, &o)
}
func (p protocol) Validate(point wire.Point) error {
	if point.Count == 1 {
		if p.filePoint(point.Address) || p.macroPoint(point.Address) {
			return nil
		}
		switch p {
		case heidenhain:
			switch point.Address {
			case "execution-state", "program-state", "program-stack":
				return nil
			}
		case fanuc:
			switch point.Address {
			case "status", "program":
				return nil
			}
		}
	}
	return errors.New("unknown CNC read point")
}
func (p protocol) Read(ctx context.Context, addr string, point wire.Point) (any, error) {
	if e := p.Validate(point); e != nil {
		return nil, e
	}
	if p.filePoint(point.Address) {
		return fileTransfer(ctx, addr, point.Address[len("file:"):], nil)
	}
	if p == fanuc {
		return focas(ctx, addr, point.Address)
	}
	conn, close, e := wire.Open(ctx, "tcp", addr)
	if e != nil {
		return nil, e
	}
	defer close()
	if _, e = telegram(conn, "A_LG", []byte("DNC\x00"), "T_OK"); e != nil {
		return nil, e
	}
	selectors := map[string]uint16{"execution-state": 23, "program-state": 26, "program-stack": 24}
	args := []byte{0, byte(selectors[point.Address])}
	body, e := telegram(conn, "R_RI", args, "S_RI")
	if e != nil {
		return nil, e
	}
	if point.Address != "program-stack" {
		if len(body) != 2 {
			return nil, errors.New("invalid LSV2 state")
		}
		return map[string]any{"code": binary.BigEndian.Uint16(body)}, nil
	}
	if len(body) < 6 {
		return nil, errors.New("invalid LSV2 program stack")
	}
	paths := bytes.Split(body[4:], []byte{0})
	if len(paths) < 2 {
		return nil, errors.New("invalid LSV2 program names")
	}
	// Native control text is Latin-1. Preserve the original code points and zeros.
	latin := func(b []byte) string {
		r := make([]rune, len(b))
		for i, v := range b {
			r[i] = rune(v)
		}
		return string(r)
	}
	return map[string]any{"line": binary.BigEndian.Uint32(body), "main": latin(paths[0]), "current": latin(paths[1])}, nil
}
func telegram(c io.ReadWriter, cmd string, payload []byte, expected string) ([]byte, error) {
	reply, data, err := exchange(c, cmd, payload)
	if err != nil {
		return nil, err
	}
	if reply == "T_ER" || reply == "T_BD" {
		return nil, wire.Rejectedf("LSV2 controller rejected %s (%s)", cmd, reply)
	}
	if reply != expected {
		return nil, fmt.Errorf("LSV2 controller declined %s (%q)", cmd, reply)
	}
	return data, nil
}
func exchange(c io.ReadWriter, cmd string, payload []byte) (string, []byte, error) {
	var header [8]byte
	binary.BigEndian.PutUint32(header[:4], uint32(len(payload)))
	copy(header[4:], cmd)
	if e := wire.Write(c, append(header[:], payload...)); e != nil {
		return "", nil, e
	}
	if _, e := io.ReadFull(c, header[:]); e != nil {
		return "", nil, e
	}
	size := binary.BigEndian.Uint32(header[:4])
	if size > 16384 {
		return "", nil, errors.New("LSV2 response too large")
	}
	out := make([]byte, size)
	if _, e := io.ReadFull(c, out); e != nil {
		return "", nil, e
	}
	return string(header[4:]), out, nil
}

// A process boundary contains proprietary DLL state and permits an absolute deadline.
func focas(ctx context.Context, addr, op string, value ...string) (result any, err error) {
	helper := os.Getenv("TIER0_FOCAS_READER")
	if !filepath.IsAbs(helper) {
		return nil, errors.New("licensed FOCAS helper is not installed")
	}
	host, port, e := net.SplitHostPort(addr)
	if e != nil || net.ParseIP(host) == nil {
		return nil, errors.New("FOCAS requires a pinned numerical address")
	}
	n, e := strconv.Atoi(port)
	if e != nil || n < 1 || n > 65535 {
		return nil, errors.New("invalid FOCAS port")
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	args := append([]string{host, port, op}, value...)
	cmd := exec.CommandContext(ctx, helper, args...)
	pipe, e := cmd.StdoutPipe()
	if e != nil {
		return nil, e
	}
	if e = cmd.Start(); e != nil {
		return nil, errors.New("FOCAS helper unavailable")
	}
	if len(value) != 0 {
		defer func() {
			var exited *exec.ExitError
			if errors.As(err, &exited) && (exited.ExitCode() == 2 || exited.ExitCode() == 3) {
				return
			}
			err = wire.Unconfirmed(err)
		}()
	}
	data, e := io.ReadAll(io.LimitReader(pipe, 4097))
	if e != nil || len(data) > 4096 {
		cancel()
		cmd.Wait()
		return nil, errors.New("invalid FOCAS response size")
	}
	if e = cmd.Wait(); e != nil {
		return nil, fmt.Errorf("FOCAS operation failed: %w", e)
	}
	var out map[string]int
	if e = json.Unmarshal(data, &out); e != nil {
		return nil, e
	}
	required := []string{"aut", "run", "motion", "emergency", "alarm"}
	if strings.HasPrefix(op, "macro:") {
		required = []string{"mantissa", "decimals"}
	}
	if op == "program" {
		required = []string{"current", "main"}
	}
	if len(out) != len(required) {
		return nil, errors.New("incomplete FOCAS data")
	}
	for _, k := range required {
		if _, ok := out[k]; !ok {
			return nil, errors.New("incomplete FOCAS data")
		}
	}
	return out, nil
}

var filePath = regexp.MustCompile(`(?i)^file:TNC:\\([A-Z0-9_-]+\\)*[A-Z0-9_-]+\.txt$`)
var macroAddress = regexp.MustCompile(`^macro:[5-9][0-9]{2}$`)

func (p protocol) filePoint(a string) bool {
	return p == heidenhain && len(a) <= 180 && filePath.MatchString(a)
}
func (p protocol) macroPoint(a string) bool { return p == fanuc && macroAddress.MatchString(a) }
func (p protocol) ValidateWrite(point wire.Point) error {
	if point.Count != 1 || point.WriteType != "" || !p.filePoint(point.Address) && !p.macroPoint(point.Address) {
		return errors.New("select a declared CNC exchange file or common macro")
	}
	return nil
}
func (p protocol) Write(ctx context.Context, addr string, point wire.Point, raw json.RawMessage) (any, error) {
	if err := p.ValidateWrite(point); err != nil {
		return nil, err
	}
	if p.filePoint(point.Address) {
		var text *string
		if json.Unmarshal(raw, &text) != nil || text == nil || len(*text) > 64<<10 || !utf8.ValidString(*text) {
			return nil, errors.New("exchange file requires bounded UTF-8 text")
		}
		return fileTransfer(ctx, addr, point.Address[len("file:"):], text)
	}
	var val struct {
		Mantissa *int32 `json:"mantissa"`
		Decimals *int16 `json:"decimals"`
	}
	if wire.Decode(raw, &val) != nil || val.Mantissa == nil || val.Decimals == nil || *val.Mantissa < -999999999 || *val.Mantissa > 999999999 || *val.Decimals < -128 || *val.Decimals > 127 {
		return nil, errors.New("invalid FOCAS decimal")
	}
	return focas(ctx, addr, point.Address, strconv.Itoa(int(*val.Mantissa)), strconv.Itoa(int(*val.Decimals)))
}
func fileTransfer(ctx context.Context, addr, path string, content *string) (result any, err error) {
	c, close, err := wire.Open(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	defer close()
	if _, err = telegram(c, "A_LG", []byte("FILETRANSFER\x00"), "T_OK"); err != nil {
		return nil, err
	}
	target := append([]byte(path), 0, 1) // NUL-terminated LSV2 path, binary transfer preserves UTF-8 and newlines.
	if content != nil {
		if _, err = telegram(c, "C_CC", []byte{0, 19}, "T_OK"); err != nil {
			return nil, err
		}
		attempt := &wire.WriteAttempt{ReadWriter: c}
		if _, err = telegram(attempt, "C_FL", target, "T_OK"); err != nil {
			return nil, attempt.Outcome(err)
		}
		defer func() {
			if err != nil {
				err = errors.Join(wire.ErrWriteUnconfirmed, err)
			}
		}()
		data := []byte(*content)
		for len(data) > 0 {
			n := min(len(data), 240)
			if _, err = telegram(c, "S_FL", data[:n], "T_OK"); err != nil {
				return nil, err
			}
			data = data[n:]
		}
		if _, err = telegram(c, "T_FD", nil, "T_OK"); err != nil {
			return nil, err
		}
		return map[string]any{"bytes": len(*content)}, nil
	}
	command, payload := "R_FL", target
	var out bytes.Buffer
	for {
		reply, data, err := exchange(c, command, payload)
		if err != nil {
			return nil, err
		}
		switch reply {
		case "T_FD":
			if !utf8.Valid(out.Bytes()) {
				return nil, errors.New("invalid UTF-8 exchange file")
			}
			return out.String(), nil
		case "S_FL":
			if len(data) == 0 || out.Len()+len(data) > 64<<10 {
				return nil, errors.New("invalid exchange file size")
			}
			out.Write(data)
		default:
			return nil, fmt.Errorf("LSV2 file read declined (%q)", reply)
		}
		command, payload = "T_OK", nil
	}
}
