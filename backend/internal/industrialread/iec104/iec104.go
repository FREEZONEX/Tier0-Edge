// Package iec104 issues read commands only; it never synchronizes clocks or operates switches.
package iec104

import (
	"backend/internal/industrialread/wire"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/otfabric/go-iec104"
	"strconv"
	"strings"

	"github.com/otfabric/go-iec104/asdu"
	"github.com/otfabric/go-iec104/client"
)

type Options struct {
	wire.Options
	CommonAddress int `json:"commonAddress"`
}
type Driver struct{ options Options }

func New(raw json.RawMessage) (wire.Driver, error) {
	var o Options
	if e := wire.Decode(raw, &o); e != nil {
		return nil, e
	}
	if o.CommonAddress < 1 || o.CommonAddress > 65534 {
		return nil, fmt.Errorf("IEC 104 commonAddress must be 1..65534")
	}
	return Driver{o}, nil
}
func (Driver) Validate(p wire.Point) error {
	_, e := strconv.ParseUint(p.Address, 10, 24)
	if e != nil || p.Count != 1 {
		return fmt.Errorf("IEC 104 point address must be a 24-bit decimal IOA, count 1")
	}
	return nil
}
func (d Driver) Read(ctx context.Context, address string, p wire.Point) (any, error) {
	if e := d.Validate(p); e != nil {
		return nil, e
	}
	ioa, _ := strconv.ParseUint(p.Address, 10, 24)
	c, e := client.Dial(ctx, address, client.WithReconnect(client.Reconnect{}))
	if e != nil {
		return nil, e
	}
	defer c.Close()
	a, e := c.Read(ctx, asdu.CommonAddr(d.options.CommonAddress), asdu.IOA(ioa))
	if e != nil {
		return nil, e
	}
	return map[string]any{"type": a.Type.String(), "commonAddress": a.CommonAddr, "objects": a.Objects}, nil
}

func (d Driver) ValidateWrite(p wire.Point) error {
	typ := strings.TrimSuffix(p.WriteType, "-select")
	if typ != "single" && typ != "scaled" && typ != "float" {
		return fmt.Errorf("configure a single command or a setpoint type")
	}
	return d.Validate(p)
}
func (d Driver) Write(ctx context.Context, address string, p wire.Point, raw json.RawMessage) (any, error) {
	if e := d.ValidateWrite(p); e != nil {
		return nil, e
	}
	n, _ := strconv.ParseUint(p.Address, 10, 24)
	ioa := asdu.IOA(n)
	makeCommand := func(selectFirst bool) (asdu.InformationObject, error) {
		if string(raw) == "null" {
			return nil, fmt.Errorf("IEC command value required")
		}
		switch strings.TrimSuffix(p.WriteType, "-select") {
		case "single":
			var b bool
			e := json.Unmarshal(raw, &b)
			return asdu.SingleCommand{IOA: ioa, Value: b, Select: selectFirst}, e
		case "scaled":
			var v int16
			e := json.Unmarshal(raw, &v)
			return asdu.SetpointScaled{IOA: ioa, Value: v, Select: selectFirst}, e
		default:
			var v float32
			e := json.Unmarshal(raw, &v)
			return asdu.SetpointFloat{IOA: ioa, Value: v, Select: selectFirst}, e
		}
	}
	execute, e := makeCommand(false)
	if e != nil {
		return nil, e
	}
	c, e := client.Dial(ctx, address, client.WithReconnect(client.Reconnect{}))
	if e != nil {
		return nil, e
	}
	defer c.Close()
	ca := asdu.CommonAddr(d.options.CommonAddress)
	if strings.HasSuffix(p.WriteType, "-select") {
		selection, _ := makeCommand(true)
		if e = c.Command(ctx, ca, selection); e != nil {
			return nil, e
		}
	}
	if e = c.Command(ctx, ca, execute); e != nil {
		var negative *iec104.NegativeError
		if errors.As(e, &negative) {
			return nil, e
		}
		return nil, wire.Unconfirmed(e)
	}
	return map[string]any{"activationConfirmed": true}, nil
}
