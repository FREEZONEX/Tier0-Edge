package collectionalarm

import (
	"encoding/json"
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// 覆盖陈旧样本的来源及恢复边界、恒定值的精确相等与连续性，以及采样间隔的双向偏差。

func TestDataQualityRule_RequiresBoundFieldAndOperands(t *testing.T) {
	stale := dataRule("stale", KindStale, "value")
	require.ErrorIs(t, stale.Validate(), ErrInvalid)
	stale.DelayMS = 4000
	require.NoError(t, stale.Validate())
	stale.Binding.Field = ""
	require.ErrorIs(t, stale.Validate(), ErrInvalid)

	flat := dataRule("flat", KindFlat, "value")
	flat.DelayMS = 4000
	require.NoError(t, flat.ValidateDraft())
	require.ErrorIs(t, flat.Validate(), ErrInvalid)
	flat.ExpectedIntervalMS = 1000
	require.NoError(t, flat.Validate())

	frequency := dataRule("frequency", KindFrequency, "value")
	frequency.ExpectedIntervalMS = 1000
	require.ErrorIs(t, frequency.Validate(), ErrInvalid)
	for _, tolerance := range []float64{-1, 101, math.Inf(1), math.NaN()} {
		frequency.FrequencyTolerancePercent = value(tolerance)
		require.ErrorIs(t, frequency.Validate(), ErrInvalid)
	}
	frequency.FrequencyTolerancePercent = value(0)
	require.NoError(t, frequency.Validate())
	frequency.ExpectedIntervalMS = 0
	require.NoError(t, frequency.ValidateDraft())
	require.ErrorIs(t, frequency.Validate(), ErrInvalid)
	frequency.Enabled, frequency.FrequencyTolerancePercent = false, nil
	require.NoError(t, frequency.Validate())
	flat.FrequencyTolerancePercent = value(50)
	require.ErrorIs(t, flat.Validate(), ErrInvalid)
}

func TestStaleAlarm_UsesNewestCommittedTimeAndOnlyOwnedRepeats(t *testing.T) {
	service, err := OpenWithEventDirectory(filepath.Join(t.TempDir(), "rules"), "")
	require.NoError(t, err)
	rule := dataRule("stale", KindStale, "value")
	rule.DelayMS = 2000
	_, err = service.Put(rule, 0)
	require.NoError(t, err)
	other := dataRule("frequency", KindFrequency, "value")
	other.ExpectedIntervalMS, other.FrequencyTolerancePercent = 1000, value(0)
	_, err = service.Put(other, 0)
	require.NoError(t, err)
	require.True(t, service.WatchesStaleSample(rule.Binding))
	unwatched := rule.Binding
	unwatched.RecordID = "other-record"
	require.False(t, service.WatchesStaleSample(unwatched))

	base := time.Now().Add(time.Second).Truncate(time.Millisecond)
	baseMS := base.UnixMilli()
	fields := map[string]any{"value": 42}
	service.ObserveRepeatedSampleTime(rule.Binding, fields, "Good", base, baseMS-250)
	duplicate := <-service.queue
	require.Len(t, duplicate.items, 1, "a reused timestamp is evidence only for stale rules")
	service.evaluate(duplicate, base)
	require.Empty(t, service.Pending(10), "a fresh timestamp is within its age limit")

	service.ObserveTimedSample(rule.Binding, fields, "Good", base, baseMS-250)
	service.ObserveTimedSample(rule.Binding, fields, "Good", base.Add(time.Millisecond), baseMS-6000)
	drain(service, base.Add(time.Second))
	require.Empty(t, service.Pending(10), "a late older sample cannot replace a fresh reading")
	service.ObserveRepeatedSampleTime(rule.Binding, fields, "Good", base.Add(time.Second), baseMS-6000)
	drain(service, base.Add(3*time.Second))
	require.Empty(t, service.Pending(10), "an older repeated output cannot trump a fresh reading")
	drain(service, base.Add(5*time.Second))
	require.Empty(t, service.Pending(10), "silence is measured by the missing rule")

	at := base.Add(5 * time.Second)
	service.ObserveRepeatedSampleTime(rule.Binding, fields, "Good", at, baseMS-250)
	drain(service, at)
	events := service.Pending(10)
	require.Len(t, events, 1)
	require.Equal(t, "sampleStale", events[0].Reason)
	require.Equal(t, 5.25, *events[0].Value)

	at = base.Add(6 * time.Second)
	service.ObserveTimedSample(rule.Binding, fields, "Bad", at, at.UnixMilli())
	drain(service, at)
	require.Len(t, service.Pending(10), 1)
	at = base.Add(6500 * time.Millisecond)
	service.ObserveTimedSample(rule.Binding, fields, "Good", at, at.Add(time.Hour).UnixMilli())
	drain(service, at)
	require.Len(t, service.Pending(10), 1, "future Sample times cannot recover the alarm")
	at = base.Add(7 * time.Second)
	service.ObserveTimedSample(rule.Binding, fields, "Good", at, at.UnixMilli()-100)
	drain(service, at)
	events = service.Pending(10)
	require.Len(t, events, 2)
	require.Equal(t, events[0].InstanceID, events[1].InstanceID)
	require.Equal(t, "sampleFresh", events[1].Reason)
	require.Equal(t, 0.1, *events[1].Value)

	service.ReportGap()
	at = base.Add(8 * time.Second)
	service.ObserveRepeatedSampleTime(rule.Binding, fields, "Good", at, baseMS-250)
	drain(service, at)
	require.Len(t, service.Pending(10), 3, "a stale repeated output is evidence even after runtime state was reset")
}

func TestFlatAlarm_ExactValueAndContinuousSampling(t *testing.T) {
	service, err := OpenWithEventDirectory(filepath.Join(t.TempDir(), "rules"), "")
	require.NoError(t, err)
	rule := dataRule("flat", KindFlat, "value")
	rule.DelayMS, rule.ExpectedIntervalMS = 2000, 1000
	_, err = service.Put(rule, 0)
	require.NoError(t, err)
	base := time.Now().Add(time.Second).Truncate(time.Millisecond)
	sample := func(value any, quality string, seconds int) {
		at := base.Add(time.Duration(seconds) * time.Second)
		service.ObserveTimedSample(rule.Binding, map[string]any{"value": value}, quality, at, at.UnixMilli())
		drain(service, at)
	}
	sample(json.Number("9007199254740992"), "Good", 0)
	sample(json.Number("9007199254740993"), "Good", 1)
	sample(json.Number("9007199254740993"), "Good", 2)
	require.Empty(t, service.Pending(10), "distinct decimals must not round to the same value")
	sample(json.Number("9007199254740993"), "Bad", 3)
	sample(json.Number("9007199254740993"), "Good", 4)
	sample(json.Number("9007199254740993"), "Good", 5)
	require.Empty(t, service.Pending(10), "bad quality breaks the hold")
	sample(int64(9007199254740993), "Good", 9)
	sample(json.Number("9007199254740993.0"), "Good", 10)
	require.Empty(t, service.Pending(10), "a gap cannot contribute to the hold")
	sample(json.Number("9.007199254740993e15"), "Good", 11)
	events := service.Pending(10)
	require.Len(t, events, 1)
	require.Equal(t, "flatSignal", events[0].Reason)
	sample(json.Number("9007199254740992"), "Good", 12)
	events = service.Pending(10)
	require.Len(t, events, 2)
	require.Equal(t, events[0].InstanceID, events[1].InstanceID)
	require.Equal(t, "signalChanged", events[1].Reason)
}

func TestFrequencyAlarm_UsesThreeIntervalsAndRecovers(t *testing.T) {
	service, err := OpenWithEventDirectory(filepath.Join(t.TempDir(), "rules"), "")
	require.NoError(t, err)
	rule := dataRule("frequency", KindFrequency, "value")
	rule.ExpectedIntervalMS, rule.FrequencyTolerancePercent = 1000, value(20)
	saved, err := service.Put(rule, 0)
	require.NoError(t, err)
	*rule.FrequencyTolerancePercent = 0
	require.Equal(t, 20.0, *saved.FrequencyTolerancePercent, "the configured percentage is copied")

	base := time.Now().Add(time.Second).Truncate(time.Millisecond)
	receipt, sampleMS := base, base.UnixMilli()
	sample := func(interval int64, quality string) {
		sampleMS += interval
		service.ObserveTimedSample(rule.Binding, map[string]any{"value": true}, quality, receipt, sampleMS)
		drain(service, receipt)
		receipt = receipt.Add(time.Millisecond)
	}
	sample(0, "Good")
	sample(1400, "Good")
	sample(600, "Good")
	sample(1400, "Good")
	sample(0, "Good")
	sample(1400, "Good")
	require.Empty(t, service.Pending(10), "direction changes and repeated timestamps cannot build the window")
	sample(1400, "Bad")
	sample(1400, "Good")
	sample(1400, "Good")
	sample(1400, "Good")
	require.Empty(t, service.Pending(10), "a bad sample breaks interval continuity")
	sample(1400, "Good")
	events := service.Pending(10)
	require.Len(t, events, 1)
	require.Equal(t, "frequencyDeviation", events[0].Reason)
	require.Equal(t, 40.0, *events[0].Value)
	sample(1200, "Good")
	sample(1000, "Good")
	require.Len(t, service.Pending(10), 1)
	sample(800, "Good")
	events = service.Pending(10)
	require.Len(t, events, 2)
	require.Equal(t, events[0].InstanceID, events[1].InstanceID)
	require.Equal(t, "frequencyNormal", events[1].Reason)
	for range 3 {
		sample(700, "Good")
	}
	events = service.Pending(10)
	require.Len(t, events, 3)
	require.Equal(t, "frequencyDeviation", events[2].Reason)
	require.Equal(t, 30.0, *events[2].Value)
}
