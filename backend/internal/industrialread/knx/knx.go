// Package knx exchanges configured group values over KNXnet/IP UDP tunnelling.
package knx

import (
	"backend/internal/industrialread/wire"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	lib "github.com/vapourismo/knx-go/knx"
	"github.com/vapourismo/knx-go/knx/cemi"
	"strconv"
	"strings"
)

type Options struct{ wire.Options }
type Driver struct{}

func New(raw json.RawMessage) (wire.Driver, error) {
	var o Options
	if e := wire.Decode(raw, &o); e != nil {
		return nil, e
	}
	return Driver{}, nil
}
func parse(p wire.Point) (cemi.GroupAddr, error) {
	f := strings.Split(p.Address, "/")
	if len(f) != 3 || p.Count != 1 {
		return 0, fmt.Errorf("KNX address must be main/middle/sub, count 1")
	}
	v := make([]int, 3)
	for i, s := range f {
		n, e := strconv.Atoi(s)
		if e != nil || n < 0 || n > []int{31, 7, 255}[i] {
			return 0, fmt.Errorf("invalid KNX group address")
		}
		v[i] = n
	}
	return cemi.GroupAddr(v[0]<<11 | v[1]<<8 | v[2]), nil
}
func (Driver) Validate(p wire.Point) error { _, e := parse(p); return e }
func (d Driver) ValidateWrite(p wire.Point) error {
	if p.WriteType != "dpt1" && p.WriteType != "dpt-hex" {
		return fmt.Errorf("choose dpt1 or dpt-hex for the KNX group")
	}
	return d.Validate(p)
}
func (d Driver) Write(ctx context.Context, address string, p wire.Point, input json.RawMessage) (any, error) {
	var data []byte
	switch p.WriteType {
	case "dpt1":
		var value *bool
		if err := json.Unmarshal(input, &value); err != nil || value == nil {
			return nil, fmt.Errorf("expected a KNX DPT1 boolean")
		}
		data = []byte{0}
		if *value {
			data[0] = 1
		}
	case "dpt-hex":
		var value string
		if err := json.Unmarshal(input, &value); err != nil || len(value) < 2 || len(value) > 30 {
			return nil, fmt.Errorf("expected 1 to 15 packed KNX datapoint bytes as hex")
		}
		decoded, err := hex.DecodeString(value)
		if err != nil || decoded[0] > 63 || (len(decoded) > 1 && decoded[0] != 0) {
			return nil, fmt.Errorf("invalid packed KNX datapoint value")
		}
		data = decoded
	default:
		return nil, fmt.Errorf("no KNX write type configured")
	}
	return d.exchange(ctx, address, p, data)
}
func (d Driver) Read(ctx context.Context, address string, p wire.Point) (any, error) {
	return d.exchange(ctx, address, p, nil)
}
func (Driver) exchange(ctx context.Context, address string, p wire.Point, data []byte) (any, error) {
	group, e := parse(p)
	if e != nil {
		return nil, e
	}
	timeout, e := wire.Timeout(ctx)
	if e != nil {
		return nil, e
	}
	cfg := lib.DefaultTunnelConfig
	cfg.ResponseTimeout = timeout
	tunnel, e := lib.NewGroupTunnel(address, cfg)
	if e != nil {
		return nil, e
	}
	// Keep consuming the library's unbuffered inbound channel during shutdown.
	events := make(chan lib.GroupEvent, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for event := range tunnel.Inbound() {
			if event.Command == lib.GroupResponse && event.Destination == group {
				select {
				case events <- event:
				default:
				}
			}
		}
	}()
	defer func() { tunnel.Close(); <-done }()
	command := lib.GroupRead
	if data != nil {
		command = lib.GroupWrite
	}
	if e = tunnel.Send(lib.GroupEvent{Command: command, Destination: group, Data: data}); e != nil {
		if data != nil {
			return nil, wire.Unconfirmed(e)
		}
		return nil, e
	}
	if data != nil {
		return map[string]any{"submitted": true}, nil
	}
	select {
	case event := <-events:
		return map[string]any{"hex": hex.EncodeToString(event.Data)}, nil
	case <-done:
		return nil, fmt.Errorf("KNX tunnel closed before group response")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
