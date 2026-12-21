// Package mc adapts gomcprotocol's binary 3E read operations.
package mc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"

	"backend/internal/industrialread/wire"

	"github.com/moge800/gomcprotocol"
)

type Options struct{ wire.Options }
type Driver struct{}

func New(raw json.RawMessage) (wire.Driver, error) {
	var o Options
	if err := wire.Decode(raw, &o); err != nil {
		return nil, err
	}
	return Driver{}, nil
}

// Addresses use device:offset:word|bit, with decimal offsets even for X/Y.
func parse(p wire.Point) (device string, offset int, bit bool, err error) {
	fields := strings.Split(p.Address, ":")
	if len(fields) != 3 {
		return "", 0, false, fmt.Errorf("MC address must be device:offset:word or device:offset:bit")
	}
	device = fields[0]
	if !strings.Contains("|D|W|R|ZR|M|X|Y|B|L|F|V|S|TS|TC|TN|CS|CC|CN|", "|"+device+"|") {
		return "", 0, false, fmt.Errorf("unsupported MC device")
	}
	offset, err = strconv.Atoi(fields[1])
	bit = fields[2] == "bit"
	if err != nil || offset < 0 || offset > 0xffffff || p.Count < 1 || p.Count > 256 || offset+p.Count > 0x1000000 || fields[2] != "word" && !bit {
		err = fmt.Errorf("invalid MC read range")
	}
	return
}
func (Driver) Validate(p wire.Point) error { _, _, _, err := parse(p); return err }
func (d Driver) ValidateWrite(p wire.Point) error {
	device, _, _, err := parse(p)
	if err != nil {
		return err
	}
	if p.WriteType != "" || device == "X" {
		return fmt.Errorf("invalid writable MC device")
	}
	return nil
}
func (d Driver) Write(ctx context.Context, address string, p wire.Point, raw json.RawMessage) (any, error) {
	return d.transfer(ctx, address, p, raw)
}
func (d Driver) Read(ctx context.Context, address string, p wire.Point) (any, error) {
	return d.transfer(ctx, address, p, nil)
}
func (Driver) transfer(ctx context.Context, address string, p wire.Point, raw json.RawMessage) (any, error) {
	device, offset, bit, err := parse(p)
	if err != nil {
		return nil, err
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	n, _ := strconv.Atoi(port)
	client, err := gomcprotocol.New3EClient(host, n, gomcprotocol.ModeBinary)
	if err != nil {
		return nil, err
	}
	timeout, err := wire.Timeout(ctx)
	if err != nil {
		return nil, err
	}
	client.SetTimeout(timeout)
	if err = client.Connect(); err != nil {
		return nil, err
	}
	defer client.Close()
	timeout, err = wire.Timeout(ctx)
	if err != nil {
		return nil, err
	}
	client.SetTimeout(timeout)
	if raw != nil {
		if bit {
			v, err := wire.Values[bool](raw, p.Count)
			if err != nil {
				return nil, err
			}
			err = client.WriteBits(device, offset, v)
			if err != nil {
				return nil, mcWriteError(err)
			}
		} else {
			v, err := wire.Values[uint16](raw, p.Count)
			if err != nil {
				return nil, err
			}
			err = client.WriteWords(device, offset, v)
			if err != nil {
				return nil, mcWriteError(err)
			}
		}
		return map[string]any{"written": p.Count}, nil
	}
	if bit {
		return client.ReadBits(device, offset, p.Count)
	}
	return client.ReadWords(device, offset, p.Count)
}

func mcWriteError(err error) error {
	var rejection *gomcprotocol.MCProtocolError
	if errors.As(err, &rejection) {
		return err
	}
	return wire.Unconfirmed(err)
}
