package collectionalarm

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPeriodicSourceGroupsLinkedMissingRules(t *testing.T) {
	service, err := OpenWithEventDirectory(filepath.Join(t.TempDir(), "rules"), "")
	require.NoError(t, err)
	const source = 8
	entries := []Binding{
		{StreamID: 7, VersionID: 1, EntryID: "collect"},
		{StreamID: 9, VersionID: 2, EntryID: "collect"},
		{StreamID: 9, VersionID: 2, EntryID: "independent"},
	}
	putMissing := func(id, field string, entry Binding, sourceID int64) Rule {
		rule := dataRule(id, KindMissing, field)
		rule.Binding.StreamID, rule.Binding.VersionID, rule.Binding.EntryID = entry.StreamID, entry.VersionID, entry.EntryID
		rule.Binding.SourceID = sourceID
		rule.ExpectedIntervalMS, rule.DelayMS, rule.GraceMS = 1000, 2000, 3000
		saved, err := service.Put(rule, 0)
		require.NoError(t, err)
		return saved
	}
	first := putMissing("first", "value", entries[0], source)
	second := putMissing("second", "value", entries[1], source)
	independent := putMissing("independent", "value", entries[2], 0)
	service.SetActiveStreams(entries)
	at := time.Now().Add(time.Second)
	drain(service, at)
	note := func(entry Binding, failed bool, at time.Time) {
		service.ObservePeriodicSource(source, entry, failed, at, at.UnixMilli())
		drain(service, at)
	}
	sample := func(rule Rule, at time.Time) {
		b := rule.Binding
		b.SourceID, b.Field = 0, ""
		require.True(t, service.WatchesSample(b))
		service.ObserveSample(b, map[string]any{"value": 42}, "Good", at)
		drain(service, at)
	}
	note(entries[0], false, at.Add(time.Millisecond))
	sample(first, at.Add(100*time.Millisecond))
	sample(second, at.Add(200*time.Millisecond))
	note(entries[0], true, at.Add(time.Second))
	note(entries[1], true, at.Add(1500*time.Millisecond))
	sample(first, at.Add(2*time.Second)) // Cached output does not undo the outage.
	drain(service, at.Add(5*time.Second))
	events := service.Pending(10)
	require.Len(t, events, 2)
	require.Equal(t, KindSourceWatch, events[0].Rule.Kind)
	require.EqualValues(t, source, events[0].Rule.Binding.SourceID)
	require.Equal(t, independent.ID, events[1].Rule.ID)

	stale := entries[0]
	stale.VersionID++
	note(stale, false, at.Add(6*time.Second))
	require.Len(t, service.Pending(10), 2)
	note(entries[1], false, at.Add(7*time.Second))
	events = service.Pending(10)
	require.Len(t, events, 3)
	require.Equal(t, events[0].InstanceID, events[2].InstanceID)
	require.Equal(t, StateResolved, events[2].State)
	sample(first, at.Add(9*time.Second))
	drain(service, at.Add(9999*time.Millisecond))
	require.Len(t, service.Pending(10), 3, "reconnection starts the full grace period")
	drain(service, at.Add(10*time.Second))
	events = service.Pending(10)
	require.Len(t, events, 4)
	require.Equal(t, second.ID, events[3].Rule.ID, "a point alone can still go missing")
}

func TestPeriodicSourceUsesConfiguredWatchAndResolvesAutomaticIncident(t *testing.T) {
	service, err := Open(filepath.Join(t.TempDir(), "rules"))
	require.NoError(t, err)
	rule := dataRule("point", KindMissing, "value")
	rule.ExpectedIntervalMS = 1000
	rule.Binding.SourceID, rule.Binding.VersionID = 8, 1
	rule, err = service.Put(rule, 0)
	require.NoError(t, err)
	watch, err := service.Put(Rule{Kind: KindSourceWatch, Enabled: true, Severity: SeverityCritical,
		Binding: Binding{SourceID: rule.Binding.SourceID}, FailCount: 2}, 0)
	require.NoError(t, err)
	entry := Binding{StreamID: 7, VersionID: 1, EntryID: "collect"}
	service.SetActiveStreams([]Binding{entry})
	at := time.Now().Add(time.Second)
	service.ObservePeriodicSource(8, entry, true, at, at.UnixMilli())
	drain(service, at)
	require.Empty(t, service.Pending(10))
	service.ObservePeriodicSource(8, entry, true, at.Add(time.Second), at.UnixMilli())
	drain(service, at.Add(time.Second))
	events := service.Pending(10)
	require.Len(t, events, 1)
	require.Equal(t, watch.ID, events[0].Rule.ID)
	require.Equal(t, SeverityCritical, events[0].Rule.Severity)
	watch.Enabled = false
	_, err = service.Put(watch, watch.Revision)
	require.NoError(t, err)
	service.ObservePeriodicSource(8, entry, true, at.Add(2*time.Second), at.UnixMilli())
	drain(service, at.Add(2*time.Second))
	require.Len(t, service.Pending(10), 1, "a periodic dependency owns the same ongoing incident")
	rule.Enabled = false
	_, err = service.Put(rule, rule.Revision)
	require.NoError(t, err)
	drain(service, at.Add(3*time.Second))
	events = service.Pending(10)
	require.Len(t, events, 2)
	require.Equal(t, events[0].InstanceID, events[1].InstanceID)
	require.Equal(t, StateResolved, events[1].State)
}

func TestPeriodicSourceDoesNotResolveFailingSubscription(t *testing.T) {
	service, err := OpenWithEventDirectory(filepath.Join(t.TempDir(), "rules"), "")
	require.NoError(t, err)
	entry := Binding{StreamID: 7, VersionID: 1, EntryID: "collect"}
	source := Binding{SourceID: 8}
	rule := dataRule("point", KindMissing, "value")
	rule.Binding.SourceID, rule.Binding.VersionID = source.SourceID, entry.VersionID
	rule.ExpectedIntervalMS, rule.DelayMS = 1000, 10000
	_, err = service.Put(rule, 0)
	require.NoError(t, err)
	watch, err := service.Put(Rule{Kind: KindSourceWatch, Enabled: true, Severity: SeverityCritical,
		Binding: source, FailCount: 2}, 0)
	require.NoError(t, err)
	service.SetActiveStreams([]Binding{entry, {StreamID: 10, VersionID: 2, EntryID: "watch", SourceID: source.SourceID}})
	at := time.Now().Add(time.Second)
	for step := range 2 {
		now := at.Add(time.Duration(step) * time.Second)
		service.ObserveRuntime(KindSourceWatch, source, true, "", "sourceWatchFailed", now)
		service.ObservePeriodicSource(source.SourceID, entry, false, now.Add(time.Millisecond), now.UnixMilli())
		drain(service, now.Add(2*time.Millisecond))
	}
	events := service.Pending(10)
	require.Len(t, events, 1, "healthy reads do not clear a subscription failure candidate")
	require.Equal(t, watch.ID, events[0].Rule.ID)
	service.ObserveRuntime(KindSourceWatch, source, true, "", "watchObservationLost", at.Add(2*time.Second))
	service.ObservePeriodicSource(source.SourceID, entry, false, at.Add(3*time.Second), at.UnixMilli())
	drain(service, at.Add(3*time.Second))
	require.Len(t, service.Pending(10), 1, "healthy reads do not resolve an outstanding subscription fault")
	service.ObserveRuntime(KindSourceWatch, source, false, "", "", at.Add(3500*time.Millisecond))
	drain(service, at.Add(3500*time.Millisecond))
	events = service.Pending(10)
	require.Len(t, events, 2)
	require.Equal(t, events[0].InstanceID, events[1].InstanceID)
	require.Equal(t, StateResolved, events[1].State)
}

func TestPeriodicSourceAcceptsFirstCommittedSampleWithScheduledReceipt(t *testing.T) {
	service, err := OpenWithEventDirectory(filepath.Join(t.TempDir(), "rules"), "")
	require.NoError(t, err)
	rule := dataRule("point", KindMissing, "value")
	rule.Binding.SourceID, rule.Binding.VersionID = 8, 1
	rule.ExpectedIntervalMS, rule.DelayMS = 1000, 2000
	_, err = service.Put(rule, 0)
	require.NoError(t, err)
	entry := Binding{StreamID: 7, VersionID: 1, EntryID: "collect"}
	sample := rule.Binding
	sample.SourceID, sample.Field = 0, ""
	service.SetActiveStreams([]Binding{entry})
	at := time.Now().Truncate(time.Millisecond).Add(time.Second)
	service.ObservePeriodicSource(8, entry, false, at, at.UnixMilli())
	drain(service, at.Add(2*time.Second))
	events := service.Pending(10)
	require.Len(t, events, 1)
	require.Equal(t, KindMissing, events[0].Rule.Kind)
	service.ObservePeriodicSource(8, entry, true, at.Add(3*time.Second), at.UnixMilli())
	drain(service, at.Add(3*time.Second))

	receipt := at.Add(3900 * time.Millisecond)
	ready := at.Add(4 * time.Second)
	service.ObservePeriodicSource(8, entry, false, ready, receipt.UnixMilli())
	service.ObserveSample(sample, map[string]any{"value": 42}, "Good", receipt.Add(-time.Millisecond))
	drain(service, ready)
	require.Len(t, service.Pending(10), 3, "a buffered sample cannot resolve the missing alarm")
	service.ObserveSample(sample, map[string]any{"value": 42}, "Good", receipt)
	drain(service, ready)
	events = service.Pending(10)
	require.Len(t, events, 4)
	require.Equal(t, events[0].InstanceID, events[3].InstanceID)
	require.Equal(t, StateResolved, events[3].State)
}
