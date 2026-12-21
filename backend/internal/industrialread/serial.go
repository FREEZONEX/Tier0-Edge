package industrialread

import (
	"backend/internal/industrialread/wire"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"go.bug.st/serial"
)

type serialMode wire.SerialSettings

func (s serialMode) validate() error {
	switch s.BaudRate {
	case 0, 1200, 2400, 4800, 9600, 19200, 38400, 57600, 115200:
	default:
		return errors.New("invalid baud rate")
	}
	if s.DataBits != 0 && s.DataBits != 7 && s.DataBits != 8 || s.StopBits < 0 || s.StopBits > 2 || s.Parity != "" && s.Parity != "none" && s.Parity != "even" && s.Parity != "odd" {
		return errors.New("invalid serial framing")
	}
	return nil
}

var portID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)

// Only the operator can map a stable Source port ID to a host character device.
func serialDevice(u *url.URL) (string, error) {
	id := strings.TrimPrefix(u.Path, "/")
	if u.Scheme != "serial" || u.Host != "local" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawPath != "" || !portID.MatchString(id) {
		return "", errors.New("expected serial://local/<port-id>")
	}
	return id, nil
}

var ports sync.Map

func (s Source) WriteLocal(ctx context.Context, ref string, value json.RawMessage) (any, error) {
	if !s.CanWrite(ref) || len(value) == 0 || len(value) > 65536 {
		return nil, errors.New("point write unavailable")
	}
	return s.local(ctx, ref, value)
}
func (s Source) local(ctx context.Context, ref string, input json.RawMessage) (any, error) {
	u, e := url.Parse(s.endpoint)
	if e != nil {
		return nil, e
	}
	id, e := serialDevice(u)
	if e != nil {
		return nil, e
	}
	var point wire.Point
	for _, p := range s.points {
		if s.spec.Protocol+":"+p.ID == ref {
			point = p
			break
		}
	}
	if point.ID == "" {
		return nil, errors.New("undeclared serial point")
	}
	root := os.Getenv("TIER0_SOURCE_SERIAL_DIR")
	if root == "" {
		root = "/dev/tier0-serial"
	}
	if !filepath.IsAbs(root) {
		return nil, errors.New("serial device root must be absolute")
	}
	device, e := filepath.EvalSymlinks(filepath.Join(root, id))
	if e != nil {
		return nil, e
	}
	st, e := os.Stat(device)
	if e != nil || st.Mode()&os.ModeCharDevice == 0 {
		return nil, errors.New("serial source requires a character device")
	}
	// Physical devices are exclusive. Refuse a concurrent read before opening the port.
	if _, busy := ports.LoadOrStore(device, true); busy {
		return nil, errors.New("serial port is busy")
	}
	defer ports.Delete(device)
	d, ok := s.driver.(interface {
		ReadFrame(io.ReadWriter, wire.Point) (any, error)
	})
	if !ok {
		return nil, errors.New("unsupported local serial driver")
	}
	mode := serial.Mode{BaudRate: s.serial.BaudRate, DataBits: s.serial.DataBits}
	if mode.BaudRate == 0 {
		mode.BaudRate = 9600
	}
	if mode.DataBits == 0 {
		mode.DataBits = 8
	}
	if s.serial.StopBits == 2 {
		mode.StopBits = serial.TwoStopBits
	}
	switch s.serial.Parity {
	case "odd":
		mode.Parity = serial.OddParity
	case "even":
		mode.Parity = serial.EvenParity
	}
	if e = ctx.Err(); e != nil {
		return nil, e
	}
	port, e := serial.Open(device, &mode)
	if e != nil {
		return nil, fmt.Errorf("open serial port: %w", e)
	}
	var once sync.Once
	closePort := func() { once.Do(func() { port.Close() }) }
	defer closePort()
	bounded, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	onCancel := context.AfterFunc(bounded, closePort)
	defer onCancel()
	if input != nil {
		writer, ok := s.driver.(interface {
			WriteFrame(io.ReadWriter, wire.Point, json.RawMessage) (any, error)
		})
		if !ok || !point.Writable {
			return nil, errors.New("serial write unsupported")
		}
		return writer.WriteFrame(port, point, input)
	}
	value, e := d.ReadFrame(port, point)
	if err := bounded.Err(); err != nil {
		return nil, err
	}
	return value, e
}
