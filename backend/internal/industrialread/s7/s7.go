package s7

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"backend/internal/industrialread/wire"
	"github.com/robinson/gos7"
)

type Options struct {
	wire.Options
	Rack int `json:"rack"`
	Slot int `json:"slot"`
}
type Driver struct{ options Options }

func New(raw json.RawMessage) (wire.Driver, error) {
	var o Options
	if err := wire.Decode(raw, &o); err != nil {
		return nil, err
	}
	if o.Rack < 0 || o.Rack > 7 || o.Slot < 0 || o.Slot > 31 {
		return nil, fmt.Errorf("invalid S7 rack/slot")
	}
	return Driver{o}, nil
}

// Read raw bytes at DB<number>:<byte offset>, M:<offset>, I:<offset>, Q:<offset>.
// Values are hex, avoiding implicit PLC byte order or guessed engineering units.
func parse(p wire.Point) (string, int, int, error) {
	fields := strings.Split(p.Address, ":")
	if len(fields) != 2 {
		return "", 0, 0, fmt.Errorf("S7 address must be DB<number>:offset, M:offset, I:offset or Q:offset")
	}
	area := fields[0]
	db := 0
	if strings.HasPrefix(area, "DB") {
		var err error
		db, err = strconv.Atoi(area[2:])
		if err != nil || db < 1 || db > 65535 {
			return "", 0, 0, fmt.Errorf("invalid S7 DB")
		}
		area = "DB"
	}
	offset, err := strconv.Atoi(fields[1])
	if err != nil || offset < 0 || offset > 65535 || p.Count < 1 || p.Count > 200 || offset+p.Count > 65536 || (area != "DB" && area != "M" && area != "I" && area != "Q") {
		return "", 0, 0, fmt.Errorf("invalid S7 byte range")
	}
	return area, db, offset, nil
}
func (Driver) Validate(p wire.Point) error { _, _, _, err := parse(p); return err }
func (d Driver) ValidateWrite(p wire.Point) error {
	if p.WriteType != "" {
		return fmt.Errorf("S7 uses the point byte count")
	}
	return d.Validate(p)
}
func (d Driver) Write(ctx context.Context, address string, p wire.Point, input json.RawMessage) (any, error) {
	var value string
	if err := json.Unmarshal(input, &value); err != nil || len(value) != 2*p.Count {
		return nil, fmt.Errorf("expected a hex string matching the configured S7 byte count")
	}
	data, err := hex.DecodeString(value)
	if err != nil {
		return nil, err
	}
	return d.exchange(ctx, address, p, data)
}
func (d Driver) Read(ctx context.Context, address string, p wire.Point) (any, error) {
	return d.exchange(ctx, address, p, nil)
}
func (d Driver) exchange(ctx context.Context, address string, p wire.Point, data []byte) (any, error) {
	area, db, offset, err := parse(p)
	if err != nil {
		return nil, err
	}
	timeout, err := wire.Timeout(ctx)
	if err != nil {
		return nil, err
	}
	h := gos7.NewTCPClientHandler(address, d.options.Rack, d.options.Slot)
	h.Timeout = max(1, timeout/3) // Dial, COTP and PDU negotiation share the call budget.
	h.IdleTimeout = 0
	defer h.Close()
	if err = h.ConnectContext(ctx); err != nil {
		return nil, err
	}
	timeout, err = wire.Timeout(ctx)
	if err != nil {
		return nil, err
	}
	h.Timeout = timeout
	overhead := 18
	if data != nil {
		overhead = 28
	}
	if h.PDULength < p.Count+overhead {
		return nil, fmt.Errorf("negotiated S7 PDU is too small for the configured S7 transfer")
	}
	c := gos7.NewClient(h)
	if data != nil {
		switch area {
		case "DB":
			err = c.AGWriteDB(db, offset, p.Count, data)
		case "M":
			err = c.AGWriteMB(offset, p.Count, data)
		case "I":
			err = c.AGWriteEB(offset, p.Count, data)
		case "Q":
			err = c.AGWriteAB(offset, p.Count, data)
		}
		if err != nil {
			var negative *gos7.S7Error
			if errors.As(err, &negative) {
				return nil, err
			}
			return nil, wire.Unconfirmed(err)
		}
		return map[string]any{"written": p.Count}, nil
	}
	buf := make([]byte, p.Count)
	switch area {
	case "DB":
		err = c.AGReadDB(db, offset, p.Count, buf)
	case "M":
		err = c.AGReadMB(offset, p.Count, buf)
	case "I":
		err = c.AGReadEB(offset, p.Count, buf)
	case "Q":
		err = c.AGReadAB(offset, p.Count, buf)
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{"hex": hex.EncodeToString(buf)}, nil
}
