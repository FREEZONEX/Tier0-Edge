package wire

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// Values matches a configured multi-element point exactly, including zero and false.
func Values[T any](raw json.RawMessage, count int) ([]T, error) {
	var parts []json.RawMessage
	if json.Unmarshal(raw, &parts) != nil || len(parts) != count {
		return nil, fmt.Errorf("expected %d point values", count)
	}
	out := make([]T, count)
	for i, p := range parts {
		if bytes.Equal(bytes.TrimSpace(p), []byte("null")) || json.Unmarshal(p, &out[i]) != nil {
			return nil, fmt.Errorf("invalid value at index %d", i)
		}
	}
	return out, nil
}
