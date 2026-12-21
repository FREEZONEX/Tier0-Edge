package collectionalarm

import (
	"encoding/json"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// 测量提交旁路匹配及投影的 CPU 和分配。队列顺畅场景在同一线程排空已入队批次，
// 队列已满场景固定为满载，不引入后台评估、磁盘、数据库或线程调度差异。
func BenchmarkObservationProjector(b *testing.B) {
	cases := []struct {
		name      string
		kinds     []string
		fields    int
		queueFull bool
	}{
		{name: "noRules", fields: 256},
		{name: "P0MissingAndQuality", kinds: []string{KindMissing, KindQuality}, fields: 256},
		{name: "thresholdOneField", kinds: []string{KindThreshold}, fields: 1},
		{name: "thresholdWith255UnconfiguredFields", kinds: []string{KindThreshold}, fields: 256},
		{name: "thresholdQueueFull", kinds: []string{KindThreshold}, fields: 256, queueFull: true},
		{name: "stateAndRateWith255UnconfiguredFields", kinds: []string{KindState, KindRate}, fields: 256},
		{name: "stateAndRateQueueFull", kinds: []string{KindState, KindRate}, fields: 256, queueFull: true},
	}
	for _, c := range cases {
		b.Run(c.name, func(b *testing.B) {
			service, err := OpenWithEventDirectory(filepath.Join(b.TempDir(), "rules"), "")
			require.NoError(b, err)
			binding := dataRule("value", KindThreshold, "value").Binding
			binding.VersionID = 73
			for _, kind := range c.kinds {
				rule := Rule{ID: kind, Kind: kind, Enabled: true, Severity: SeverityWarning, Binding: binding}
				switch kind {
				case KindMissing:
					rule.ExpectedIntervalMS = 1000
				case KindQuality:
					rule.Binding.Field = ""
				case KindThreshold:
					rule.High = value(50)
				case KindState:
					rule.StateValue = json.RawMessage("42")
				case KindRate:
					rule.RateLimit = value(50)
				}
				_, err = service.Put(rule, 0)
				require.NoError(b, err)
			}
			binding.Field = ""
			service.SetActiveStreams([]Binding{binding})
			now := time.Now()
			sampleTimeMS := now.UnixMilli()
			fields := make(map[string]any, c.fields)
			fields["value"] = 42.0
			for i := 1; i < c.fields; i++ {
				fields["unused-"+strconv.Itoa(i)] = float64(i)
			}
			if c.queueFull {
				for range cap(service.queue) {
					service.ObserveTimedSample(binding, fields, "Good", now, sampleTimeMS)
				}
				require.Equal(b, cap(service.queue), len(service.queue))
			}
			b.ReportAllocs()
			for b.Loop() {
				if service.WatchesStream(binding.StreamID) && service.WatchesSample(binding) {
					service.ObserveTimedSample(binding, fields, "Good", now, sampleTimeMS)
					if !c.queueFull {
						<-service.queue
					}
				}
			}
			if c.queueFull {
				require.Equal(b, uint64(b.N), service.Dropped())
			}
		})
	}
}

func TestObserveTimedSample_UnconfiguredRecordAllocatesNothing(t *testing.T) {
	service, err := OpenWithEventDirectory(filepath.Join(t.TempDir(), "rules"), "")
	require.NoError(t, err)
	state := dataRule("state", KindState, "value")
	state.StateValue = json.RawMessage("true")
	rate := dataRule("rate", KindRate, "value")
	rate.RateLimit = value(1)
	for _, rule := range []Rule{state, rate} {
		_, err = service.Put(rule, 0)
		require.NoError(t, err)
	}
	binding := state.Binding
	binding.VersionID = 3
	service.SetActiveStreams([]Binding{binding})
	binding.RecordID = "other"
	values := map[string]any{"value": true}
	now := time.Now()
	require.True(t, service.WatchesStream(binding.StreamID))
	require.False(t, service.WatchesSample(binding))
	require.Zero(t, testing.AllocsPerRun(1000, func() {
		service.ObserveTimedSample(binding, values, "Good", now, now.UnixMilli())
	}))
	require.Empty(t, service.queue)
	require.Zero(t, service.Dropped())
}
