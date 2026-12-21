// 验证真实 PostgreSQL 上的 Stream Sample 旁路，覆盖事务回滚、重放、查询对照和未配置记录过滤。
package unsmeta

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"backend/internal/domain/collectionalarm"
	"backend/internal/repo"
	"backend/internal/testkit"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

var sampleBatchSQLLiteral = regexp.MustCompile(`'\[[^']*\]'`)
var sampleTimeSQLLiteral = regexp.MustCompile(`'[^']+'::timestamptz`)

type sampleSQLTrace struct {
	logger.Interface
	active bool
	sql    []string
}

func (trace *sampleSQLTrace) ParamsFilter(_ context.Context, query string, _ ...any) (string, []any) {
	return query, nil
}

func (trace *sampleSQLTrace) Trace(_ context.Context, _ time.Time, query func() (string, int64), _ error) {
	if trace.active {
		statement, _ := query()
		statement = sampleBatchSQLLiteral.ReplaceAllString(statement, "<json-array>")
		trace.sql = append(trace.sql, sampleTimeSQLLiteral.ReplaceAllString(statement, "<timestamp>::timestamptz"))
	}
}

func TestProgramSampleAlarm_PostCommitWithoutAdditionalSQL(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store, _ := testkit.NewTestDB(t)
	db := store.UnsDB()
	tracer := &sampleSQLTrace{Interface: db.Logger}
	db.Logger = tracer
	require.NoError(t, repo.ConfigureResourceEventPublisher(db, func(context.Context, string, string, []byte) error { return nil }))
	schema := &Schema{Type: "object", Properties: map[string]Schema{
		"value": {Type: "number"}, "text": {Type: "string"}, "running": {Type: "boolean"},
	}}
	table, err := New().Save(ctx, "alarm-points", "collection", 0,
		Document{Name: "Alarm points", RecordSchema: &Schema{Type: "object"}, SampleSchema: schema})
	require.NoError(t, err)
	edge, err := collectionalarm.OpenWithEventDirectory(filepath.Join(t.TempDir(), "rules"), "")
	require.NoError(t, err)
	require.NoError(t, edge.SetTarget("center:edge"))
	edge.Start(ctx)
	var observed []repo.CommittedProgramSample
	require.NoError(t, repo.ConfigureProgramSampleObserver(db, func(sample repo.CommittedProgramSample) bool {
		return edge.WatchesSample(sampleAlarmBinding(sample))
	}, func(sample repo.CommittedProgramSample) {
		observed = append(observed, sample)
		edge.ObserveTimedSample(sampleAlarmBinding(sample), sample.Values, sample.Quality,
			time.UnixMilli(sample.ReceivedAt), sample.SampleTimeMS)
	}, edge.ReportGap))
	interval := collectionalarm.Binding{StreamID: 11, VersionID: 1, EntryID: "collect"}
	edge.SetActiveStreams([]collectionalarm.Binding{interval})

	sampleOrigin := time.Now().Add(-30 * time.Second).UnixMilli()
	makeBatch := func(id, recordID string, offset int64, value float64) ProgramCommit {
		return ProgramCommit{RunID: id, StreamID: 11, VersionID: 1, EntryID: "collect", ReceivedAt: time.Now().UnixMilli(),
			Writes: []ProgramWrite{{CollectionID: table.ID, ProgramWriteOptions: ProgramWriteOptions{Mode: "upsert"},
				Value: IngestValue{RecordID: recordID, Record: map[string]any{"name": recordID},
					Sample: map[string]any{"value": value, "text": "point", "running": false}, Time: sampleOrigin + offset}}}}
	}
	_, err = CommitProgram(ctx, makeBatch("warmup", "point", 1, 10))
	require.NoError(t, err)
	recordSQL := func(batch ProgramCommit) []string {
		t.Helper()
		tracer.sql, tracer.active = nil, true
		if edge.WatchesPeriodicSource(73, interval) {
			edge.ObservePeriodicSource(73, interval, false, time.Now(), batch.ReceivedAt)
		}
		committed, err := CommitProgram(ctx, batch)
		tracer.active = false
		require.NoError(t, err)
		require.True(t, committed)
		return tracer.sql
	}
	baseline := recordSQL(makeBatch("disabled", "point", 2, 90))
	require.NotEmpty(t, baseline)
	require.Empty(t, observed)
	high := 80.0
	rateLimit := 10.0
	binding := collectionalarm.Binding{StreamID: 11, VersionID: 1, EntryID: "collect", CollectionID: table.ID, RecordID: "point", Field: "value"}
	_, err = edge.Put(collectionalarm.Rule{Enabled: true, Kind: collectionalarm.KindThreshold, Severity: "warning",
		Binding: binding, High: &high}, 0)
	require.NoError(t, err)
	_, err = edge.Put(collectionalarm.Rule{Enabled: true, Kind: collectionalarm.KindRate, Severity: "warning",
		Binding: binding, RateLimit: &rateLimit}, 0)
	require.NoError(t, err)
	frequencyTolerance := 20.0
	for _, rule := range []collectionalarm.Rule{
		{Kind: collectionalarm.KindStale, Binding: binding, DelayMS: 60_000},
		{Kind: collectionalarm.KindFlat, Binding: binding, DelayMS: 2_000, ExpectedIntervalMS: 1_000},
		{Kind: collectionalarm.KindFrequency, Binding: binding, FrequencyTolerancePercent: &frequencyTolerance, ExpectedIntervalMS: 1_000},
	} {
		rule.Enabled, rule.Severity = true, collectionalarm.SeverityWarning
		_, err = edge.Put(rule, 0)
		require.NoError(t, err)
	}
	linked := binding
	linked.SourceID = 73
	_, err = edge.Put(collectionalarm.Rule{Enabled: true, Kind: collectionalarm.KindMissing, Severity: "warning",
		Binding: linked, ExpectedIntervalMS: 1000, DelayMS: 60000}, 0)
	require.NoError(t, err)
	binding.Field = "running"
	_, err = edge.Put(collectionalarm.Rule{Enabled: true, Kind: collectionalarm.KindState, Severity: "warning",
		Binding: binding, StateValue: json.RawMessage(`true`)}, 0)
	require.NoError(t, err)
	_, err = CommitProgram(ctx, makeBatch("business", "business", 4, 90))
	require.NoError(t, err)
	require.Empty(t, observed)
	rolledBack := makeBatch("rolled-back", "point", 5, 91)
	rollback := errors.New("test outer rollback")
	require.ErrorIs(t, repo.MetadataEventTransaction(ctx, db, func(tx *gorm.DB) error {
		_, err := CommitProgram(repo.WithUnsTransaction(ctx, tx), rolledBack)
		require.NoError(t, err)
		require.Empty(t, observed)
		return rollback
	}), rollback)
	require.Empty(t, observed)

	batch := makeBatch("enabled", "point", 6, 92)
	require.Equal(t, baseline, recordSQL(batch), "actual collection commit uses exactly the baseline SQL statements")
	require.Len(t, observed, 1)
	require.Equal(t, batch.RunID, observed[0].RunID)
	require.Equal(t, batch.Writes[0].Value.Time, observed[0].SampleTimeMS)
	require.Equal(t, batch.ReceivedAt, observed[0].ReceivedAt)
	require.NotEqual(t, observed[0].ReceivedAt, observed[0].SampleTimeMS)
	committed, err := CommitProgram(ctx, batch)
	require.NoError(t, err)
	require.False(t, committed)
	require.Len(t, observed, 1)
	require.Eventually(t, func() bool { return len(edge.PendingFor("center:edge", 2)) == 1 }, time.Second, 2*time.Millisecond)
	require.Equal(t, 92.0, *edge.PendingFor("center:edge", 2)[0].Value)

	// 快速到达的两个 Sample 在设备时间上间隔 10 秒，速率只有 0.2 单位/秒。
	steady := makeBatch("enabled-steady", "point", 10_006, 94)
	require.Equal(t, baseline, recordSQL(steady))
	require.Eventually(t, func() bool { return time.Now().UnixMilli() > steady.ReceivedAt }, time.Second, time.Millisecond)
	// 下一点的设备时间只前进 1 秒，触发数值速率告警；布尔字段也独立触发状态告警。
	fast := makeBatch("enabled-fast", "point", 11_006, 115)
	fast.Writes[0].Value.Sample["running"] = true
	require.Equal(t, baseline, recordSQL(fast))
	require.Len(t, observed, 3)
	require.Equal(t, steady.Writes[0].Value.Time, observed[1].SampleTimeMS)
	require.Equal(t, fast.Writes[0].Value.Time, observed[2].SampleTimeMS)
	require.Eventually(t, func() bool { return len(edge.PendingFor("center:edge", 4)) == 3 }, time.Second, 2*time.Millisecond)
	transitions := edge.PendingFor("center:edge", 4)
	require.ElementsMatch(t, []string{collectionalarm.KindRate, collectionalarm.KindState},
		[]string{transitions[1].Rule.Kind, transitions[2].Rule.Kind})
	for _, event := range transitions[1:] {
		require.Equal(t, fast.ReceivedAt, event.OccurredAt, "the steady Sample must not trigger an alarm")
	}
}

func sampleAlarmBinding(sample repo.CommittedProgramSample) collectionalarm.Binding {
	return collectionalarm.Binding{StreamID: sample.StreamID, VersionID: sample.VersionID, EntryID: sample.EntryID,
		CollectionID: sample.CollectionID, RecordID: sample.RecordID}
}

func TestProgramSampleAlarm_RepeatedTimestampUsesExistingWriteResult(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store, _ := testkit.NewTestDB(t)
	db := store.UnsDB()
	tracer := &sampleSQLTrace{Interface: db.Logger}
	db.Logger = tracer
	require.NoError(t, repo.ConfigureResourceEventPublisher(db, func(context.Context, string, string, []byte) error { return nil }))
	schema := &Schema{Type: "object", Properties: map[string]Schema{"value": {Type: "number"}}}
	table, err := New().Save(ctx, "stale-sample-points", "collection", 0,
		Document{Name: "Stale sample points", RecordSchema: &Schema{Type: "object"}, SampleSchema: schema})
	require.NoError(t, err)
	edge, err := collectionalarm.OpenWithEventDirectory(filepath.Join(t.TempDir(), "rules"), "")
	require.NoError(t, err)
	edge.Start(ctx)
	require.NoError(t, repo.ConfigureProgramSampleObserver(db, func(sample repo.CommittedProgramSample) bool {
		binding := sampleAlarmBinding(sample)
		if sample.RepeatedTime {
			return edge.WatchesStaleSample(binding)
		}
		return edge.WatchesSample(binding)
	}, func(sample repo.CommittedProgramSample) {
		binding, at := sampleAlarmBinding(sample), time.UnixMilli(sample.ReceivedAt)
		if sample.RepeatedTime {
			edge.ObserveRepeatedSampleTime(binding, sample.Values, sample.Quality, at, sample.SampleTimeMS)
			return
		}
		edge.ObserveTimedSample(binding, sample.Values, sample.Quality, at, sample.SampleTimeMS)
	}, edge.ReportGap))
	entry := collectionalarm.Binding{StreamID: 11, VersionID: 1, EntryID: "collect"}
	edge.SetActiveStreams([]collectionalarm.Binding{entry})
	write := func(id string, sampleTime, receipt int64, value float64) []string {
		t.Helper()
		tracer.sql, tracer.active = nil, true
		committed, err := CommitProgram(ctx, ProgramCommit{
			RunID: id, StreamID: entry.StreamID, VersionID: entry.VersionID, EntryID: entry.EntryID, ReceivedAt: receipt,
			Writes: []ProgramWrite{{CollectionID: table.ID, ProgramWriteOptions: ProgramWriteOptions{Mode: "upsert"},
				Value: IngestValue{RecordID: "point", Record: map[string]any{}, Sample: map[string]any{"value": value}, Time: sampleTime}}},
		})
		tracer.active = false
		require.NoError(t, err)
		require.True(t, committed)
		return tracer.sql
	}
	t0 := time.Now().UnixMilli()
	write("baseline-first", t0, t0, 1)
	baseline := write("baseline-repeat", t0, t0, 1)
	binding := entry
	binding.CollectionID, binding.RecordID, binding.Field = table.ID, "point", "value"
	const maxAgeMS = 100
	_, err = edge.Put(collectionalarm.Rule{Enabled: true, Kind: collectionalarm.KindStale, Severity: collectionalarm.SeverityWarning,
		Binding: binding, DelayMS: maxAgeMS}, 0)
	require.NoError(t, err)
	limit := 10.0
	_, err = edge.Put(collectionalarm.Rule{Enabled: true, Kind: collectionalarm.KindThreshold, Severity: collectionalarm.SeverityWarning,
		Binding: binding, High: &limit}, 0)
	require.NoError(t, err)
	require.Eventually(t, func() bool { return time.Now().UnixMilli() > t0 }, time.Second, time.Millisecond)
	t1 := time.Now().UnixMilli()
	write("monitor-first", t1, t1, 1)
	require.Eventually(t, func() bool { return time.Now().UnixMilli() > t1+maxAgeMS }, time.Second, 5*time.Millisecond)
	require.Equal(t, baseline, write("monitor-repeat", t1, time.Now().UnixMilli(), 99))
	require.Eventually(t, func() bool { return len(edge.Pending(2)) == 1 }, time.Second, 5*time.Millisecond)
	event := edge.Pending(2)[0]
	require.Equal(t, collectionalarm.KindStale, event.Rule.Kind)
	require.Equal(t, "sampleStale", event.Reason)
	require.Equal(t, collectionalarm.StateOpen, event.State)
}

func TestProgramSampleRepeatResultIsNotSerialized(t *testing.T) {
	repeated := true
	value := IngestValue{RecordID: "sensor", Sample: map[string]any{}, Time: 123, repeatedTime: &repeated}
	raw, err := json.Marshal(value)
	require.NoError(t, err)
	require.JSONEq(t, `{"recordId":"sensor","record":null,"sample":{},"time":123}`, string(raw))
	var decoded IngestValue
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.Nil(t, decoded.repeatedTime)
}
