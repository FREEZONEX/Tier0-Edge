package sourcestream_test

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"

	"testing"
	"time"

	"backend/internal/domain/collectionalarm"
	"backend/internal/domain/sourcestream"
	"backend/internal/repo"

	"github.com/stretchr/testify/require"
)

func TestFixedOPCUARecordBadNoDataRaisesAndResolvesAlarm(t *testing.T) {
	svc, store, ctx, input, collection, process := sourcestream.NewFixedRecordAlarmFixture(t)
	const target, point = "center:edge-a", "temperature"
	edge, err := collectionalarm.OpenWithEventDirectory(filepath.Join(t.TempDir(), "rules"), "")
	require.NoError(t, err)
	require.NoError(t, edge.SetTarget(target))
	require.NoError(t, svc.ConfigureCollectionAlarms(store.UnsDB(), edge))
	ref := input.Plans[0]
	_, err = edge.Put(collectionalarm.Rule{Enabled: true, Kind: collectionalarm.KindQuality, Severity: collectionalarm.SeverityWarning,
		Binding: collectionalarm.Binding{StreamID: ref.StreamID, VersionID: ref.VersionID, EntryID: ref.EntryID,
			CollectionID: collection, RecordID: point, Field: "value"}}, 0)
	require.NoError(t, err)
	plans, err := svc.Plans(ctx)
	require.NoError(t, err)
	svc.UpdateCollectionAlarmStreams(plans)
	workerCtx, stop := context.WithCancel(ctx)
	t.Cleanup(stop)
	edge.Start(workerCtx)

	lastObservedAt := time.Now().UnixMilli()
	for index, change := range []struct {
		quality string
		sample  string
		state   string
	}{
		{"Good", `{"value":23.5}`, ""},
		{"BadNoData", `{}`, collectionalarm.StateOpen},
		{"Good", `{"value":24.5}`, collectionalarm.StateResolved},
	} {
		require.Eventually(t, func() bool { return time.Now().UnixMilli() > lastObservedAt }, time.Second, time.Millisecond)
		lastObservedAt = time.Now().UnixMilli()
		raw := input
		raw.MessageID = fmt.Sprintf("opcua-quality-%d", index)
		raw.Input.ReceivedAt = lastObservedAt
		var data map[string]any
		require.NoError(t, json.Unmarshal(fmt.Appendf(nil, `{"recordId":%q,"nodeId":"ns=2;s=temp","namespaceUri":"urn:test",`+
			`"sampleTime":%d,"statusCode":%q,"good":%t,"sample":%s,"sampleSchema":{"type":"object","properties":{"value":{"type":"number"}}}}`,
			point, raw.Input.ReceivedAt, change.quality, change.quality == "Good", change.sample), &data))
		raw.Input.Data = data
		require.NoError(t, process(raw))
		var sample repo.UnsSample
		require.NoError(t, store.UnsDB().Where("collection_id = ? AND record_id = ? AND time = ?", collection, point, time.UnixMilli(raw.Input.ReceivedAt)).First(&sample).Error)
		require.Equal(t, change.quality, sample.Quality)
		require.JSONEq(t, change.sample, string(sample.Data))
		if change.state == "" {
			continue
		}
		require.Eventually(t, func() bool { return len(edge.PendingFor(target, 2)) == 1 }, time.Second, 5*time.Millisecond)
		events := edge.PendingFor(target, 2)
		require.Equal(t, change.state, events[0].State)
		if change.state == collectionalarm.StateOpen {
			require.Equal(t, "BadNoData", events[0].Reason)
		}
		require.Equal(t, "value", events[0].Rule.Binding.Field)
		require.Equal(t, point, events[0].Rule.Binding.RecordID)
		require.NoError(t, edge.AcknowledgeEvents([]string{events[0].ID}))
		require.Empty(t, edge.PendingFor(target, 2))
	}
}
