package collectionalarm

import (
	"encoding/json"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// 覆盖状态值的精确类型、配置与事件回放、变化率的采样时间、显式恢复，
// 以及质量、时间倒序、观测丢失和版本换绑造成的连续性中断。

func TestDecodeStateValue_ExactSafeScalar(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want any
	}{
		{"false", false}, {"true", true}, {"0", int64(0)}, {"3.0e1", int64(30)},
		{"-9007199254740991", int64(-9007199254740991)}, {`"true"`, "true"}, {`""`, ""},
		{`" 泵状态 "`, " 泵状态 "}, {`"` + strings.Repeat("🟢", 128) + `"`, strings.Repeat("🟢", 128)},
	} {
		got, err := DecodeStateValue(json.RawMessage(tc.raw))
		require.NoError(t, err, tc.raw)
		require.Equal(t, tc.want, got)
	}
	for _, raw := range []string{"", "null", "{}", "[]", "2.5", "01", "9007199254740992", "9007199254740991.1",
		"-9007199254740992", "1e999999999", `"` + strings.Repeat("🟢", 129) + `"`} {
		_, err := DecodeStateValue(json.RawMessage(raw))
		require.ErrorIs(t, err, ErrInvalid, raw)
	}
}

func TestStateAndRateRuleValidate_OptionalOnlyWhenDisabled(t *testing.T) {
	for _, kind := range []string{KindState, KindRate} {
		rule := dataRule(kind, kind, "value")
		require.ErrorIs(t, rule.Validate(), ErrInvalid)
		rule.Enabled = false
		require.NoError(t, rule.Validate())
		rule.Binding.Field = ""
		require.ErrorIs(t, rule.Validate(), ErrInvalid)
	}
	rule := dataRule("rate", KindRate, "value")
	for _, limit := range []float64{0, -1, math.Inf(1), math.NaN()} {
		rule.RateLimit = value(limit)
		require.ErrorIs(t, rule.Validate(), ErrInvalid)
	}
	rule.RateLimit, rule.StateValue = value(0.5), json.RawMessage(`"ignored"`)
	require.ErrorIs(t, rule.Validate(), ErrInvalid)
	rule.StateValue = nil
	require.NoError(t, rule.Validate())
}

func TestStateAlarm_TypedSamplesDebounceAndRecovery(t *testing.T) {
	service, err := OpenWithEventDirectory(filepath.Join(t.TempDir(), "rules"), "")
	require.NoError(t, err)
	rule := dataRule("state", KindState, "status")
	rule.StateValue, rule.DelayMS, rule.RecoveryMS = json.RawMessage("false"), 100, 100
	rule.Binding.SourceID, rule.Binding.ResourceRef = 5, "mqtt:state"
	_, err = service.Put(rule, 0)
	require.NoError(t, err)
	binding := rule.Binding
	binding.VersionID = 11
	service.SetActiveStreams([]Binding{binding})
	base := time.Now().Add(time.Second)
	service.ObserveRuntime(KindSourceWatch, Binding{SourceID: binding.SourceID}, false, "", "", base)
	drain(service, base)
	sample := func(offset time.Duration, raw any, quality string) {
		at := base.Add(offset)
		service.ObserveSample(binding, map[string]any{"status": raw}, quality, at)
		drain(service, at)
	}
	sample(10*time.Millisecond, "false", "Good")
	sample(20*time.Millisecond, 0, "Good")
	sample(30*time.Millisecond, false, "Bad")
	drain(service, base.Add(time.Second))
	require.Empty(t, service.Pending(10))
	sample(200*time.Millisecond, false, "Good")
	drain(service, base.Add(time.Second))
	require.Empty(t, service.Pending(10), "a silent subscription cannot confirm the hold")
	sample(310*time.Millisecond, false, "Good")
	events := service.Pending(10)
	require.Len(t, events, 1)
	require.Equal(t, StateOpen, events[0].State)
	require.Equal(t, "stateMatched", events[0].Reason)
	require.JSONEq(t, "false", string(events[0].ObservedState))
	require.Nil(t, events[0].Value)
	sample(320*time.Millisecond, true, "Good")
	sample(380*time.Millisecond, nil, "Good")
	sample(430*time.Millisecond, "normal", "Bad")
	sample(525*time.Millisecond, "normal", "Good")
	require.Len(t, service.Pending(10), 1)
	sample(630*time.Millisecond, "normal", "Good")
	events = service.Pending(10)
	require.Len(t, events, 2)
	require.Equal(t, events[0].InstanceID, events[1].InstanceID)
	require.Equal(t, StateResolved, events[1].State)
	require.Equal(t, "stateChanged", events[1].Reason)
	require.JSONEq(t, `"normal"`, string(events[1].ObservedState))
}

func TestStateAlarm_CanonicalRuleReplayAndImmutableEvent(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "alarms")
	service, err := Open(directory)
	require.NoError(t, err)
	rule := dataRule("state", KindState, "mode")
	rule.StateValue = json.RawMessage(`"\u6f0f"`)
	saved, err := service.Put(rule, 0)
	require.NoError(t, err)
	rule.StateValue = json.RawMessage(`"漏"`)
	replay, err := service.Put(rule, 0)
	require.NoError(t, err)
	require.Equal(t, saved, replay)
	replay.StateValue[1] = 'x'
	at := time.Now()
	service.ObserveSample(rule.Binding, map[string]any{"mode": "漏"}, "Good", at)
	drain(service, at)
	events := service.Pending(10)
	require.Len(t, events, 1)
	require.JSONEq(t, `"漏"`, string(events[0].ObservedState))
	events[0].ObservedState[1] = 'x'
	events[0].Rule.StateValue[1] = 'x'
	require.JSONEq(t, `"漏"`, string(service.Pending(10)[0].ObservedState))

	reopened, err := Open(directory)
	require.NoError(t, err)
	before := reopened.Pending(10)
	require.Len(t, before, 1)
	require.JSONEq(t, `"漏"`, string(before[0].ObservedState))
	require.JSONEq(t, `"漏"`, string(before[0].Rule.StateValue))
	rule.StateValue = json.RawMessage("true")
	_, err = reopened.Put(rule, saved.Revision)
	require.NoError(t, err)
	after := reopened.Pending(10)
	require.Len(t, after, 2)
	require.Equal(t, before[0].InstanceID, after[1].InstanceID)
	require.Equal(t, "ruleChanged", after[1].Reason)
	require.GreaterOrEqual(t, after[1].OccurredAt, before[0].OccurredAt)
	require.Empty(t, after[1].ObservedState)
}

func TestStateAlarm_SharesReceiptTimeAndIgnoresReplayedState(t *testing.T) {
	service, err := OpenWithEventDirectory(filepath.Join(t.TempDir(), "rules"), "")
	require.NoError(t, err)
	rule := dataRule("state", KindState, "status")
	rule.StateValue = json.RawMessage("false")
	_, err = service.Put(rule, 0)
	require.NoError(t, err)
	base := time.Now().Add(time.Second)
	timed := func(raw bool, at time.Time, sampleTimeMS int64) {
		service.ObserveTimedSample(rule.Binding, map[string]any{"status": raw}, "Good", at, sampleTimeMS)
	}
	timed(false, base, 1000)
	timed(true, base, 1001)
	drain(service, base)
	events := service.Pending(10)
	require.Len(t, events, 2)
	require.Equal(t, StateOpen, events[0].State)
	require.Equal(t, StateResolved, events[1].State)
	require.Equal(t, events[0].InstanceID, events[1].InstanceID)
	require.JSONEq(t, "true", string(events[1].ObservedState))

	timed(false, base.Add(time.Millisecond), 1001)
	timed(false, base.Add(2*time.Millisecond), 1000)
	drain(service, base.Add(2*time.Millisecond))
	require.Len(t, service.Pending(10), 2)

	at := base.Add(3 * time.Millisecond)
	service.ObserveSample(rule.Binding, map[string]any{"status": false}, "Good", at)
	drain(service, at)
	events = service.Pending(10)
	require.Len(t, events, 3)
	require.Equal(t, StateOpen, events[2].State)
}

func TestStateAlarm_EncodedNumberUsesExactIntegerOnWorker(t *testing.T) {
	service, err := OpenWithEventDirectory(filepath.Join(t.TempDir(), "rules"), "")
	require.NoError(t, err)
	rule := dataRule("state", KindState, "mode")
	rule.StateValue = json.RawMessage("9007199254740991")
	_, err = service.Put(rule, 0)
	require.NoError(t, err)
	base := time.Now().Add(time.Second)
	for i, number := range []json.Number{"9007199254740991.1", "9.007199254740991e15"} {
		at := base.Add(time.Duration(i) * time.Millisecond)
		service.ObserveSample(rule.Binding, map[string]any{"mode": number}, "Good", at)
		batch := <-service.queue
		require.Equal(t, encodedNumberState, batch.items[0].stateKind)
		require.Equal(t, string(number), batch.items[0].detail)
		service.evaluate(batch, at)
		require.Len(t, service.Pending(10), i)
	}
	require.Equal(t, "9007199254740991", string(service.Pending(10)[0].ObservedState))
}

func TestRateAlarm_UsesCommittedTimeAndRejectsReplay(t *testing.T) {
	service, err := OpenWithEventDirectory(filepath.Join(t.TempDir(), "rules"), "")
	require.NoError(t, err)
	rule := dataRule("rate", KindRate, "value")
	rule.RateLimit, rule.RecoveryMS = value(8), 20
	_, err = service.Put(rule, 0)
	require.NoError(t, err)
	base := time.Now().Add(time.Second)
	sample := func(reading float64, quality string, offset time.Duration, sampleTimeMS int64) {
		at := base.Add(offset)
		service.ObserveTimedSample(rule.Binding, map[string]any{"value": reading}, quality, at, sampleTimeMS)
		drain(service, at)
	}
	service.ObserveSample(rule.Binding, map[string]any{"value": -900.0}, "Good", base)
	drain(service, base)
	sample(100, "Good", time.Millisecond, 1000)
	sample(100000, "Good", time.Millisecond, 1000)
	sample(100000, "Good", 2*time.Millisecond, 990)
	require.Empty(t, service.Pending(10))
	sample(90, "Good", time.Millisecond, 2000)
	events := service.Pending(10)
	require.Len(t, events, 1)
	require.Equal(t, StateOpen, events[0].State)
	require.Equal(t, "rateExceeded", events[0].Reason)
	require.Equal(t, 10.0, *events[0].Value)
	require.Empty(t, events[0].ObservedState)

	sample(83, "Good", 10*time.Millisecond, 3000)
	sample(82, "Bad", 15*time.Millisecond, 4000)
	sample(200, "Good", 25*time.Millisecond, 5000)
	sample(192, "Good", 40*time.Millisecond, 6000)
	drain(service, base.Add(time.Second))
	require.Len(t, service.Pending(10), 1)
	sample(185, "Good", 61*time.Millisecond, 7000)
	events = service.Pending(10)
	require.Len(t, events, 2)
	require.Equal(t, events[0].InstanceID, events[1].InstanceID)
	require.Equal(t, StateResolved, events[1].State)
	require.Equal(t, "rateNormal", events[1].Reason)
	require.Equal(t, 7.0, *events[1].Value)
}

func TestRateAlarm_ContinuityResetsAtGaps(t *testing.T) {
	for _, gap := range []string{"queue", "active version", "sample time", "invalid quality", "unknown sample time"} {
		t.Run(gap, func(t *testing.T) {
			service, err := OpenWithEventDirectory(filepath.Join(t.TempDir(), "rules"), "")
			require.NoError(t, err)
			rule := dataRule("rate", KindRate, "value")
			rule.RateLimit, rule.ExpectedIntervalMS = value(2), 1200
			_, err = service.Put(rule, 0)
			require.NoError(t, err)
			binding := rule.Binding
			binding.VersionID = 1
			service.SetActiveStreams([]Binding{binding})
			base := time.Now().Add(time.Second)
			sample := func(reading float64, quality string, offset time.Duration, sampleTimeMS int64) {
				at := base.Add(offset)
				service.ObserveTimedSample(binding, map[string]any{"value": reading}, quality, at, sampleTimeMS)
				drain(service, at)
			}
			sample(0, "Good", 0, 1000)
			nextTime := int64(2000)
			switch gap {
			case "queue":
				service.ReportGap()
			case "active version":
				binding.VersionID++
				service.SetActiveStreams([]Binding{binding})
			case "sample time":
				nextTime = 3000
			case "invalid quality":
				sample(20, "Uncertain", time.Millisecond, 1500)
			case "unknown sample time":
				sample(20, "Good", time.Millisecond, 0)
			}
			sample(20, "Good", 2*time.Millisecond, nextTime)
			require.Empty(t, service.Pending(10))
			sample(30, "Good", 3*time.Millisecond, nextTime+1000)
			events := service.Pending(10)
			require.Len(t, events, 1)
			require.Equal(t, 10.0, *events[0].Value)
		})
	}
}
