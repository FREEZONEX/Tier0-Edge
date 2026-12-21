// Package ethercat reads CoE objects through the local IgH EtherCAT master.
// SDO uploads do not configure the bus or change any slave's operational state.
package ethercat

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"backend/internal/industrialread/wire"
)

type driver struct{}

func New(raw json.RawMessage) (wire.Driver, error) {
	var opts struct {
		OperationTimeoutMs int `json:"operationTimeoutMs,omitempty"`
	}
	if err := wire.Decode(raw, &opts); err != nil {
		return nil, err
	}
	return driver{}, nil
}

func decimal(s string, max int) bool {
	n, err := strconv.Atoi(s)
	return err == nil && n >= 0 && n <= max && strconv.Itoa(n) == s
}

func Master(endpoint string) (string, error) {
	id, ok := strings.CutPrefix(endpoint, "ethercat://local/")
	if !ok || !decimal(id, 255) {
		return "", errors.New("expected ethercat://local/<master number>")
	}
	return id, nil
}

var widths = map[string]int{
	"bool": 1, "uint8": 1, "int8": 1, "uint16": 2, "int16": 2,
	"uint32": 4, "int32": 4, "float32": 4, "uint64": 8, "int64": 8, "float64": 8,
}

func (driver) Validate(p wire.Point) error { return ValidatePoint(p) }

func ValidatePoint(p wire.Point) error {
	a := strings.Split(p.Address, ":")
	if len(a) != 4 || !decimal(a[0], 65534) || len(a[1]) != 6 || !strings.HasPrefix(a[1], "0x") ||
		!decimal(a[2], 255) || widths[a[3]] == 0 || p.Count != 1 || p.Writable || p.WriteType != "" {
		return errors.New("expected one read-only position:0xindex:subindex:type object")
	}
	if index, err := strconv.ParseUint(a[1][2:], 16, 16); err != nil || index == 0 {
		return errors.New("invalid EtherCAT object index")
	}
	return nil
}

var ErrUnavailable = errors.New("local IgH EtherCAT tool unavailable")

// Probe checks the configured master without selecting a slave or reading an SDO.
func Probe(ctx context.Context, endpoint string) error {
	master, err := Master(endpoint)
	if err != nil {
		return err
	}
	if runtime.GOOS != "linux" {
		return ErrUnavailable
	}
	err = exec.CommandContext(ctx, "ethercat", "-m", master, "master").Run()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return ErrUnavailable
	}
	return nil
}

// Serialize mailbox requests per master across Stream reads. Only the 256 validated master numbers can enter this map.
var masters sync.Map

func (d driver) Read(ctx context.Context, endpoint string, p wire.Point) (any, error) {
	master, err := Master(endpoint)
	if err != nil {
		return nil, err
	}
	if err := d.Validate(p); err != nil {
		return nil, err
	}
	if runtime.GOOS != "linux" {
		return nil, ErrUnavailable
	}
	slot, _ := masters.LoadOrStore(master, make(chan struct{}, 1))
	lock := slot.(chan struct{})
	select {
	case lock <- struct{}{}:
		defer func() { <-lock }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	// octet_string preserves the exact bytes, including trailing whitespace.
	// Only fixed flags and canonical numbers reach the executable, never a shell.
	a := strings.Split(p.Address, ":")
	cmd := exec.CommandContext(ctx, "ethercat", "-m", master, "-p", a[0], "-t", "octet_string", "upload", a[1], a[2])
	data, err := cmd.Output()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			return nil, ErrUnavailable
		}
		return nil, errors.New("EtherCAT SDO upload failed")
	}
	return decode(a[3], data)
}

func decode(kind string, data []byte) (any, error) {
	if len(data) == 0 || len(data) != widths[kind] {
		return nil, errors.New("unexpected EtherCAT SDO length")
	}
	order := binary.LittleEndian
	var value float64
	switch kind {
	case "bool":
		if data[0] > 1 {
			return nil, errors.New("invalid EtherCAT boolean")
		}
		return data[0] == 1, nil
	case "uint8":
		return data[0], nil
	case "int8":
		return int8(data[0]), nil
	case "uint16":
		return order.Uint16(data), nil
	case "int16":
		return int16(order.Uint16(data)), nil
	case "uint32":
		return order.Uint32(data), nil
	case "int32":
		return int32(order.Uint32(data)), nil
	case "uint64":
		return strconv.FormatUint(order.Uint64(data), 10), nil
	case "int64":
		return strconv.FormatInt(int64(order.Uint64(data)), 10), nil
	case "float32":
		value = float64(math.Float32frombits(order.Uint32(data)))
	case "float64":
		value = math.Float64frombits(order.Uint64(data))
	}
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return nil, errors.New("non-finite EtherCAT value")
	}
	return value, nil
}
