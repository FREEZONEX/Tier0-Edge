package opcuaruntime

import (
	"math"
	"reflect"

	"github.com/gopcua/opcua/ua"
)

// Inspect the decoded reading before JSON conversion, which represents both
// null and non-finite numbers as null. Use the same depth and array limits
// as the Node OPC UA adapter.
func hasNonFiniteReading(raw any, depth int) bool {
	if raw == nil || depth > sampleMaxDepth {
		return false
	}
	switch v := raw.(type) {
	case *ua.Variant:
		return v != nil && hasNonFiniteReading(v.Value(), depth+1)
	case *ua.ExtensionObject:
		if v == nil {
			return false
		}
		if body, ok := v.Value.(*rawStructure); ok {
			if body == nil || v.TypeID == nil || v.TypeID.NodeID == nil {
				return false
			}
			info := structureInfoByEncoding(nodeIDString(v.TypeID.NodeID))
			if info == nil {
				return false
			}
			decoded, err := decodeStructureBody(body.body, info)
			return err == nil && hasNonFiniteReading(decoded, depth)
		}
		return hasNonFiniteReading(v.Value, depth)
	case *inlineValue:
		return v != nil && hasNonFiniteReading(v.object, depth)
	case *decodedObject:
		if v != nil {
			for _, m := range v.members {
				if hasNonFiniteReading(m.value, depth+1) {
					return true
				}
			}
		}
		return false
	}

	value := reflect.Indirect(reflect.ValueOf(raw))
	switch value.Kind() {
	case reflect.Float32, reflect.Float64:
		f := value.Float()
		return math.IsNaN(f) || math.IsInf(f, 0)
	case reflect.Struct:
		for i := 0; i < value.NumField(); i++ {
			field := value.Field(i)
			if field.CanInterface() && hasNonFiniteReading(field.Interface(), depth+1) {
				return true
			}
		}
	case reflect.Slice, reflect.Array:
		switch value.Type().Elem().Kind() {
		case reflect.Float32, reflect.Float64, reflect.Struct, reflect.Ptr, reflect.Slice, reflect.Array, reflect.Interface:
			for i := 0; i < min(value.Len(), sampleArrayLimit); i++ {
				if hasNonFiniteReading(value.Index(i).Interface(), depth+1) {
					return true
				}
			}
		}
	}
	return false
}
