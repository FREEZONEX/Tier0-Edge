package opcdaruntime

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"

	"github.com/oiweiwei/go-msrpc/msrpc/dcom/oaut"
	"github.com/oiweiwei/go-opcda/opc/opcda/iopcsyncio/v0"
)

// WriteResult reports the server HRESULT for one requested item. A negative
// HRESULT is an item-level failure; a call-level transport or protocol error is
// returned as an error instead.
type WriteResult struct {
	ItemID  string `json:"itemId"`
	HRESULT int32  `json:"hresult"`
}

// R8Value forces an OPC DA write to use VT_R8 even for an integral value that
// a JSON number would otherwise encode as VT_I4.
type R8Value float64

// Write uses the shared group and synchronously writes one value per item. It
// never retries a write after transport failure because the device may have
// accepted the first attempt.
func (c *Client) Write(ctx context.Context, itemIDs []string, values []any) ([]WriteResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || len(itemIDs) == 0 || len(itemIDs) > 1024 || len(values) != len(itemIDs) {
		return nil, fmt.Errorf("opcda: client closed or invalid write request")
	}
	variants := make([]*oaut.Variant, len(values))
	for i, id := range itemIDs {
		if strings.TrimSpace(id) == "" {
			return nil, fmt.Errorf("opcda: empty item ID")
		}
		variant, err := variantForValue(values[i])
		if err != nil {
			return nil, fmt.Errorf("opcda: item %q: %w", id, err)
		}
		variants[i] = variant
	}
	handles, itemErrors, _, err := c.ensureHandles(ctx, itemIDs)
	if err != nil {
		return nil, err
	}
	group, err := c.getGroup(ctx)
	if err != nil {
		return nil, err
	}
	results := make([]WriteResult, len(itemIDs))
	writeHandles := make([]uint32, 0, len(itemIDs))
	writeValues := make([]*oaut.Variant, 0, len(itemIDs))
	indices := make([]int, 0, len(itemIDs))
	for i := range itemIDs {
		if itemErrors[i] < 0 {
			results[i] = WriteResult{ItemID: itemIDs[i], HRESULT: itemErrors[i]}
			continue
		}
		writeHandles = append(writeHandles, handles[i])
		writeValues = append(writeValues, variants[i])
		indices = append(indices, i)
	}
	if len(writeHandles) == 0 {
		return results, nil
	}
	written, err := group.sync.Write(ctx, &iopcsyncio.WriteRequest{
		This: c.this, Count: uint32(len(writeHandles)), Server: writeHandles, ItemValues: writeValues,
	})
	if err != nil {
		return nil, fmt.Errorf("opcda: write: %w", err)
	}
	if len(written.Errors) != len(writeHandles) {
		return nil, fmt.Errorf("opcda: invalid write response")
	}
	for j, i := range indices {
		results[i] = WriteResult{ItemID: itemIDs[i], HRESULT: written.Errors[j]}
	}
	return results, nil
}

func variantForValue(value any) (*oaut.Variant, error) {
	switch v := value.(type) {
	case json.Number:
		if i, err := v.Int64(); err == nil {
			return variantForValue(i)
		}
		f, err := v.Float64()
		if err != nil {
			return nil, fmt.Errorf("invalid number")
		}
		return variantForValue(f)
	case bool:
		return newVariant(oaut.VarEnumBool, &oaut.Variant_VarUnion{Value: &oaut.Variant_VarUnion_Bool{Bool: boolWire(v)}}), nil
	case string:
		return newVariant(oaut.VarEnumString, &oaut.Variant_VarUnion{Value: &oaut.Variant_VarUnion_BSTR{BSTR: &oaut.String{Data: v}}}), nil
	case int:
		return variantForValue(int64(v))
	case int8:
		return variantForValue(int64(v))
	case int16:
		return newVariant(oaut.VarEnumI2, &oaut.Variant_VarUnion{Value: &oaut.Variant_VarUnion_Short{Short: v}}), nil
	case int32:
		return newVariant(oaut.VarEnumI4, &oaut.Variant_VarUnion{Value: &oaut.Variant_VarUnion_Long{Long: v}}), nil
	case int64:
		if v < math.MinInt32 || v > math.MaxInt32 {
			return nil, fmt.Errorf("integer value out of range")
		}
		return newVariant(oaut.VarEnumI4, &oaut.Variant_VarUnion{Value: &oaut.Variant_VarUnion_Long{Long: int32(v)}}), nil
	case uint:
		return variantForValue(uint64(v))
	case uint8:
		return newVariant(oaut.VarEnumUI1, &oaut.Variant_VarUnion{Value: &oaut.Variant_VarUnion_Byte{Byte: v}}), nil
	case uint16:
		return newVariant(oaut.VarEnumUI2, &oaut.Variant_VarUnion{Value: &oaut.Variant_VarUnion_Ushort{Ushort: v}}), nil
	case uint32:
		return newVariant(oaut.VarEnumUI4, &oaut.Variant_VarUnion{Value: &oaut.Variant_VarUnion_Ulong{Ulong: v}}), nil
	case uint64:
		return newVariant(oaut.VarEnumUI8, &oaut.Variant_VarUnion{Value: &oaut.Variant_VarUnion_UlongLong{UlongLong: v}}), nil
	case R8Value:
		f := float64(v)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, fmt.Errorf("invalid float value")
		}
		return newVariant(oaut.VarEnumR8, &oaut.Variant_VarUnion{Value: &oaut.Variant_VarUnion_Double{Double: f}}), nil
	case float32:
		if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
			return nil, fmt.Errorf("invalid float value")
		}
		return newVariant(oaut.VarEnumR4, &oaut.Variant_VarUnion{Value: &oaut.Variant_VarUnion_Float{Float: v}}), nil
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return nil, fmt.Errorf("invalid float value")
		}
		if v == math.Trunc(v) && v >= math.MinInt32 && v <= math.MaxInt32 {
			return newVariant(oaut.VarEnumI4, &oaut.Variant_VarUnion{Value: &oaut.Variant_VarUnion_Long{Long: int32(v)}}), nil
		}
		return newVariant(oaut.VarEnumR8, &oaut.Variant_VarUnion{Value: &oaut.Variant_VarUnion_Double{Double: v}}), nil
	default:
		return nil, fmt.Errorf("unsupported value type %T", value)
	}
}

func newVariant(vt oaut.VarEnum, un *oaut.Variant_VarUnion) *oaut.Variant {
	return &oaut.Variant{VT: uint16(vt), VarUnion: un}
}

func boolWire(value bool) int16 {
	if value {
		return -1
	}
	return 0
}
