package collectionalarm

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// 覆盖按字段独立的触发与回差恢复、管理修订、目标切换、内存与磁盘的不同恢复语义、
// 过载与丢失观测后重新计时、以及现有运行信号的连续失败与去重。

func value(v float64) *float64 { return &v }

func TestPendingForLegacyCenterRetainsNewKindsAndSkipsToCompatibleEvents(t *testing.T) {
	const target = "center:edge"
	events := []Event{
		{ID: "new", Target: target, Rule: Rule{Kind: KindFrequency}},
		{ID: "other-edge", Target: "center:other", Rule: Rule{Kind: KindThreshold}},
		{ID: "old", Target: target, Rule: Rule{Kind: KindMissing}},
	}
	service := &Service{durable: localState{Pending: events}}
	require.Equal(t, events[:1], service.PendingFor(target, 1))
	require.Equal(t, events[2:], service.PendingForLegacyCenter(target, 1))
	require.Equal(t, events, service.Pending(3), "new events wait for a compatible Center")
}

func dataRule(id, kind, field string) Rule {
	return Rule{
		ID: id, Kind: kind, Enabled: true, Severity: SeverityWarning,
		Binding: Binding{StreamID: 7, EntryID: "collect", CollectionID: "samples", RecordID: "point", Field: field},
	}
}

func drain(service *Service, now time.Time) {
	for {
		select {
		case batch := <-service.queue:
			service.evaluate(batch, now)
		default:
			service.evaluate(observationBatch{}, now)
			return
		}
	}
}

func TestPutKeepsExistingRuleOwner(t *testing.T) {
	service, err := OpenWithEventDirectory(filepath.Join(t.TempDir(), "rules"), "")
	require.NoError(t, err)
	rule := dataRule("point", KindQuality, "value")
	rule, err = service.Put(rule, 0)
	require.NoError(t, err)
	moved := rule
	moved.Enabled = false
	moved.Binding.StreamID++
	_, err = service.Put(moved, rule.Revision)
	require.ErrorIs(t, err, ErrConflict)
	otherKind := rule
	otherKind.Kind = KindSourceWatch
	otherKind.Binding = Binding{SourceID: rule.Binding.StreamID}
	_, err = service.Put(otherKind, rule.Revision)
	require.ErrorIs(t, err, ErrConflict)
	saved, exists := service.Rule(rule.ID)
	require.True(t, exists)
	require.Equal(t, rule, saved)
}

func TestThreshold_IndependentFieldsAndAdministrativeClosure(t *testing.T) {
	service, err := OpenWithEventDirectory(filepath.Join(t.TempDir(), "rules"), "")
	require.NoError(t, err)
	temperature := dataRule("temperature", KindThreshold, "temperature")
	temperature.High = value(0)
	temperature.Hysteresis = 2
	temperature.DelayMS = 500
	temperature.RecoveryMS = 300
	temperature, err = service.Put(temperature, 0)
	require.NoError(t, err)
	pressure := dataRule("pressure", KindThreshold, "pressure")
	pressure.Low = value(4)
	_, err = service.Put(pressure, 0)
	require.NoError(t, err)
	b := temperature.Binding
	b.Field = ""
	at := time.Now().Add(time.Second)
	service.ObserveSample(b, map[string]any{"temperature": 21, "pressure": 3, "businessCounter": 99}, "Good", at)
	drain(service, at)
	events := service.Pending(10)
	require.Len(t, events, 1)
	require.Equal(t, "pressure", events[0].Rule.ID)
	service.ObserveSample(b, map[string]any{"pressure": 3}, "Good", at.Add(300*time.Millisecond))
	service.ObserveSample(b, map[string]any{"temperature": 22}, "Good", at.Add(600*time.Millisecond))
	drain(service, at.Add(600*time.Millisecond))
	events = service.Pending(10)
	require.Len(t, events, 2)
	require.Equal(t, "temperature", events[1].Rule.ID)
	require.Equal(t, 22.0, *events[1].Value)

	// Small movements across the threshold do not satisfy the configured deadband.
	service.ObserveSample(b, map[string]any{"temperature": -1}, "Good", at.Add(750*time.Millisecond))
	service.ObserveSample(b, map[string]any{"temperature": -3}, "Good", at.Add(time.Second))
	service.ObserveSample(b, map[string]any{"temperature": -4}, "Good", at.Add(1300*time.Millisecond))
	drain(service, at.Add(1300*time.Millisecond))
	events = service.Pending(10)
	require.Len(t, events, 3)
	require.Equal(t, StateResolved, events[2].State)
	require.Equal(t, events[1].InstanceID, events[2].InstanceID)

	pressure, err = service.Put(pressure, 0)
	require.NoError(t, err)
	require.EqualValues(t, 1, pressure.Revision)
	pressure.Enabled = false
	_, err = service.Put(pressure, 0)
	require.ErrorIs(t, err, ErrConflict)
	_, err = service.Put(pressure, 1)
	require.NoError(t, err)
	events = service.Pending(10)
	require.Len(t, events, 4)
	require.Equal(t, "ruleDisabled", events[3].Reason)
	require.Equal(t, events[0].InstanceID, events[3].InstanceID)
}

func TestQuality_ExistingWatchStatesAndMissingContinuity(t *testing.T) {
	service, err := OpenWithEventDirectory(filepath.Join(t.TempDir(), "rules"), "")
	require.NoError(t, err)
	rule := dataRule("pointQuality", KindQuality, "")
	rule.Binding.SourceID = 8
	rule.Binding.ResourceRef = "opcua:ns=2;s=Pressure"
	rule.DelayMS = 100
	_, err = service.Put(rule, 0)
	require.NoError(t, err)

	missing := dataRule("missingPressure", KindMissing, "pressure")
	missing.ExpectedIntervalMS = 1000
	missing.DelayMS = 1000
	_, err = service.Put(missing, 0)
	require.NoError(t, err)

	at := time.Now().Add(time.Second)
	protocol := Binding{SourceID: 8, ResourceRef: rule.Binding.ResourceRef}
	service.ObserveRuntime(KindSourceWatch, protocol, false, "ready", "", at)
	service.ObserveQuality(protocol, "BadCommunicationError", at)
	drain(service, at)
	require.Empty(t, service.Pending(10), "unavailable observations are separate from point quality alarms")
	service.ObserveQuality(protocol, "BadSensorFailure", at.Add(time.Millisecond))
	drain(service, at.Add(101*time.Millisecond))
	events := service.Pending(10)
	require.Len(t, events, 1)
	require.Equal(t, "BadSensorFailure", events[0].Reason)

	// Disconnection alone does not clear an alarm. A fresh Good observation
	// from the new subscription is required.
	service.ObserveRuntime(KindSourceWatch, protocol, true, "disconnected", "", at.Add(200*time.Millisecond))
	service.ObserveQuality(protocol, "Good", at.Add(210*time.Millisecond))
	service.ObserveRuntime(KindSourceWatch, protocol, false, "ready-again", "", at.Add(300*time.Millisecond))
	drain(service, at.Add(400*time.Millisecond))
	require.Len(t, service.Pending(10), 1)
	service.ObserveQuality(protocol, "Good", at.Add(500*time.Millisecond))
	drain(service, at.Add(500*time.Millisecond))
	require.Len(t, service.Pending(10), 2)

	b := missing.Binding
	b.Field = ""
	service.ObserveSample(b, map[string]any{"pressure": 42}, "Good", at.Add(time.Second))
	drain(service, at.Add(time.Second))
	service.ReportGap()
	drain(service, at.Add(3*time.Second))
	require.Len(t, service.Pending(10), 2)
	service.ObserveSample(b, map[string]any{"pressure": 43}, "Good", at.Add(4*time.Second))
	drain(service, at.Add(5*time.Second))
	events = service.Pending(10)
	require.Len(t, events, 3)
	require.Equal(t, KindMissing, events[2].Rule.Kind)
}

func TestEventBuffer_DiskAndMemoryModes(t *testing.T) {
	for _, disk := range []bool{false, true} {
		t.Run(map[bool]string{false: "memory", true: "disk"}[disk], func(t *testing.T) {
			directory := filepath.Join(t.TempDir(), "rules")
			eventDir := ""
			if disk {
				eventDir = filepath.Join(t.TempDir(), "events")
			}
			service, err := OpenWithEventDirectory(directory, eventDir)
			require.NoError(t, err)
			rule := dataRule("high", KindThreshold, "value")
			rule.High = value(10)
			_, err = service.Put(rule, 0)
			require.NoError(t, err)
			require.NoError(t, service.SetTarget("center-a:edge"))
			cfgSnapshot, err := os.ReadFile(filepath.Join(service.directory, stateFile))
			require.NoError(t, err)
			at := time.Now().Add(time.Second)
			service.ObserveSample(rule.Binding, map[string]any{"value": 15}, "Good", at)
			drain(service, at)
			pending := service.PendingFor("center-a:edge", 10)
			require.Len(t, pending, 1)
			if !disk {
				contents, err := os.ReadFile(filepath.Join(service.directory, stateFile))
				require.NoError(t, err)
				require.Equal(t, cfgSnapshot, contents)
			}

			reopened, err := OpenWithEventDirectory(directory, eventDir)
			require.NoError(t, err)
			require.Len(t, reopened.Rules(), 1)
			require.NoError(t, reopened.SetTarget("center-b:edge"))
			if !disk {
				require.Empty(t, reopened.Pending(10))
				return
			}

			require.Empty(t, reopened.PendingFor("center-b:edge", 10))
			require.Equal(t, pending, reopened.PendingFor("center-a:edge", 10))
			reopened.ObserveSample(rule.Binding, map[string]any{"value": 5}, "Good", at.Add(time.Second))
			drain(reopened, at.Add(time.Second))
			results := reopened.PendingFor("center-a:edge", 10)
			require.Len(t, results, 2)
			require.Equal(t, pending[0].ID, results[0].ID)
			require.Equal(t, pending[0].InstanceID, results[1].InstanceID)
			require.Equal(t, StateResolved, results[1].State)
			require.NoError(t, reopened.AcknowledgeEvents([]string{results[0].ID}))
			require.NoError(t, reopened.AcknowledgeEvents([]string{results[0].ID}))
			reopened, err = OpenWithEventDirectory(directory, eventDir)
			require.NoError(t, err)
			require.Equal(t, results[1:], reopened.Pending(10))
		})
	}
}

func TestRuntime_SameTerminalAttemptCountsOnce(t *testing.T) {
	service, err := OpenWithEventDirectory(filepath.Join(t.TempDir(), "rules"), "")
	require.NoError(t, err)
	rule, err := service.Put(Rule{
		Kind: KindStreamWrite, Enabled: true, Severity: SeverityCritical,
		Binding: Binding{StreamID: 3, EntryID: "collection"}, FailCount: 2,
	}, 0)
	require.NoError(t, err)
	at := time.Now().Add(time.Second)
	b := rule.Binding
	service.ObserveRuntime(KindStreamWrite, b, true, "run-1", "writeFailed", at)
	service.ObserveRuntime(KindStreamWrite, b, true, "run-1", "writeFailed", at.Add(time.Second))
	drain(service, at.Add(time.Second))
	require.Empty(t, service.Pending(10))
	service.ObserveRuntime(KindStreamWrite, b, true, "run-2", "writeFailed", at.Add(2*time.Second))
	drain(service, at.Add(2*time.Second))
	require.Len(t, service.Pending(10), 1)
	service.ObserveRuntime(KindStreamWrite, b, false, "run-3", "", at.Add(3*time.Second))
	drain(service, at.Add(3*time.Second))
	require.Len(t, service.Pending(10), 2)
	service.ObserveRuntime(KindStreamWrite, b, false, "run-4", "", at.Add(4*time.Second))
	require.Empty(t, service.queue)
}

func TestObservationQueue_OverflowDiscardsUntrustedContinuity(t *testing.T) {
	service, err := OpenWithEventDirectory(filepath.Join(t.TempDir(), "rules"), "")
	require.NoError(t, err)
	rule := dataRule("high", KindThreshold, "value")
	rule.High = value(10)
	rule.DelayMS = 10
	_, err = service.Put(rule, 0)
	require.NoError(t, err)
	at := time.Now().Add(time.Second)
	writes := map[string]any{"value": 99}
	for i := range queueCapacity + 1 {
		service.ObserveSample(rule.Binding, writes, "Good", at.Add(time.Duration(i)*time.Millisecond))
	}
	require.EqualValues(t, 1, service.Dropped())
	drain(service, at.Add(time.Second))
	require.False(t, service.HasPending())

	service.ObserveSample(rule.Binding, writes, "Good", at.Add(2*time.Second))
	drain(service, at.Add(2*time.Second))
	require.False(t, service.HasPending())
	service.ObserveSample(rule.Binding, writes, "Good", at.Add(3*time.Second))
	drain(service, at.Add(3*time.Second))
	require.True(t, service.HasPending())
}

func TestObservation_NoMatchingRulesAllocatesNothing(t *testing.T) {
	service, err := OpenWithEventDirectory(filepath.Join(t.TempDir(), "rules"), "")
	require.NoError(t, err)
	b := dataRule("irrelevant", KindThreshold, "value").Binding
	writes := map[string]any{"value": 99}
	now := time.Now()
	require.Zero(t, testing.AllocsPerRun(1000, func() {
		if service.WatchesSample(b) || service.WatchesStream(b.StreamID) ||
			service.WantsRuntimeSuccess(KindStreamWrite, b) {
			t.Fatal("inactive input unexpectedly matched")
		}
		service.ObserveSample(b, writes, "Good", now)
	}))
	require.Empty(t, service.queue)
}

func TestActiveStreams_StopAndSameVersionReplacementSuspendOldRules(t *testing.T) {
	service, err := OpenWithEventDirectory(filepath.Join(t.TempDir(), "rules"), "")
	require.NoError(t, err)
	missing := dataRule("missingPressure", KindMissing, "pressure")
	missing.ExpectedIntervalMS = 1000
	missing.Binding.VersionID, missing.Binding.Generation = 42, "first"
	_, err = service.Put(missing, 0)
	require.NoError(t, err)
	threshold := dataRule("threshold", KindThreshold, "pressure")
	threshold.Binding = missing.Binding
	threshold.High = value(50)
	_, err = service.Put(threshold, 0)
	require.NoError(t, err)
	service.SetActiveStreams([]Binding{missing.Binding})
	at := time.Now().Add(time.Second)
	drain(service, at)
	require.True(t, service.WatchesSample(missing.Binding))
	service.ObserveSample(missing.Binding, map[string]any{"pressure": 65}, "Good", at.Add(100*time.Millisecond))

	replacement := missing.Binding
	replacement.Generation = "second"
	service.SetActiveStreams([]Binding{replacement})
	drain(service, at.Add(2*time.Second))
	require.Empty(t, service.Pending(10))
	require.False(t, service.WatchesSample(missing.Binding))
	require.False(t, service.WatchesSample(replacement))
	service.SetActiveStreams(nil)
	drain(service, at.Add(3*time.Second))
	require.Empty(t, service.Pending(10))
}

func TestMissing_UsesTimeoutAndOneStartupGrace(t *testing.T) {
	service, err := OpenWithEventDirectory(filepath.Join(t.TempDir(), "rules"), "")
	require.NoError(t, err)
	rule := dataRule("missing", KindMissing, "value")
	rule.Binding.VersionID = 1
	rule.ExpectedIntervalMS, rule.DelayMS, rule.GraceMS = 1000, 2000, 5000
	_, err = service.Put(rule, 0)
	require.NoError(t, err)
	service.SetActiveStreams([]Binding{rule.Binding})
	at := time.Now().Add(time.Second)
	drain(service, at)
	drain(service, at.Add(3*time.Second))
	require.False(t, service.HasPending())
	drain(service, at.Add(5*time.Second))
	require.Len(t, service.Pending(10), 1)

	service.ObserveSample(rule.Binding, map[string]any{"value": 42}, "Good", at.Add(6*time.Second))
	drain(service, at.Add(6*time.Second))
	require.Len(t, service.Pending(10), 2)
	drain(service, at.Add(8*time.Second))
	require.Len(t, service.Pending(10), 3)
}

func TestRecipientEditPreservesEvaluationAndOtherDirectory(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "rules"))
	require.NoError(t, err)
	r := dataRule("temp", KindThreshold, "temp")
	r.High = value(1)
	r.DelayMS = 500
	local, fleet := strings.Repeat("1", 64), strings.Repeat("2", 64)
	r, err = s.PutWithAudience(r, 0, &local, false)
	require.NoError(t, err)
	at := time.Now().Add(time.Second)
	observe := func(at time.Time) { s.ObserveSample(r.Binding, map[string]any{"temp": 2}, "Good", at); drain(s, at) }
	observe(at)
	r, err = s.PutWithAudience(r, r.Revision, &fleet, true)
	require.NoError(t, err)
	require.Equal(t, local, r.LocalAudience)
	observe(at.Add(time.Second))
	require.Len(t, s.Pending(2), 1)
	require.Len(t, s.LocalPending(2), 1)
	require.Equal(t, fleet, s.Pending(1)[0].Rule.FleetAudience)
	empty := ""
	r, err = s.PutWithAudience(r, r.Revision, &empty, false)
	require.NoError(t, err)
	require.Empty(t, r.LocalAudience)
	require.Equal(t, fleet, r.FleetAudience)
	require.Equal(t, local, s.LocalPending(1)[0].Rule.LocalAudience)
	require.NoError(t, s.AcknowledgeLocal(s.LocalPending(1)[0].ID))
	require.Empty(t, s.LocalPending(1))
	require.Len(t, s.Pending(1), 1)
}

func TestStandalonePointAlarmTransitionsSurviveRetryAndReopen(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "local")
	s, err := Open(dir)
	require.NoError(t, err)
	s.ConfigureStandalone(true)
	r := dataRule("temp", KindThreshold, "temp")
	r.High = value(80)
	r.Hysteresis = 2
	audience := strings.Repeat("1", 64)
	r, err = s.PutWithAudience(r, 0, &audience, false)
	require.NoError(t, err)
	start := time.Now().Add(time.Second)
	for i, v := range []float64{81, 82, 79, 78, 77, 83} {
		at := start.Add(time.Duration(i) * time.Second)
		s.ObserveSample(r.Binding, map[string]any{"temp": v}, "Good", at)
		drain(s, at)
	}
	s, err = Open(dir)
	require.NoError(t, err)
	events := s.LocalPending(10)
	require.Len(t, events, 3)
	require.Equal(t, StateOpen, events[0].State)
	require.Equal(t, StateResolved, events[1].State)
	require.Equal(t, events[0].ID, events[1].InstanceID)
	require.Equal(t, StateOpen, events[2].State)
	require.NotEqual(t, events[0].InstanceID, events[2].InstanceID)
	require.Empty(t, s.Pending(10))
}

func TestPointBatchConflictAndRecovery(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "rules")
	svc, err := OpenWithEventDirectory(dir, "")
	require.NoError(t, err)
	temp := dataRule("", KindThreshold, "temperature")
	temp.High = value(80)
	pump := dataRule("", KindState, "running")
	pump.StateValue = []byte("false")
	require.NoError(t, svc.PutPointBatch([]Rule{temp, pump}))
	svc, err = OpenWithEventDirectory(dir, "")
	require.NoError(t, err)
	saved := svc.Rules()
	require.Len(t, saved, 2)
	for _, rule := range saved {
		if rule.Kind == KindState {
			pump = rule
		} else {
			temp = rule
		}
	}
	temp.High = value(90)
	pump.Revision++
	require.ErrorIs(t, svc.PutPointBatch([]Rule{temp, pump}), ErrConflict)
	require.Equal(t, saved, svc.Rules())
	pump.Revision--
	pump.StateValue = []byte("true")
	require.NoError(t, svc.PutPointBatch([]Rule{temp, pump}))
	at := time.Now().Add(time.Second)
	sample := temp.Binding
	sample.Field = ""
	svc.ObserveSample(sample, map[string]any{"temperature": 95.0, "running": true}, "Good", at)
	drain(svc, at)
	require.Len(t, svc.Pending(8), 2)
	at = at.Add(time.Second)
	svc.ObserveSample(sample, map[string]any{"temperature": 72.0, "running": false}, "Good", at)
	drain(svc, at)
	events := svc.Pending(8)
	require.Len(t, events, 4)
	for _, e := range events[2:] {
		require.Equal(t, StateResolved, e.State)
	}
}
