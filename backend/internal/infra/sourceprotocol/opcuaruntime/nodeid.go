package opcuaruntime

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode"

	"github.com/gopcua/opcua/ua"
)

// nullGUID is the GUID node-opcua spells for a GUID identifier without a value.
const nullGUID = "00000000-0000-0000-0000-000000000000"

// nodeIDString returns the node identifier the way node-opcua spells it.
// Unlike gopcua's String it always carries the ns= prefix, so opcua:<node id>
// references stay byte-identical to the ones the Node adapter stored.
func nodeIDString(id *ua.NodeID) string {
	if id == nil {
		return ""
	}
	switch id.Type() {
	case ua.NodeIDTypeTwoByte, ua.NodeIDTypeFourByte, ua.NodeIDTypeNumeric:
		return fmt.Sprintf("ns=%d;i=%d", id.Namespace(), id.IntID())
	case ua.NodeIDTypeString:
		return fmt.Sprintf("ns=%d;s=%s", id.Namespace(), id.StringID())
	case ua.NodeIDTypeGUID:
		return fmt.Sprintf("ns=%d;g=%s", id.Namespace(), guidText(id))
	case ua.NodeIDTypeByteString:
		return fmt.Sprintf("ns=%d;b=%s", id.Namespace(), id.StringID())
	default:
		return ""
	}
}

// guidText spells a GUID identifier the way node-opcua does: upper case and
// dashed. A GUID node id without a value becomes the null GUID.
func guidText(id *ua.NodeID) string {
	if text := id.StringID(); text != "" {
		return text
	}
	return nullGUID
}

// parseNodeID resolves the identifier spellings that reach the adapter from
// Backend: definition.opcua.nodeIds entries, the text after an opcua: prefix,
// parent, and discovery roots. It mirrors node-opcua's resolveNodeId on plain
// strings, which wrote the references already stored; gopcua's ParseNodeID
// accepts and spells different things. Two inputs node-opcua resolves are
// rejected here instead: well-known browse names such as ObjectsFolder (an
// address space alias table, not a node id spelling), and a g= or bare GUID
// with trailing junk (node-opcua keeps the junk, gopcua cannot store it, and
// re-spelling it would silently rewrite the stored reference). One shape
// node-opcua re-reads lossily is handled here instead: the canonical
// ns=<index>;<tag>=<value> form nodeIDString writes is split anchored, so an
// identifier value that itself contains ns=...;t=... survives the round trip.
func parseNodeID(text string) (*ua.NodeID, error) {
	if text == "" {
		// resolveNodeId("") coerces the empty string to the null node id.
		return ua.NewNumericNodeID(0, 0), nil
	}
	if len(text) >= 2 {
		switch text[:2] {
		case "i=":
			return numericID(0, text[2:])
		case "s=":
			return ua.NewStringNodeID(0, text[2:]), nil
		case "b=":
			return ua.NewByteStringNodeID(0, decodeOpaque(text[2:])), nil
		case "g=":
			return guidID(0, text[2:], true)
		}
	}
	if isGUIDText(text) {
		return guidID(0, text, false)
	}
	// nodeIDString writes ns=<index>;<tag>=<value> and that canonical form is
	// what the stored references use, so read it back the way node-opcua reads
	// its anchored prefixes (the two-character dispatch, and nsu=...; split at
	// the first semicolon): index up to that semicolon, identifier type right
	// after it, value verbatim. A value carrying a further ;ns= section goes
	// to the unanchored patterns below, which node-opcua tries first there
	// (ns=1;s=x;ns=2;i=3 resolves to ns=2;i=3).
	if digits, after, ok := cutNamespacePrefix(text); ok && !strings.Contains(after, ";ns=") {
		ns, err := namespaceIndex(digits)
		if err != nil {
			return nil, err
		}
		switch {
		case strings.HasPrefix(after, "i="):
			return numericID(ns, after[2:])
		case strings.HasPrefix(after, "s="):
			return ua.NewStringNodeID(ns, after[2:]), nil
		case strings.HasPrefix(after, "b="):
			return ua.NewByteStringNodeID(ns, decodeOpaque(after[2:])), nil
		case strings.HasPrefix(after, "g="):
			return guidID(ns, after[2:], false)
		}
	}
	// node-opcua's ns= patterns are unanchored and tried in this order, each
	// scanning the whole string, so a later ns=2;i=3 outranks an earlier
	// ns=1;s=....
	if digits, value, ok := scanNamespace(text, "i", true); ok {
		ns, err := namespaceIndex(digits)
		if err != nil {
			return nil, err
		}
		return numericID(ns, value)
	}
	if digits, value, ok := scanNamespace(text, "s", false); ok {
		ns, err := namespaceIndex(digits)
		if err != nil {
			return nil, err
		}
		return ua.NewStringNodeID(ns, value), nil
	}
	if digits, value, ok := scanNamespace(text, "b", false); ok {
		ns, err := namespaceIndex(digits)
		if err != nil {
			return nil, err
		}
		return ua.NewByteStringNodeID(ns, decodeOpaque(value)), nil
	}
	if digits, value, ok := scanNamespace(text, "g", false); ok {
		ns, err := namespaceIndex(digits)
		if err != nil {
			return nil, err
		}
		return guidID(ns, value, false)
	}
	return nil, fmt.Errorf("opcua: cannot parse node id %q", text)
}

// numericID builds a numeric node id the way node-opcua coerces the text after
// i= or ns=...;i=: a run without digits becomes zero, while negatives and
// values beyond UInt32 are assertion failures there and errors here.
func numericID(ns uint16, text string) (*ua.NodeID, error) {
	value, negative, nan, overflow := parseDecimal(text)
	switch {
	case nan:
		return ua.NewNumericNodeID(ns, 0), nil
	case overflow || value > math.MaxUint32 || negative && value != 0:
		return nil, fmt.Errorf("opcua: numeric node id out of range in %q", text)
	}
	return ua.NewNumericNodeID(ns, uint32(value)), nil
}

// guidID builds a GUID node id from the text after g= or ns=...;g=. node-opcua
// upper cases the 36 dashed hex characters; the ns= pattern drops whatever
// follows them, and strict rejects such a tail after a bare g= instead of
// keeping it the way node-opcua would.
func guidID(ns uint16, text string, strict bool) (*ua.NodeID, error) {
	if !isGUIDShape(text) {
		return nil, fmt.Errorf("opcua: invalid GUID node id %q", text)
	}
	if strict && len(text) != 36 {
		return nil, fmt.Errorf("opcua: trailing characters after GUID node id %q", text)
	}
	return ua.NewGUIDNodeID(ns, strings.ToUpper(text[:36])), nil
}

// namespaceIndex converts the digits of ns=<digits>; the scan only ever feeds
// it digit runs, and node-opcua rejects indices beyond UInt16.
func namespaceIndex(digits string) (uint16, error) {
	value, _, _, overflow := parseDecimal(digits)
	if overflow || value > math.MaxUint16 {
		return 0, fmt.Errorf("opcua: node id namespace index out of range in ns=%s", digits)
	}
	return uint16(value), nil
}

// parseDecimal reads the value JavaScript's parseInt(text, 10) would return:
// leading whitespace and a sign are skipped, digits stop at the first other
// character, no digits at all is NaN, and a run too long for uint64 overflows.
func parseDecimal(text string) (value uint64, negative, nan, overflow bool) {
	text = strings.TrimLeftFunc(text, func(r rune) bool { return unicode.IsSpace(r) || r == '\ufeff' })
	switch {
	case strings.HasPrefix(text, "+"):
		text = text[1:]
	case strings.HasPrefix(text, "-"):
		negative = true
		text = text[1:]
	}
	run := text[:digitsLen(text)]
	if run == "" {
		return 0, negative, true, false
	}
	run = strings.TrimLeft(run, "0")
	if run == "" {
		return 0, negative, false, false
	}
	parsed, err := strconv.ParseUint(run, 10, 64)
	if err != nil {
		return 0, negative, false, true
	}
	return parsed, negative, false, false
}

// scanNamespace finds the leftmost ns=<digits>;<tag>= the way node-opcua's
// unanchored patterns do: a pattern may match past the start of the string and
// after positions where an earlier tag failed. tagDigits asks for digits right
// after the tag, as the numeric pattern requires.
func scanNamespace(text, tag string, tagDigits bool) (digits, value string, ok bool) {
	for pos := 0; pos+3 <= len(text); pos++ {
		if text[pos:pos+3] != "ns=" {
			continue
		}
		rest := text[pos+3:]
		run := rest[:digitsLen(rest)]
		if run == "" || len(rest) == len(run) || rest[len(run)] != ';' {
			continue
		}
		after := rest[len(run)+1:]
		if !strings.HasPrefix(after, tag+"=") {
			continue
		}
		value = after[len(tag)+1:]
		if tagDigits && digitsLen(value) == 0 {
			continue
		}
		return run, value, true
	}
	return "", "", false
}

// cutNamespacePrefix splits a leading ns=<digits>; the way node-opcua splits
// its anchored nsu=...; form at the first semicolon: the digits before the
// semicolon are the namespace index, everything after it the identifier.
func cutNamespacePrefix(text string) (digits, after string, ok bool) {
	if !strings.HasPrefix(text, "ns=") {
		return "", "", false
	}
	rest := text[3:]
	run := rest[:digitsLen(rest)]
	if run == "" || len(rest) == len(run) || rest[len(run)] != ';' {
		return "", "", false
	}
	return run, rest[len(run)+1:], true
}

// digitsLen counts the leading ASCII digits of text.
func digitsLen(text string) int {
	n := 0
	for n < len(text) && text[n] >= '0' && text[n] <= '9' {
		n++
	}
	return n
}

// isGUIDText reports whether text is exactly one dashed 36 character GUID,
// case-insensitive, the shape node-opcua accepts as a bare GUID string.
func isGUIDText(text string) bool {
	return len(text) == 36 && isGUIDShape(text)
}

// isGUIDShape reports whether text starts with the dashed hexadecimal GUID
// shape of node-opcua's GUID pattern.
func isGUIDShape(text string) bool {
	if len(text) < 36 {
		return false
	}
	groups := [5]int{8, 4, 4, 4, 12}
	at := 0
	for i, width := range groups {
		for j := 0; j < width; j++ {
			if !isHexDigit(text[at]) {
				return false
			}
			at++
		}
		if i < len(groups)-1 {
			if text[at] != '-' {
				return false
			}
			at++
		}
	}
	return true
}

func isHexDigit(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

// decodeOpaque decodes the text after b= the way V8 decodes base64 for
// Buffer.from, because opaque node ids were round-tripped through it: the
// alphabet also accepts the base64url digits - and _, characters outside the
// alphabet are skipped, padding ends the value, and a dangling final character
// is dropped.
func decodeOpaque(text string) []byte {
	var (
		out  []byte
		bits uint32
		size int
	)
	for i := 0; i < len(text); i++ {
		if text[i] == '=' {
			break
		}
		digit, ok := base64Digit(text[i])
		if !ok {
			continue
		}
		bits = bits<<6 | uint32(digit)
		size++
		if size == 4 {
			out = append(out, byte(bits>>16), byte(bits>>8), byte(bits))
			bits, size = 0, 0
		}
	}
	switch size {
	case 2:
		out = append(out, byte(bits>>4))
	case 3:
		out = append(out, byte(bits>>10), byte(bits>>2))
	}
	return out
}

// base64Digit maps one base64 digit; - and _ decode like + and / because V8's
// base64 decoder accepts both spellings.
func base64Digit(c byte) (int, bool) {
	switch {
	case c >= 'A' && c <= 'Z':
		return int(c - 'A'), true
	case c >= 'a' && c <= 'z':
		return int(c-'a') + 26, true
	case c >= '0' && c <= '9':
		return int(c-'0') + 52, true
	case c == '+' || c == '-':
		return 62, true
	case c == '/' || c == '_':
		return 63, true
	}
	return 0, false
}
