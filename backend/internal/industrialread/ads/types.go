package ads

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"
)

var widths = map[string]int{
	"BOOL": 1, "SINT": 1, "BYTE": 1, "USINT": 1,
	"INT": 2, "WORD": 2, "UINT": 2,
	"DINT": 4, "DWORD": 4, "UDINT": 4, "REAL": 4,
	"LINT": 8, "LWORD": 8, "ULINT": 8, "LREAL": 8,
}

func validType(kind string, n int) bool {
	if n < 1 || n > 1024 {
		return false
	}
	switch kind {
	case "STRING", "STRING_LATIN1":
		return true
	case "WSTRING":
		return n%2 == 0
	}
	return widths[kind] == n
}

func scalarType(name string, n int) string {
	name = strings.ToUpper(strings.TrimSpace(name))
	if name == "STRING_LATIN1" {
		return ""
	}
	if typ, suffix, ok := strings.Cut(name, "("); ok && (typ == "STRING" || typ == "WSTRING") && strings.HasSuffix(suffix, ")") {
		size, e := strconv.Atoi(strings.TrimSuffix(suffix, ")"))
		units := n
		if typ == "WSTRING" {
			units = n / 2
		}
		if e != nil || size != units-1 {
			return ""
		}
		name = typ
	}
	if validType(name, n) {
		return name
	}
	return ""
}

func decode(p Point, b []byte) (any, error) {
	if len(b) != p.Count {
		return nil, fmt.Errorf("invalid ADS width")
	}

	if !validType(p.DataType, len(b)) {
		return nil, fmt.Errorf("invalid ADS type")
	}
	le := binary.LittleEndian
	var f float64
	switch p.DataType {
	case "BOOL":
		if b[0] > 1 {
			return nil, fmt.Errorf("invalid ADS boolean")
		}
		return b[0] != 0, nil
	case "SINT":
		return int8(b[0]), nil
	case "BYTE", "USINT":
		return b[0], nil
	case "INT":
		return int16(le.Uint16(b)), nil
	case "WORD", "UINT":
		return le.Uint16(b), nil
	case "DINT":
		return int32(le.Uint32(b)), nil
	case "DWORD", "UDINT":
		return le.Uint32(b), nil
	case "LINT":
		return strconv.FormatInt(int64(le.Uint64(b)), 10), nil
	case "LWORD", "ULINT":
		return strconv.FormatUint(le.Uint64(b), 10), nil
	case "WSTRING":
		var text strings.Builder
		for len(b) > 0 {
			u := le.Uint16(b)
			if u == 0 {
				break
			}
			if u >= 0xd800 && u <= 0xdfff {
				return nil, fmt.Errorf("invalid ADS UCS-2 string")
			}
			text.WriteRune(rune(u))
			b = b[2:]
		}
		return text.String(), nil
	case "STRING", "STRING_LATIN1":
		if i := bytes.IndexByte(b, 0); i >= 0 {
			b = b[:i]
		}
		if p.DataType == "STRING_LATIN1" {
			var text strings.Builder
			for _, v := range b {
				text.WriteRune(rune(v))
			}
			return text.String(), nil
		}
		if !utf8.Valid(b) {
			return nil, fmt.Errorf("invalid ADS UTF-8 string")
		}
		return string(b), nil
	case "REAL":
		f = float64(math.Float32frombits(le.Uint32(b)))
	case "LREAL":
		f = math.Float64frombits(le.Uint64(b))
	default:
		return nil, fmt.Errorf("unsupported ADS type")
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return nil, fmt.Errorf("non-finite ADS value")
	}
	return f, nil
}
