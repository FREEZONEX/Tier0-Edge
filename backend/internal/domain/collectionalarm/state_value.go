package collectionalarm

import (
	"bytes"
	"encoding/json"
	"math"
	"math/big"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	maxStateStringLength = 128
	maxSafeStateInteger  = 1<<53 - 1
	maxStateNumberBytes  = 64
)

type stateType byte

const (
	invalidState stateType = iota
	falseState
	trueState
	integerStateKind
	stringState
	encodedNumberState
)

type stateScalar struct {
	kind    stateType
	integer int64
	text    string
}

// DecodeStateValue returns the typed rule operand as a bool, int64, or string.
func DecodeStateValue(raw json.RawMessage) (any, error) {
	state := decodeStateScalar(raw)
	if state.kind == invalidState {
		return nil, ErrInvalid
	}
	return state.value(), nil
}

func decodeStateScalar(raw json.RawMessage) stateScalar {
	raw = bytes.TrimSpace(raw)
	// Each Unicode character fits into two JSON Unicode escapes at most.
	if len(raw) == 0 || len(raw) > 12*maxStateStringLength+2 || !utf8.Valid(raw) || !json.Valid(raw) {
		return stateScalar{}
	}
	switch raw[0] {
	case '"':
		var value string
		if json.Unmarshal(raw, &value) == nil {
			return sampleState(value)
		}
	case 't':
		return stateScalar{kind: trueState}
	case 'f':
		return stateScalar{kind: falseState}
	default:
		return integerState(string(raw))
	}
	return stateScalar{}
}

func sampleState(raw any) stateScalar {
	switch value := raw.(type) {
	case bool:
		if value {
			return stateScalar{kind: trueState}
		}
		return stateScalar{kind: falseState}
	case string:
		if len(value) <= utf8.UTFMax*maxStateStringLength && utf8.ValidString(value) &&
			(len(value) <= maxStateStringLength || utf8.RuneCountInString(value) <= maxStateStringLength) {
			return stateScalar{kind: stringState, text: value}
		}
	case json.Number:
		// Retain only bounded text on the commit path. The worker checks
		// decimal and exponent spellings for exact integer representation.
		if len(value) <= maxStateNumberBytes {
			return stateScalar{kind: encodedNumberState, text: string(value)}
		}
	default:
		if numeric, ok := number(raw); ok && math.Abs(numeric) <= maxSafeStateInteger && math.Trunc(numeric) == numeric {
			return stateScalar{kind: integerStateKind, integer: int64(numeric)}
		}
	}
	return stateScalar{}
}

func integerState(raw string) stateScalar {
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		// A JSON number can represent an integer with a fractional or exponent
		// spelling. Check it exactly instead of rounding through float64.
		if len(raw) > maxStateNumberBytes || !strings.ContainsAny(raw, ".eE") {
			return stateScalar{}
		}
		if index := strings.IndexAny(raw, "eE"); index >= 0 {
			if _, err := strconv.ParseInt(raw[index+1:], 10, 8); err != nil {
				return stateScalar{}
			}
		}
		number, ok := new(big.Rat).SetString(raw)
		if !ok || !number.IsInt() || !number.Num().IsInt64() {
			return stateScalar{}
		}
		value = number.Num().Int64()
	}
	if value < -maxSafeStateInteger || value > maxSafeStateInteger {
		return stateScalar{}
	}
	return stateScalar{kind: integerStateKind, integer: value}
}

func (s stateScalar) value() any {
	switch s.kind {
	case trueState:
		return true
	case falseState:
		return false
	case integerStateKind:
		return s.integer
	case stringState:
		return s.text
	default:
		return nil
	}
}

func (s stateScalar) json() json.RawMessage {
	if s.kind == invalidState {
		return nil
	}
	// Every member of stateScalar is representable as JSON.
	value, _ := json.Marshal(s.value())
	return value
}

func (s stateScalar) decodedNumber() stateScalar {
	if s.kind != encodedNumberState {
		return s
	}
	if !json.Valid([]byte(s.text)) {
		return stateScalar{}
	}
	return integerState(s.text)
}
