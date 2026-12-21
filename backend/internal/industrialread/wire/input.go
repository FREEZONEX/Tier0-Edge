package wire

import (
	"encoding/binary"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// InputField is a big-endian field in a process input image. Bit 0 is the LSB.
type InputField struct {
	offset, width int
	kind          string
}

var inputKind = regexp.MustCompile(`^(bit[0-7]|u?int(8|16|32)|float32)$`)

func ParseInputField(offset, kind string, limit int) (InputField, error) {
	n, err := strconv.Atoi(offset)
	if err != nil || n < 0 || strconv.Itoa(n) != offset || !inputKind.MatchString(kind) {
		return InputField{}, fmt.Errorf("invalid process field")
	}
	width := 1
	if strings.HasSuffix(kind, "16") {
		width = 2
	}
	if strings.HasSuffix(kind, "32") {
		width = 4
	}
	if n > limit-width {
		return InputField{}, fmt.Errorf("process field out of range")
	}
	return InputField{n, width, kind}, nil
}

func (f InputField) Decode(data []byte) (any, error) {
	if f.width == 0 || len(data) < f.offset+f.width {
		return nil, fmt.Errorf("short process input")
	}
	b := data[f.offset:]
	switch f.kind {
	case "uint8":
		return b[0], nil
	case "int8":
		return int8(b[0]), nil
	case "uint16":
		return binary.BigEndian.Uint16(b), nil
	case "int16":
		return int16(binary.BigEndian.Uint16(b)), nil
	case "uint32":
		return binary.BigEndian.Uint32(b), nil
	case "int32":
		return int32(binary.BigEndian.Uint32(b)), nil
	case "float32":
		v := math.Float32frombits(binary.BigEndian.Uint32(b))
		if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
			return nil, fmt.Errorf("invalid process float")
		}
		return v, nil
	default:
		return b[0]&(1<<(f.kind[3]-'0')) != 0, nil
	}
}
