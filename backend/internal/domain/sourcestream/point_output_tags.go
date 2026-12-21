package sourcestream

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"

	"backend/internal/streamexec"
	"backend/internal/unsref"
)

// Share the editor's tag declaration. All protocol-specific wire addresses
// still belong to the Source binding and are checked by programAcquiredSource.
type pointOutputTag standardTag

func (t pointOutputTag) validate() error {
	protocol, id, _ := strings.Cut(t.ResourceRef, ":")
	if !unsref.ValidMetadataID(t.TagCode) || strings.TrimSpace(id) == "" || len(t.ResourceRef) > streamexec.MaxProgramResourceRefBytes || t.JSONPath != "" {
		return invalid("extensions.pointOutput.tags", "invalid")
	}
	switch protocol {
	case "modbus":
		if t.ElementIndex != nil && (*t.ElementIndex < 0 || *t.ElementIndex >= 2000) {
			return invalid("extensions.pointOutput.tags.elementIndex", "outOfRange")
		}
		switch t.ModbusEncoding {
		case "", "uint16", "int16", "uint32-be", "uint32-le", "int32-be", "int32-le", "float32-be", "float32-le":
		default:
			return invalid("extensions.pointOutput.tags.modbusEncoding", "unsupported")
		}
	case "s7", "bacnet", "knx", "snmp", "ads", "ethercat", "io-link", "keyence-iv2", "profinet-io", "profibus-dp":
		if t.ElementIndex != nil || t.ModbusEncoding != "" {
			return invalid("extensions.pointOutput.tags", "unsupportedField")
		}
	default:
		return invalid("extensions.pointOutput.tags.resourceRef", "unsupported")
	}
	switch t.DataType {
	case "number", "integer", "string", "boolean":
	default:
		return invalid("extensions.pointOutput.tags.dataType", "unsupported")
	}
	if t.Scale != nil && (*t.Scale == 0 || !finitePointValue(*t.Scale)) {
		return invalid("extensions.pointOutput.tags.scale", "outOfRange")
	}
	if t.Offset != nil && !finitePointValue(*t.Offset) {
		return invalid("extensions.pointOutput.tags.offset", "outOfRange")
	}
	return nil
}

func (t pointOutputTag) validatePolicy(p pointReportPolicy) error {
	if err := p.validate(); err != nil {
		return err
	}
	// The output must still satisfy the selected point's existing Sample schema.
	if (p.Deadband != "" || p.Mode == "window" && p.Aggregation != "last") && t.DataType != "number" && t.DataType != "integer" {
		return invalid("extensions.pointOutput.tags.dataType", "unsupported")
	}
	if p.Aggregation == "avg" && t.DataType != "number" {
		return invalid("extensions.pointOutput.tags.aggregation", "unsupported")
	}
	return nil
}

func (t pointOutputTag) reading(input SourceInput) pointReading {
	r := pointReading{Quality: "BadNoData", SampleTime: input.ReceivedAt}
	if input.ResourceRef != t.ResourceRef {
		return r
	}
	if input.PointSampleTime > 0 && strings.HasPrefix(t.ResourceRef, "ads:") {
		r.SampleTime = input.PointSampleTime
	}
	if input.PointStatus != "" {
		r.Quality = input.PointStatus
		return r
	}
	if value := t.engineeringValue(t.rawValue(input.Data)); value != nil {
		r.Value, r.Quality = value, "Good"
	}
	return r
}

// A Modbus range can back several tags. Preview the decoded value of the
// selected element before scaling, never the entire register response.
func (t pointOutputTag) rawValue(raw any) any {
	if strings.HasPrefix(t.ResourceRef, "modbus:") {
		if envelope, ok := raw.(map[string]any); ok {
			raw = envelope["values"]
		}
		index := 0
		if t.ElementIndex != nil {
			index = *t.ElementIndex
		}
		raw = t.modbusValue(raw, index)
	} else if envelope, ok := raw.(map[string]any); ok && len(envelope) == 1 {
		raw = envelope["value"]
	}
	return raw
}

// Local Modbus drivers return native slices. The remote adapter decodes JSON.
func modbusElement(values any, index int) any {
	if index < 0 {
		return nil
	}
	switch items := values.(type) {
	case []any:
		if index < len(items) {
			return items[index]
		}
	case []uint16:
		if index < len(items) {
			return items[index]
		}
	case []bool:
		if index < len(items) {
			return items[index]
		}
	}
	return nil
}

func (t pointOutputTag) modbusValue(values any, index int) any {
	first := modbusElement(values, index)
	if flag, ok := first.(bool); ok && t.ModbusEncoding == "" {
		return flag
	}
	word := func(value any) (uint32, bool) {
		n, ok := pointFloat(value)
		return uint32(n), ok && n >= 0 && n <= math.MaxUint16 && math.Trunc(n) == n
	}
	hi, ok := word(first)
	if !ok {
		return nil
	}
	switch t.ModbusEncoding {
	case "", "uint16":
		return float64(hi)
	case "int16":
		return float64(int16(hi))
	}
	lo, ok := word(modbusElement(values, index+1))
	if !ok {
		return nil
	}
	// "-le" swaps the two registers (CDAB), preserving byte order within each word.
	if strings.HasSuffix(t.ModbusEncoding, "-le") {
		hi, lo = lo, hi
	}
	bits := hi<<16 | lo
	switch t.ModbusEncoding {
	case "float32-be", "float32-le":
		return float64(math.Float32frombits(bits))
	case "int32-be", "int32-le":
		return float64(int32(bits))
	case "uint32-be", "uint32-le":
		return float64(bits)
	}
	return nil
}

func finitePointValue(n float64) bool {
	return !math.IsInf(n, 0) && !math.IsNaN(n)
}

func pointFloat(value any) (float64, bool) {
	switch v := value.(type) {
	case float64:
		return v, finitePointValue(v)
	case float32:
		return float64(v), finitePointValue(float64(v))
	case uint16:
		return float64(v), true
	case json.Number:
		n, err := v.Float64()
		return n, err == nil && finitePointValue(n)
	}
	n, ok := pointNumber(value)
	if !ok {
		return 0, false
	}
	f, _ := n.Float64()
	return f, finitePointValue(f)
}

func (t pointOutputTag) engineeringValue(raw any) any {
	var n float64
	switch v := raw.(type) {
	case string:
		switch t.DataType {
		case "string":
			return v
		case "boolean":
			switch v {
			case "1", "true":
				return true
			case "0", "false":
				return false
			}
			return nil
		}
		if strings.Contains(v, "_") {
			return nil
		}
		var err error
		n, err = strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			return nil
		}
	case bool:
		switch t.DataType {
		case "boolean":
			return v
		case "string":
			return strconv.FormatBool(v)
		}
		if v {
			n = 1
		}
	default:
		var ok bool
		n, ok = pointFloat(v)
		if !ok {
			return nil
		}
		switch t.DataType {
		case "boolean":
			if n == 0 || n == 1 {
				return n == 1
			}
			return nil
		case "string":
			if n == 0 {
				return "0"
			}
			text, _ := json.Marshal(n)
			return string(text)
		}
	}
	// Compute the engineering conversion in decimal before rounding once for
	// the script runtime. An intermediate 3 * 0.1 must not breach a 0.1 deadband.
	if (t.Scale != nil && *t.Scale != 1) || (t.Offset != nil && *t.Offset != 0) {
		value, ok := pointNumber(n)
		if !ok {
			return nil
		}
		if t.Scale != nil {
			scale, _ := pointNumber(*t.Scale)
			value.Mul(value, scale)
		}
		if t.Offset != nil {
			offset, _ := pointNumber(*t.Offset)
			value.Add(value, offset)
		}
		n, _ = value.Float64()
	}
	if !finitePointValue(n) {
		return nil
	}
	if t.DataType == "integer" {
		// Math.round uses ties toward +infinity, including for negative readings.
		rounded := math.Floor(n)
		if n-rounded >= 0.5 {
			rounded++
		}
		if math.Abs(rounded) > 1<<53-1 {
			return nil
		}
		return int64(rounded)
	}
	return n
}
