package ads

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"backend/internal/industrialread/wire"
)

var PointID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)

func validateWritePoints(points []Point) error {
	if len(points) > MaxPoints {
		return fmt.Errorf("too many ADS write targets")
	}
	ids, addresses := map[string]bool{}, map[string]bool{}
	for _, p := range points {
		address := strings.ToLower(p.Address)
		if !PointID.MatchString(p.ID) || ids[p.ID] || ValidatePoint(p) != nil {
			return fmt.Errorf("invalid or duplicate ADS write target")
		}
		// 直接寻址仅允许 PLC 标志区，禁止把系统服务、句柄等作为普通变量写入。
		if !strings.HasPrefix(p.Address, "symbol:") {
			group, offset, _ := parse(p)
			if group != 0x4020 || uint64(offset)+uint64(p.Count) > 1<<32 {
				return fmt.Errorf("ADS write requires a symbol or PLC memory byte address")
			}
			address = fmt.Sprintf("%d:%d", group, offset)
		}
		if addresses[address] {
			return fmt.Errorf("duplicate ADS write address")
		}
		ids[p.ID], addresses[address] = true, true
	}
	return nil
}

// 保留独立前缀，采集点 ID 不允许包含冒号。
func (d *Driver) WriteResources() []wire.Point {
	out := make([]wire.Point, 0, len(d.options.WritePoints))
	for _, p := range d.options.WritePoints {
		out = append(out, wire.Point{ID: "write:" + p.ID, Address: p.Address, Count: p.Count, WriteType: p.DataType, Writable: true})
	}
	return out
}
func (d *Driver) WritePoint(ref string) (Point, bool) {
	for _, p := range d.options.WritePoints {
		if ref == "ads:write:"+p.ID {
			return p, true
		}
	}
	return Point{}, false
}

// 写入前按当前版本解析符号并复核类型。只发送一次写命令，禁止重试未确认的操作。
func (s *Session) Write(ctx context.Context, ref string, raw json.RawMessage) error {
	p, ok := s.WritePoint(ref)
	if !ok {
		return fmt.Errorf("undeclared ADS target")
	}
	data, err := encode(p, raw)
	if err != nil {
		return err
	}
	var rejected error
	err = s.run(ctx, func() error {
		state, err := s.state()
		if err != nil {
			return err
		}
		if state != adsRun {
			rejected = fmt.Errorf("ADS runtime not running (state %d)", state)
			return nil
		}
		if strings.HasPrefix(p.Address, "symbol:") {
			if s.version == "" {
				if err := s.initVersion(); err != nil {
					return err
				}
			}
			s.trimCache()
			if err := s.resolve([]Point{p}); err != nil {
				return err
			}
			headers, size := s.guards()
			status, version, err := s.read(headers, size)
			if err != nil {
				return err
			}
			if !allOK(status) || string(version) != s.version {
				return fmt.Errorf("ADS symbols changed before write")
			}
			if err := s.releaseRetired(); err != nil {
				return err
			}
		}
		group, offset, bad := s.location(p)
		if bad != "" {
			rejected = fmt.Errorf("ADS write target: %s", bad)
			return nil
		}
		_, err = s.request(3, append(words(group, offset, uint32(len(data))), data...), 0)
		if code, ok := err.(resultError); ok {
			if code == 0x710 || code == 0x711 {
				s.invalidate(p, offset)
			}
			rejected = err
			return nil
		}
		return err
	})
	if err != nil {
		return err
	}
	return rejected
}

// 与 decode 对称，64 位整数使用十进制字符串，避免 JavaScript 精度损失。
func encode(p Point, raw json.RawMessage) ([]byte, error) {
	invalid := fmt.Errorf("invalid ADS %s value or width", p.DataType)
	if !validType(p.DataType, p.Count) || len(raw) == 0 || len(raw) > 65536 || !json.Valid(raw) || !utf8.Valid(raw) {
		return nil, invalid
	}
	data := make([]byte, p.Count)
	text := strings.TrimSpace(string(raw))
	var bits uint64
	var err error
	switch p.DataType {
	case "BOOL":
		if text == "true" {
			data[0] = 1
		} else if text != "false" {
			return nil, invalid
		}
		return data, nil
	case "STRING", "STRING_LATIN1", "WSTRING":
		var v string
		if text == "null" || json.Unmarshal(raw, &v) != nil || strings.ContainsRune(v, 0) {
			return nil, invalid
		}
		if p.DataType == "STRING" {
			if len(v) >= len(data) {
				return nil, invalid
			}
			copy(data, v)
			return data, nil
		}
		i := 0
		for _, r := range v {
			if p.DataType == "WSTRING" {
				if r > 0xffff || i+2 >= len(data) {
					return nil, invalid
				}
				binary.LittleEndian.PutUint16(data[i:], uint16(r))
				i += 2
			} else {
				if r > 255 || i+1 >= len(data) {
					return nil, invalid
				}
				data[i] = byte(r)
				i++
			}
		}
		return data, nil
	case "REAL", "LREAL":
		v, e := strconv.ParseFloat(text, 8*p.Count)
		if e != nil || math.IsInf(v, 0) || math.IsNaN(v) {
			return nil, invalid
		}
		if p.Count == 4 {
			bits = uint64(math.Float32bits(float32(v)))
		} else {
			bits = math.Float64bits(v)
		}
	default:
		if p.Count == 8 {
			if json.Unmarshal(raw, &text) != nil {
				return nil, invalid
			}
		}
		switch p.DataType {
		case "SINT", "INT", "DINT", "LINT":
			var n int64
			n, err = strconv.ParseInt(text, 10, p.Count*8)
			bits = uint64(n)
		default:
			bits, err = strconv.ParseUint(text, 10, p.Count*8)
		}
		if err != nil {
			return nil, invalid
		}
	}
	for i := range data {
		data[i] = byte(bits >> (8 * i))
	}
	return data, nil
}
