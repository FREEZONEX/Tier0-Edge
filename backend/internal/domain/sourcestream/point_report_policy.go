package sourcestream

import (
	"encoding/json"
	"math"
	"math/big"
	"strconv"
	"strings"
	"time"

	"backend/internal/domain/document/num"
)

type pointReportPolicy struct {
	Mode         string   `json:"mode"`
	Deadband     string   `json:"deadband,omitempty"`
	Threshold    float64  `json:"threshold,omitempty"`
	Low          *float64 `json:"low,omitempty"`
	High         *float64 `json:"high,omitempty"`
	MaxSilenceMS int64    `json:"maxSilenceMs,omitempty"`
	WindowMS     int64    `json:"windowMs,omitempty"`
	Aggregation  string   `json:"aggregation,omitempty"`
}

func (p pointReportPolicy) validate() error {
	if p.Mode != "change" && (p.Deadband != "" || p.Threshold != 0 || p.Low != nil || p.High != nil || p.MaxSilenceMS != 0) {
		return invalid("extensions.pointOutput.policy", "unsupportedField")
	}
	if p.Mode != "window" && (p.WindowMS != 0 || p.Aggregation != "") {
		return invalid("extensions.pointOutput.policy", "unsupportedField")
	}
	switch p.Mode {
	case "every":
		return nil
	case "change":
		if p.MaxSilenceMS != 0 && (p.MaxSilenceMS < MinIntervalMs || p.MaxSilenceMS > MaxIntervalMs) {
			return invalid("extensions.pointOutput.policy.maxSilenceMs", "outOfRange")
		}
		if p.Threshold < 0 || math.IsInf(p.Threshold, 0) || math.IsNaN(p.Threshold) {
			return invalid("extensions.pointOutput.policy.threshold", "outOfRange")
		}
		switch p.Deadband {
		case "", "absolute":
			if p.Low != nil || p.High != nil || (p.Deadband == "" && p.Threshold != 0) {
				return invalid("extensions.pointOutput.policy.deadband", "unsupportedField")
			}
		case "percent":
			if p.Threshold > 100 {
				return invalid("extensions.pointOutput.policy.threshold", "outOfRange")
			}
			if p.Low == nil || p.High == nil || !(*p.Low < *p.High) || math.IsInf(*p.Low, 0) || math.IsInf(*p.High, 0) {
				return invalid("extensions.pointOutput.policy.deadband", "outOfRange")
			}
		default:
			return invalid("extensions.pointOutput.policy.deadband", "unsupported")
		}
	case "window":
		if p.WindowMS < MinIntervalMs || p.WindowMS > MaxIntervalMs {
			return invalid("extensions.pointOutput.policy.windowMs", "outOfRange")
		}
		switch p.Aggregation {
		case "last", "avg", "min", "max", "count":
		default:
			return invalid("extensions.pointOutput.policy.aggregation", "unsupported")
		}
	default:
		return invalid("extensions.pointOutput.policy.mode", "unsupported")
	}
	return nil
}

type pointReading struct {
	resource               string
	fields                 map[string]any
	Value                  any
	Quality                string
	SampleTime             int64
	Reason                 string
	WindowStart, WindowEnd int64
	ValidCount, BadCount   int64
}

func (r pointReading) good() bool {
	return r.Quality == "" || len(r.Quality) >= 4 && strings.EqualFold(r.Quality[:4], "good")
}

// State is scoped to one watch attempt. Publication failure discards it.
// Readings are immutable. Never mutate a *big.Rat shared with the prior state.
type pointReportState struct {
	seen       bool
	latest     pointReading
	reported   any
	reportedAt time.Time
	window     pointReportWindow
}

type pointReportWindow struct {
	last            pointReading
	end, valid, bad int64
	number          *big.Rat
}

func (s *pointReportState) observe(p pointReportPolicy, r pointReading, now time.Time) []pointReading {
	first := !s.seen
	qualityChanged := !first && !strings.EqualFold(s.latest.Quality, r.Quality)
	// Close the previous window against its own final quality. A later
	// recovery belongs to the next window and cannot validate old data.
	var out []pointReading
	if p.Mode == "window" {
		out = s.tick(p, now)
	}
	s.seen, s.latest = true, r
	switch p.Mode {
	case "change":
		switch {
		case first:
			r.Reason = "first"
		case qualityChanged:
			r.Reason = "quality"
		case r.good() && p.changed(s.reported, r.Value):
			r.Reason = "change"
		default:
			return s.tick(p, now)
		}
		s.reported, s.reportedAt = r.Value, now
	case "window":
		s.window.add(p, r, now.UnixMilli())
		if qualityChanged || first && !r.good() {
			r.Reason = "quality"
			out = append(out, r)
		}
		return out
	default:
		r.Reason = "every"
	}
	return []pointReading{r}
}

func (s *pointReportState) tick(p pointReportPolicy, now time.Time) []pointReading {
	switch p.Mode {
	case "change":
		if s.seen && p.MaxSilenceMS > 0 && now.Sub(s.reportedAt).Milliseconds() >= p.MaxSilenceMS {
			r := s.latest
			r.Reason = "refresh"
			s.reported, s.reportedAt = r.Value, now
			return []pointReading{r}
		}
	case "window":
		if w := s.window; w.end != 0 && now.UnixMilli() >= w.end {
			s.window = pointReportWindow{}
			if w.valid > 0 && s.latest.good() {
				return []pointReading{w.result(p)}
			}
		}
	}
	return nil
}

// Compare decimal values as supplied by the protocol, including integers above
// 2^53. For native floats use their JSON spelling, not their binary fraction.
func pointNumber(v any) (*big.Rat, bool) {
	switch n := v.(type) {
	case float64:
		v = json.Number(strconv.FormatFloat(n, 'g', -1, 64))
	case float32:
		v = json.Number(strconv.FormatFloat(float64(n), 'g', -1, 32))
	case int8, int16, uint, uint8, uint16, uint32:
		raw, _ := json.Marshal(n)
		v = json.Number(raw)
	}
	return num.Rat(v)
}

func (p pointReportPolicy) changed(previous, current any) bool {
	a, ok := pointNumber(previous)
	if !ok {
		return !num.Equal(previous, current)
	}
	b, ok := pointNumber(current)
	if !ok {
		return true
	}
	if p.Threshold == 0 {
		return a.Cmp(b) != 0
	}
	delta := new(big.Rat).Sub(a, b)
	limit, _ := pointNumber(p.Threshold)
	if p.Deadband == "percent" {
		low, _ := pointNumber(*p.Low)
		high, _ := pointNumber(*p.High)
		limit.Mul(limit, high.Sub(high, low))
		limit.Quo(limit, big.NewRat(100, 1))
	}
	return delta.Abs(delta).Cmp(limit) > 0
}

func (w *pointReportWindow) add(p pointReportPolicy, r pointReading, at int64) {
	if w.end == 0 {
		// Epoch-aligned half-open intervals are independent of the host zone.
		w.end = at - at%p.WindowMS + p.WindowMS
	}
	if !r.good() {
		w.bad++
		return
	}
	switch p.Aggregation {
	case "avg", "min", "max":
		n, ok := pointNumber(r.Value)
		if !ok {
			w.bad++
			return
		}
		if w.number == nil {
			w.number = n
		} else if p.Aggregation == "avg" {
			w.number = n.Add(w.number, n)
		} else if p.Aggregation == "min" && n.Cmp(w.number) < 0 || p.Aggregation == "max" && n.Cmp(w.number) > 0 {
			w.number = n
		}
	}
	w.valid++
	w.last = r
}

func (w pointReportWindow) result(p pointReportPolicy) pointReading {
	r := w.last
	r.Reason = "window"
	r.WindowStart, r.WindowEnd = w.end-p.WindowMS, w.end
	r.ValidCount, r.BadCount = w.valid, w.bad
	switch p.Aggregation {
	case "avg":
		r.Value = num.Format(new(big.Rat).Quo(w.number, big.NewRat(w.valid, 1)))
	case "min", "max":
		r.Value = num.Format(w.number)
	case "count":
		r.Value = w.valid
	}
	return r
}
