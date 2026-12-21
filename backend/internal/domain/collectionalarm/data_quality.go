package collectionalarm

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"time"
)

const (
	frequencyConfirmationIntervals = 3
	numericFlatState               = encodedNumberState + 1
)

type qualitySeries struct {
	valid       bool
	flatValue   flatValue
	flatSinceMS int64
	lastReceipt time.Time
	direction   int
	consecutive int
}

type flatValue struct {
	kind   stateType
	text   string
	number float64
}

func isDataQuality(kind string) bool {
	return kind == KindStale || kind == KindFlat || kind == KindFrequency
}

func (c *candidate) evaluateStale(input observation, sampleTimeMS int64, open bool) {
	if sampleTimeMS <= 0 || !input.present || !goodQuality(input.quality) {
		c.clearPhase()
		return
	}
	newer := !input.repeatedTime && sampleTimeMS > c.lastSampleMS
	if newer {
		c.lastSampleMS = sampleTimeMS
	}
	// A late or deduplicated output can confirm stale data even on the first
	// observation after startup. Only an inserted, newer Sample can recover.
	ageMS := max(int64(0), input.at.UnixMilli()-max(c.lastSampleMS, sampleTimeMS))
	stale := ageMS > input.rule.DelayMS
	reason := "sampleFresh"
	if stale {
		reason = "sampleStale"
	}
	recovering := !stale && (newer || c.phase == StateResolved && sampleTimeMS == c.lastSampleMS && !input.repeatedTime)
	c.setPhase(open, stale, recovering, input.at, reason, float64(ageMS)/1000, true)
}

func (c *candidate) evaluateFlat(input observation, sampleTimeMS int64, open bool) {
	if sampleTimeMS > 0 && sampleTimeMS <= c.lastSampleMS {
		return
	}
	value := input.flatValue()
	if !c.acceptQualitySample(input, sampleTimeMS, value.kind != invalidState) {
		return
	}
	elapsedMS := sampleTimeMS - c.lastSampleMS
	series := &c.qualitySeries
	maxGap := 2*duration(input.rule.ExpectedIntervalMS) + duration(input.rule.GraceMS)
	continuous := series.valid && elapsedMS <= maxGap.Milliseconds() && input.at.Sub(series.lastReceipt) <= maxGap
	same := continuous && series.flatValue.equal(value)
	if !same {
		series.flatSinceMS = sampleTimeMS
	}
	series.flatValue, series.lastReceipt, series.valid = value, input.at, true
	c.lastSampleMS = sampleTimeMS
	flat := same && sampleTimeMS-series.flatSinceMS >= input.rule.DelayMS
	recovering := continuous && !flat && (!same || c.phase == StateResolved)
	reason := "signalChanged"
	if flat {
		reason = "flatSignal"
	}
	c.setPhase(open, flat, recovering, input.at, reason, 0, false)
}

func (c *candidate) evaluateFrequency(input observation, sampleTimeMS int64, open bool) {
	if sampleTimeMS > 0 && sampleTimeMS <= c.lastSampleMS {
		return
	}
	if !c.acceptQualitySample(input, sampleTimeMS, true) {
		return
	}
	elapsedMS := sampleTimeMS - c.lastSampleMS
	c.lastSampleMS = sampleTimeMS
	series := &c.qualitySeries
	if !series.valid {
		series.valid = true
		return
	}
	expected := float64(input.rule.ExpectedIntervalMS)
	deviation := (float64(elapsedMS) - expected) * 100 / expected
	tolerance := *input.rule.FrequencyTolerancePercent
	direction := 0
	switch {
	case deviation > tolerance:
		direction = 1
	case deviation < -tolerance:
		direction = -1
	}
	if direction != series.direction {
		series.direction, series.consecutive = direction, 0
	}
	series.consecutive = min(series.consecutive+1, frequencyConfirmationIntervals)
	confirmed := series.consecutive == frequencyConfirmationIntervals
	reason := "frequencyNormal"
	if direction != 0 {
		reason = "frequencyDeviation"
	}
	c.setPhase(open, confirmed && direction != 0, confirmed && direction == 0, input.at, reason, math.Abs(deviation), true)
}

func (c *candidate) acceptQualitySample(input observation, sampleTimeMS int64, usableValue bool) bool {
	if sampleTimeMS > 0 && input.present && goodQuality(input.quality) && usableValue {
		return true
	}
	c.lastSampleMS = max(c.lastSampleMS, sampleTimeMS)
	c.qualitySeries = qualitySeries{}
	c.clearPhase()
	return false
}

// Project only the bound scalar. Numeric normalization and equality run off the
// commit path, and strings refer to the existing immutable value.
func (input *observation) projectFlatValue(raw any) {
	switch value := raw.(type) {
	case bool:
		input.stateKind = falseState
		if value {
			input.stateKind = trueState
		}
	case string:
		input.stateKind, input.detail = stringState, value
	case json.Number:
		input.stateKind, input.detail = encodedNumberState, string(value)
	case int:
		input.projectFlatInteger(int64(value))
	case int64:
		input.projectFlatInteger(value)
	case uint:
		input.projectFlatUnsigned(uint64(value))
	case uint64:
		input.projectFlatUnsigned(value)
	default:
		if numeric, ok := number(raw); ok {
			input.stateKind, input.value = numericFlatState, numeric
		}
	}
}

func (input *observation) projectFlatInteger(value int64) {
	if value < -maxSafeStateInteger || value > maxSafeStateInteger {
		input.stateKind, input.detail = encodedNumberState, strconv.FormatInt(value, 10)
		return
	}
	input.stateKind, input.value = numericFlatState, float64(value)
}

func (input *observation) projectFlatUnsigned(value uint64) {
	if value > maxSafeStateInteger {
		input.stateKind, input.detail = encodedNumberState, strconv.FormatUint(value, 10)
		return
	}
	input.stateKind, input.value = numericFlatState, float64(value)
}

func (input observation) flatValue() flatValue {
	if input.stateKind == encodedNumberState && (input.detail == "" ||
		(input.detail[0] != '-' && (input.detail[0] < '0' || input.detail[0] > '9')) || !json.Valid([]byte(input.detail))) {
		return flatValue{}
	}
	return flatValue{kind: input.stateKind, text: input.detail, number: input.value}
}

func (a flatValue) equal(b flatValue) bool {
	if a == b {
		return true
	}
	if a.kind != encodedNumberState && b.kind != encodedNumberState {
		return false
	}
	number := func(value flatValue) string {
		switch value.kind {
		case encodedNumberState:
			return value.text
		case numericFlatState:
			return strconv.FormatFloat(value.number, 'g', -1, 64)
		}
		return ""
	}
	left, right := number(a), number(b)
	if left == "" || right == "" {
		return false
	}
	digitsA, exponentA := canonicalDecimal(left)
	digitsB, exponentB := canonicalDecimal(right)
	return digitsA != "" && digitsA == digitsB && exponentA == exponentB
}

// Compare decimal spellings without rounding large integers or constructing
// a big number for an exponent. The input is a validated numeric literal.
func canonicalDecimal(literal string) (string, int64) {
	negative := strings.HasPrefix(literal, "-")
	literal = strings.TrimPrefix(literal, "-")
	var exponent int64
	if index := strings.IndexAny(literal, "eE"); index >= 0 {
		parsed, err := strconv.ParseInt(literal[index+1:], 10, 32)
		if err != nil {
			return "", 0
		}
		exponent, literal = parsed, literal[:index]
	}
	if point := strings.IndexByte(literal, '.'); point >= 0 {
		exponent -= int64(len(literal) - point - 1)
		literal = literal[:point] + literal[point+1:]
	}
	literal = strings.TrimLeft(literal, "0")
	if literal == "" {
		return "0", 0
	}
	digits := strings.TrimRight(literal, "0")
	exponent += int64(len(literal) - len(digits))
	if negative {
		digits = "-" + digits
	}
	return digits, exponent
}
