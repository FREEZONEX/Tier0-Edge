package ads

import (
	"context"
	"encoding/binary"
	"fmt"
	"strings"
	"unicode/utf8"
)

const (
	MaxPoints    = 512
	SymbolParent = "ads:symbols:"

	maxUpload = 16 << 20
)

type Symbol struct {
	Name, PLCType, DataType string
	Size                    int
}

func (s *Session) Symbols(ctx context.Context, query string, probe bool) (items []Symbol, err error) {
	if len(query) > 256 {
		return nil, fmt.Errorf("invalid ADS filter")
	}
	err = s.run(ctx, func() error {
		if probe {
			state, e := s.state()
			if e != nil {
				return e
			}
			if state != adsRun {
				return fmt.Errorf("ADS runtime not running (state %d)", state)
			}
		}
		var e error
		items, e = s.symbols(query, probe)
		return e
	})
	return
}

func (s *Session) symbols(query string, probe bool) ([]Symbol, error) {
	info, err := s.request(2, words(0xf00c, 0, 8), 8)
	if err != nil || probe {
		return nil, err
	}
	count, size := binary.LittleEndian.Uint32(info), binary.LittleEndian.Uint32(info[4:])
	if size > maxUpload || count > size/33 || (count == 0) != (size == 0) {
		return nil, fmt.Errorf("invalid or oversized ADS symbol table")
	}
	if count == 0 {
		return nil, nil
	}
	data, err := s.request(2, words(0xf00b, 0, size), int(size))
	if err != nil {
		return nil, err
	}
	b := browser{query: strings.ToLower(query), seen: map[string]bool{}}
	loaded := false
	scanErr := scanSymbols(data, count, func(p Symbol, safe bool) bool {
		if !safe || p.DataType != "" {
			return b.include(p)
		}
		if !loaded {
			loaded = true
			b.types, err = s.types()
			if err != nil {
				return false
			}
		}
		return b.expand(p, 0)
	})
	if err != nil {
		return nil, err
	}
	if b.scanned > 100000 {
		return nil, fmt.Errorf("ADS symbol expansion limit exceeded")
	}
	return b.items, scanErr
}

// AdsSymbolEntry includes three NUL-terminated fields and optional trailing attributes.
func parseSymbols(data []byte, count uint32, query string) ([]Symbol, error) {
	var result []Symbol
	err := scanSymbols(data, count, func(p Symbol, _ bool) bool {
		if strings.Contains(strings.ToLower(p.Name), query) {
			result = append(result, p)
		}
		return len(result) <= MaxPoints
	})
	return result, err
}
func scanSymbols(data []byte, count uint32, visit func(Symbol, bool) bool) error {
	le := binary.LittleEndian
	for ; count > 0; count-- {
		if len(data) < 30 {
			return fmt.Errorf("truncated ADS entry")
		}
		n := int(le.Uint32(data))
		a, b, c := int(le.Uint16(data[24:])), int(le.Uint16(data[26:])), int(le.Uint16(data[28:]))
		if n < 33+a+b+c || n > len(data) || data[30+a] != 0 || data[31+a+b] != 0 || data[32+a+b+c] != 0 {
			return fmt.Errorf("invalid ADS entry")
		}
		name, typ := string(data[30:30+a]), string(data[31+a:31+a+b])
		size, flags := int(le.Uint32(data[12:])), le.Uint32(data[20:])
		data = data[n:]
		if !utf8.ValidString(name) || !utf8.ValidString(typ) || a > 249 || b > 256 || !symbolName.MatchString(name) {
			continue
		}
		item := Symbol{Name: name, PLCType: typ, Size: size}
		if flags&(2|4|16) == 0 {
			item.DataType = scalarType(typ, size)
		}
		if !visit(item, flags&(2|4|16) == 0) {
			return nil
		}
	}
	if len(data) != 0 {
		return fmt.Errorf("ADS symbol count mismatch")
	}
	return nil
}
