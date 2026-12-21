package sourcestream

import (
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPointReportPolicyValidation(t *testing.T) {
	var p pointReportPolicy
	require.NoError(t, json.Unmarshal([]byte(`{"mode":"change","deadband":"percent","threshold":3,"low":0,"high":200,"maxSilenceMs":5000}`), &p))
	require.NoError(t, p.validate())
	require.Equal(t, int64(5000), p.MaxSilenceMS)
	require.NoError(t, (pointReportPolicy{Mode: "every"}).validate())
	require.NoError(t, (pointReportPolicy{Mode: "change", Deadband: "absolute"}).validate())
	for _, invalid := range []pointReportPolicy{
		{}, {Mode: "unknown"},
		{Mode: "every", MaxSilenceMS: 1000},
		{Mode: "change", Aggregation: "avg"},
		{Mode: "change", MaxSilenceMS: -1},
		{Mode: "change", MaxSilenceMS: MaxIntervalMs + 1},
		{Mode: "change", Deadband: "relative"},
		{Mode: "change", Threshold: 1},
		{Mode: "change", Deadband: "absolute", Threshold: -1},
		{Mode: "change", Deadband: "absolute", Threshold: math.Inf(1)},
		{Mode: "change", Deadband: "percent", High: p.High},
		{Mode: "change", Deadband: "percent", Low: p.Low, High: p.Low},
		{Mode: "change", Deadband: "percent", Low: p.High, High: p.Low},
		{Mode: "change", Deadband: "percent", Low: p.Low, High: p.High, Threshold: 101},
		{Mode: "window", WindowMS: MinIntervalMs - 1, Aggregation: "count"},
		{Mode: "window", WindowMS: MaxIntervalMs + 1, Aggregation: "avg"},
		{Mode: "window", WindowMS: 1000, Aggregation: "sum"},
		{Mode: "window", WindowMS: 1000, Aggregation: "last", Deadband: "absolute"},
	} {
		require.Error(t, invalid.validate(), "%+v", invalid)
	}
}

func TestPointReportEveryAndExactChanges(t *testing.T) {
	at := time.UnixMilli(1000)
	var state pointReportState
	r := pointReading{Value: true, Quality: "Good", SampleTime: 997}
	every := pointReportPolicy{Mode: "every"}
	require.Len(t, state.observe(every, r, at), 1)
	require.Len(t, state.observe(every, r, at), 1)
	require.Empty(t, state.tick(every, at.Add(time.Hour)))

	change := pointReportPolicy{Mode: "change"}
	state = pointReportState{}
	require.Equal(t, "first", state.observe(change, r, at)[0].Reason)
	for _, value := range []any{true, false, "false", json.Number("9007199254740992"), json.Number("9007199254740993")} {
		r.Value = value
		if value != true {
			require.Equal(t, "change", state.observe(change, r, at)[0].Reason)
		}
		r.SampleTime++
		require.Empty(t, state.observe(change, r, at))
	}
	r.Value = json.Number("9007199254740993.00")
	require.Empty(t, state.observe(change, r, at))
}

func TestPointReportDeadbandUsesLastDeliveredValue(t *testing.T) {
	lo, hi := -1.0, 1.0
	for _, p := range []pointReportPolicy{
		{Mode: "change", Deadband: "absolute", Threshold: 0.1},
		{Mode: "change", Deadband: "percent", Low: &lo, High: &hi, Threshold: 5},
	} {
		var state pointReportState
		at := time.UnixMilli(1000)
		require.Len(t, state.observe(p, pointReading{Value: 0.2}, at), 1)
		require.Empty(t, state.observe(p, pointReading{Value: 0.25}, at))
		require.Empty(t, state.observe(p, pointReading{Value: 0.3}, at))
		newReading := pointReading{Value: 0.31}
		failed := state
		require.Len(t, failed.observe(p, newReading, at), 1)
		require.Len(t, state.observe(p, newReading, at), 1)
		require.Empty(t, state.observe(p, pointReading{Value: 0.21}, at))
		require.Len(t, state.observe(p, pointReading{Value: 0.2}, at), 1)
	}
}

func TestPointReportRefreshPreservesSourceTimeAndResetsBaseline(t *testing.T) {
	p := pointReportPolicy{Mode: "change", Deadband: "absolute", Threshold: 1, MaxSilenceMS: 2000}
	at := time.UnixMilli(3000)
	var s pointReportState
	require.Empty(t, s.tick(p, at))
	s.observe(p, pointReading{Value: 10, SampleTime: 2980}, at)
	require.Empty(t, s.observe(p, pointReading{Value: 11, SampleTime: 3400}, at.Add(time.Second)))
	require.Empty(t, s.tick(p, at.Add(1999*time.Millisecond)))
	refresh := pointReading{Value: 11, SampleTime: 3400, Reason: "refresh"}
	require.Equal(t, []pointReading{refresh}, s.tick(p, at.Add(2*time.Second)))
	require.Equal(t, []pointReading{refresh}, s.tick(p, at.Add(4*time.Second)))
	require.Empty(t, s.observe(p, pointReading{Value: 12, SampleTime: 7550}, at.Add(5*time.Second)))
}

func TestPointReportQualityBypassesDeadbandAndWindow(t *testing.T) {
	for _, p := range []pointReportPolicy{
		{Mode: "change", Deadband: "absolute", Threshold: 1000},
		{Mode: "window", WindowMS: 1000, Aggregation: "avg"},
	} {
		at := time.UnixMilli(2100)
		var s pointReportState
		good := pointReading{Value: 1, Quality: "Good"}
		s.observe(p, good, at)
		bad := pointReading{Quality: "BadCommunicationError"}
		require.Equal(t, "quality", s.observe(p, bad, at)[0].Reason)
		require.Empty(t, s.observe(p, bad, at))
		require.Equal(t, "quality", s.observe(p, pointReading{Quality: "Uncertain"}, at)[0].Reason)
		require.Equal(t, "quality", s.observe(p, good, at)[0].Reason)
		if p.Mode == "window" {
			result := s.tick(p, time.UnixMilli(3000))
			require.Len(t, result, 1)
			require.Equal(t, int64(2), result[0].ValidCount)
			require.Equal(t, int64(3), result[0].BadCount)
			require.Equal(t, json.Number("1"), result[0].Value)
		}
	}
}

func TestPointReportWindowAlignmentAndRetry(t *testing.T) {
	for aggregation, want := range map[string]any{
		"last": 2, "avg": json.Number("3.5"), "min": json.Number("2"), "max": json.Number("5"), "count": int64(2),
	} {
		t.Run(aggregation, func(t *testing.T) {
			p := pointReportPolicy{Mode: "window", WindowMS: 5000, Aggregation: aggregation}
			require.NoError(t, p.validate())
			var s pointReportState
			require.Empty(t, s.observe(p, pointReading{Value: 5, SampleTime: 6000}, time.UnixMilli(6750)))
			failed := s
			require.Empty(t, failed.observe(p, pointReading{Value: -100}, time.UnixMilli(8500)))
			require.Empty(t, s.observe(p, pointReading{Value: 2, SampleTime: 9997}, time.UnixMilli(9999)))
			next := pointReading{Value: 6, SampleTime: 9999}
			w := s.observe(p, next, time.UnixMilli(10000))
			require.Equal(t, []pointReading{{Value: want, SampleTime: 9997, Reason: "window",
				WindowStart: 5000, WindowEnd: 10000, ValidCount: 2}}, w)
			require.Empty(t, s.tick(p, time.UnixMilli(14999)))
			// Delayed timers emit the populated bucket once. No empty catch-up buckets.
			w = s.tick(p, time.UnixMilli(25000))
			require.Len(t, w, 1)
			require.Equal(t, int64(15000), w[0].WindowEnd)
			require.Equal(t, int64(1), w[0].ValidCount)
			require.Empty(t, s.tick(p, time.UnixMilli(35000)))
		})
	}
}

func TestPointReportWindowDoesNotFabricateValidSamples(t *testing.T) {
	p := pointReportPolicy{Mode: "window", WindowMS: 1000, Aggregation: "max"}
	var s pointReportState
	r := pointReading{Quality: "Bad"}
	require.Len(t, s.observe(p, r, time.UnixMilli(1000)), 1)
	require.Empty(t, s.tick(p, time.UnixMilli(2000)))
	s = pointReportState{}
	require.Empty(t, s.observe(p, pointReading{Value: "12"}, time.UnixMilli(2100)))
	require.Empty(t, s.tick(p, time.UnixMilli(3000)))
}

func TestPointReportWindowCannotRevertBadQuality(t *testing.T) {
	p := pointReportPolicy{Mode: "window", WindowMS: 1000, Aggregation: "avg"}
	var s pointReportState
	good := pointReading{Value: 21, Quality: "Good"}
	require.Empty(t, s.observe(p, good, time.UnixMilli(1010)))
	lost := s.observe(p, pointReading{Quality: "BadNoData"}, time.UnixMilli(1700))
	require.Len(t, lost, 1)
	require.False(t, lost[0].good())
	// No timer ran before the first event of the new window.
	recovery := s.observe(p, good, time.UnixMilli(2150))
	require.Len(t, recovery, 1)
	require.Equal(t, "quality", recovery[0].Reason)
	require.Len(t, s.tick(p, time.UnixMilli(3000)), 1)
}
