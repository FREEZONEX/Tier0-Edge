package ads

import (
	"encoding/binary"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Browse exposes scalar leaf names. Reads always ask the PLC to resolve the
// exact leaf, so neither padding nor a guessed offset can change a value.
type plcType struct {
	name, kind string
	size       int
	fields     []plcType
}

func (s *Session) types() (map[string]plcType, error) {
	info, err := s.request(2, words(0xf00f, 0, 24), 24)
	if _, unsupported := err.(resultError); unsupported {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	le := binary.LittleEndian
	count, size := le.Uint32(info[8:]), le.Uint32(info[12:])
	if size > maxUpload || count > size/45 || (count == 0) != (size == 0) {
		return nil, fmt.Errorf("invalid ADS type table")
	}
	if count == 0 {
		return nil, nil
	}
	data, err := s.request(2, words(0xf00e, 0, size), int(size))
	if err != nil {
		return nil, err
	}
	types := map[string]plcType{}
	for ; count > 0; count-- {
		t, rest, err := parseType(data, 0)
		if err != nil {
			return nil, err
		}
		data = rest
		if len(t.fields) > 0 {
			types[strings.ToUpper(t.name)] = t
		}
	}
	if len(data) != 0 {
		return nil, fmt.Errorf("ADS type count mismatch")
	}
	return types, nil
}

// AdsDatatypeEntry has a 42-byte header, strings, array bounds, nested
// entries and optional attributes. EntryLength includes the nested entries.
func parseType(data []byte, depth int) (plcType, []byte, error) {
	var t plcType
	if len(data) < 45 || depth > 16 {
		return t, nil, fmt.Errorf("invalid ADS type entry")
	}
	le := binary.LittleEndian
	n := int(le.Uint32(data))
	a, b, c := int(le.Uint16(data[32:])), int(le.Uint16(data[34:])), int(le.Uint16(data[36:]))
	dims, fields := int(le.Uint16(data[38:])), int(le.Uint16(data[40:]))
	start := 45 + a + b + c + 8*dims
	if n > len(data) || start+fields*45 > n || data[42+a] != 0 || data[43+a+b] != 0 || data[44+a+b+c] != 0 {
		return t, nil, fmt.Errorf("invalid ADS type length")
	}
	t.name, t.kind = string(data[42:42+a]), string(data[43+a:43+a+b])
	t.size = int(le.Uint32(data[16:]))
	rest := data[start:n]
	for range fields {
		f, next, err := parseType(rest, depth+1)
		if err != nil {
			return t, nil, err
		}
		if memberName.MatchString(f.name) && f.size > 0 && f.size <= t.size && len(f.kind) <= 256 {
			t.fields = append(t.fields, f)
		}
		rest = next
	}
	return t, data[n:], nil
}

var memberName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
var arrayType = regexp.MustCompile(`(?i)^ARRAY\s*\[([^\]]+)\]\s*OF\s+(.+)$`)

type dimension struct{ lower, count int }

func dimensions(bounds string, size int) ([]dimension, int) {
	var dims []dimension
	for _, part := range strings.Split(bounds, ",") {
		a, b, ok := strings.Cut(part, "..")
		lo, e1 := strconv.ParseInt(strings.TrimSpace(a), 10, 32)
		hi, e2 := strconv.ParseInt(strings.TrimSpace(b), 10, 32)
		n := int(hi - lo + 1)
		if !ok || e1 != nil || e2 != nil || n < 1 || size < n || size%n != 0 || len(dims) >= 8 {
			return nil, 0
		}
		dims = append(dims, dimension{int(lo), n})
		size /= n
	}
	return dims, size
}

type browser struct {
	query   string
	types   map[string]plcType
	seen    map[string]bool
	items   []Symbol
	scanned int
}

func (b *browser) expand(p Symbol, depth int) bool {
	b.scanned++
	if b.scanned > 100000 {
		return false
	}
	if depth > 16 || len(p.Name) > 249 {
		return true
	}
	p.DataType = scalarType(p.PLCType, p.Size)
	if p.DataType == "" {
		if m := arrayType.FindStringSubmatch(p.PLCType); m != nil {
			dims, width := dimensions(m[1], p.Size)
			if width > 0 {
				index := make([]string, len(dims))
				for i := 0; i < p.Size/width; i++ {
					k := i
					for j := len(dims) - 1; j >= 0; j-- {
						d := dims[j]
						index[j] = strconv.Itoa(d.lower + k%d.count)
						k /= d.count
					}
					name := p.Name + "[" + strings.Join(index, ",") + "]"
					if !b.expand(Symbol{Name: name, PLCType: m[2], Size: width}, depth+1) {
						return false
					}
				}
				return true
			}
		}
		if t, ok := b.types[strings.ToUpper(p.PLCType)]; ok && t.size == p.Size {
			for _, f := range t.fields {
				if !b.expand(Symbol{Name: p.Name + "." + f.name, PLCType: f.kind, Size: f.size}, depth+1) {
					return false
				}
			}
			return true
		}
	}
	return b.include(p)
}

func (b *browser) include(p Symbol) bool {
	if strings.Contains(strings.ToLower(p.Name), b.query) && !b.seen[p.Name] {
		b.seen[p.Name] = true
		b.items = append(b.items, p)
	}
	return len(b.items) <= MaxPoints
}
