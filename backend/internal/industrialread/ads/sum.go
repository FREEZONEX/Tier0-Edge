package ads

import (
	"encoding/binary"
	"fmt"
	"strings"
	"time"

	"backend/internal/industrialread/wire"
)

const chunkSize = 64
const retryInterval = 5 * time.Second

// Bad is a point status, never a string sample.
type Bad string

func rejected(code uint32) Bad { return Bad(fmt.Sprintf("BadADS(0x%x)", code)) }

type result struct {
	code uint32
	data []byte
}

// SumReadWrite packs variable-length results after all status/length pairs.
func (s *Session) lookup(group uint32, names []string, width int) ([]result, error) {
	if !s.singleLookup {
		results, err := s.sumLookup(group, names, width)
		if !unsupportedSum(err) {
			return results, err
		}
		s.singleLookup = true
	}
	results := make([]result, len(names))
	for i, name := range names {
		body := append([]byte(name), 0)
		data, err := s.exchange(9, append(words(group, 0, uint32(width), uint32(len(body))), body...), width)
		if code, ok := err.(resultError); ok {
			results[i].code = uint32(code)
		} else if err != nil {
			return nil, err
		} else {
			results[i].data = data
		}
	}
	return results, nil
}
func (s *Session) sumLookup(group uint32, names []string, width int) ([]result, error) {
	n := len(names)
	var commands, body []byte
	for _, name := range names {
		commands = append(commands, words(group, 0, uint32(width), uint32(len(name)+1))...)
		body = append(append(body, name...), 0)
	}
	size := n * (8 + width)
	payload := append(words(0xf082, uint32(n), uint32(size), uint32(len(commands)+len(body))), commands...)
	data, err := s.exchange(9, append(payload, body...), size)
	if err != nil {
		return nil, err
	}
	if len(data) < 8*n {
		return nil, fmt.Errorf("truncated ADS lookup")
	}
	le := binary.LittleEndian
	out := make([]result, n)
	rest := data[8*n:]
	for i := range out {
		length := le.Uint32(data[8*i+4:])
		if length > uint32(width) || length > uint32(len(rest)) {
			return nil, fmt.Errorf("invalid ADS lookup length")
		}
		out[i] = result{le.Uint32(data[8*i:]), rest[:length]}
		rest = rest[length:]
	}
	if len(rest) > 0 {
		return nil, fmt.Errorf("trailing ADS lookup bytes")
	}
	return out, nil
}

func (s *Session) resolve(points []Point) error {
	var names []string
	seen := map[string]bool{}
	now := time.Now()
	for _, p := range points {
		name, ok := strings.CutPrefix(p.Address, "symbol:")
		if !ok || seen[name] {
			continue
		}
		seen[name] = true
		if b, cached := s.cache[name]; cached && (b.failure == "" && s.counterSize > 0 || now.Before(b.retry)) {
			continue
		}
		names = append(names, name)
	}
	if len(names) == 0 {
		return nil
	}
	infos, err := s.lookup(0xf009, names, 2048)
	if err != nil {
		return err
	}
	var acquire []string
	for i, name := range names {
		info := infos[i]
		b := binding{}
		if info.code != 0 {
			b.failure = rejected(info.code)
		} else {
			items, e := parseSymbols(info.data, 1, "")
			if e != nil || len(items) != 1 || !strings.EqualFold(items[0].Name, name) {
				b.failure = "BadADSMetadata"
			} else {
				b.kind, b.size = items[0].DataType, items[0].Size
				if b.kind == "" {
					b.failure = "BadTypeMismatch"
				}
			}
		}
		if old, ok := s.cache[name]; ok && old.failure == "" {
			if b.failure == "" && old.kind == b.kind && old.size == b.size {
				continue
			}
			s.retired = append(s.retired, words(old.handle)...)
		}
		if b.failure == "" {
			acquire = append(acquire, name)
		} else {
			b.retry = now.Add(retryInterval)
		}
		s.cache[name] = b
	}
	if len(acquire) == 0 {
		return nil
	}
	handles, err := s.lookup(0xf003, acquire, 4)
	if err != nil {
		return err
	}
	for i, name := range acquire {
		r := handles[i]
		b := s.cache[name]
		if r.code != 0 {
			b.failure = rejected(r.code)
			b.retry = now.Add(retryInterval)
		} else if len(r.data) != 4 {
			return fmt.Errorf("invalid ADS handle size")
		} else {
			b.handle = binary.LittleEndian.Uint32(r.data)
		}
		s.cache[name] = b
	}
	return nil
}

// A full download changes the symbol version. An online change can leave that
// byte untouched, so also sample the runtime counter when it is exported.
func (s *Session) guards() ([]byte, int) {
	headers := words(0xf008, 0, 1)
	if s.counterSize > 0 {
		headers = append(headers, words(0xf005, s.counter, uint32(s.counterSize))...)
	}
	return headers, s.counterSize + 1
}

func (s *Session) read(headers []byte, size int) ([]byte, []byte, error) {
	n := len(headers) / 12
	if !s.singleRead {
		status, data, err := s.sumRead(headers, size)
		if !unsupportedSum(err) {
			return status, data, err
		}
		s.singleRead = true
	}
	status, data := make([]byte, 4*n), make([]byte, size)
	pos := 0
	for i := range n {
		h := headers[i*12 : (i+1)*12]
		width := int(binary.LittleEndian.Uint32(h[8:]))
		b, err := s.request(2, h, width)
		if code, ok := err.(resultError); ok {
			binary.LittleEndian.PutUint32(status[4*i:], uint32(code))
		} else if err != nil {
			return nil, nil, err
		} else {
			copy(data[pos:], b)
		}
		pos += width
	}
	return status, data, nil
}
func (s *Session) sumRead(headers []byte, size int) ([]byte, []byte, error) {
	n := len(headers) / 12
	total := 4*n + size
	data, err := s.request(9, append(words(0xf080, uint32(n), uint32(total), uint32(len(headers))), headers...), total)
	if err != nil {
		return nil, nil, err
	}
	return data[:4*n], data[4*n:], nil
}

func (s *Session) initVersion() error {
	name, width := "TwinCAT_SystemInfoVarList._AppInfo.OnlineChangeCnt", 4
	if s.options.TargetPort >= 800 && s.options.TargetPort < 850 {
		name, width = ".SYSTEMINFO.ONLINECHANGECOUNT", 2
	}
	counters, err := s.lookup(0xf003, []string{name}, 4)
	if err != nil {
		return err
	}
	if r := counters[0]; r.code == 0 {
		if len(r.data) != 4 {
			return fmt.Errorf("invalid ADS counter handle")
		}
		s.counter, s.counterSize = binary.LittleEndian.Uint32(r.data), width
	}
	headers, size := s.guards()
	status, data, err := s.read(headers, size)
	if err != nil {
		return err
	}
	if !allOK(status) {
		return fmt.Errorf("ADS symbol version unavailable")
	}
	s.version = string(data)
	return nil
}

func allOK(status []byte) bool {
	for _, b := range status {
		if b != 0 {
			return false
		}
	}
	return true
}

func (s *Session) chunk(points []Point, values map[string]any, retry bool) error {
	var headers []byte
	var active []Point
	size, guardSize := 0, 0
	for _, p := range points {
		if strings.HasPrefix(p.Address, "symbol:") {
			if s.version == "" {
				if err := s.initVersion(); err != nil {
					return err
				}
			}
			if err := s.resolve(points); err != nil {
				return err
			}
			headers, guardSize = s.guards()
			size = guardSize
			break
		}
	}
	guardStatusBytes := (len(headers) / 12) * 4
	for _, p := range points {
		group, offset, bad := s.location(p)
		if bad != "" {
			values["ads:"+p.ID] = bad
			continue
		}
		active = append(active, p)
		size += p.Count
		headers = append(headers, words(group, offset, uint32(p.Count))...)
	}
	status, data, err := s.read(headers, size)
	if err != nil {
		return err
	}
	if guardSize > 0 && (!allOK(status[:guardStatusBytes]) || string(data[:guardSize]) != s.version) {
		if err := s.reset(); err != nil {
			return err
		}
		if !retry {
			return fmt.Errorf("ADS symbols changed during retry")
		}
		return s.chunk(points, values, false)
	}
	status, data = status[guardStatusBytes:], data[guardSize:]
	var stale []Point
	for _, p := range active {
		code := binary.LittleEndian.Uint32(status)
		raw := data[:p.Count]
		status, data = status[4:], data[p.Count:]
		key := "ads:" + p.ID
		if code != 0 {
			values[key] = rejected(code)
			if name, ok := strings.CutPrefix(p.Address, "symbol:"); ok && (code == 0x711 || code == 0x710) {
				if b, ok := s.cache[name]; ok {
					s.invalidate(p, b.handle)
				}
				if retry {
					stale = append(stale, p)
				} else {
					s.cache[name] = binding{failure: rejected(code), retry: time.Now().Add(retryInterval)}
				}
			}
			continue
		}
		v, e := decode(p, raw)
		if e != nil {
			values[key] = Bad("BadDecodingError")
		} else {
			values[key] = v
		}
	}
	if len(stale) > 0 {
		return s.chunk(stale, values, false)
	}
	return nil
}

func (s *Session) releaseBatch(handles []byte) error {
	if !s.singleRelease {
		err := s.sumRelease(handles)
		if !unsupportedSum(err) {
			return err
		}
		s.singleRelease = true
	}
	for len(handles) > 0 {
		_, err := s.request(3, append(words(0xf006, 0, 4), handles[:4]...), 0)
		if err != nil && err != resultError(0x710) && err != resultError(0x711) {
			return err
		}
		handles = handles[4:]
	}
	return nil
}
func (s *Session) sumRelease(handles []byte) error {
	n := uint32(len(handles) / 4)
	payload := words(0xf081, n, 4*n, 16*n)
	for range n {
		payload = append(payload, words(0xf006, 0, 4)...)
	}
	result, err := s.request(9, append(payload, handles...), len(handles))
	if err != nil {
		return err
	}
	for i := 0; i < len(result); i += 4 {
		if code := binary.LittleEndian.Uint32(result[i:]); code != 0 && code != 0x710 && code != 0x711 {
			return wire.Rejectedf("ADS release error 0x%x", code)
		}
	}
	return nil
}

func (s *Session) location(p Point) (uint32, uint32, Bad) {
	name, ok := strings.CutPrefix(p.Address, "symbol:")
	if !ok {
		group, offset, _ := parse(p)
		return group, offset, ""
	}
	b := s.cache[name]
	if b.failure != "" {
		return 0, 0, b.failure
	}
	kind := p.DataType
	if kind == "STRING_LATIN1" {
		kind = "STRING"
	}
	if b.kind != kind || b.size != p.Count {
		return 0, 0, "BadTypeMismatch"
	}
	return 0xf005, b.handle, ""
}

func (s *Session) invalidate(p Point, offset uint32) {
	if name, ok := strings.CutPrefix(p.Address, "symbol:"); ok {
		if b, ok := s.cache[name]; ok && b.failure == "" && b.handle == offset {
			s.retired = append(s.retired, words(offset)...)
			delete(s.cache, name)
		}
	}
}
