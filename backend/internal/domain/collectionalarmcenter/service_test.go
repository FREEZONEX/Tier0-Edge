package collectionalarmcenter

// 覆盖中心收据幂等、跨站隔离、恢复顺序和站内信当前授权。
import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"backend/internal/config"
	"backend/internal/domain/collectionalarm"
	"backend/internal/repo"
	"backend/internal/testkit"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestCenterReceiptAndHistoryOrdering(t *testing.T) {
	ctx := context.Background()
	store := centerTestStore(t)
	center := New(store, nil)
	open, resolved := alarmEvents()
	later, other := alarmEvents()
	ack, err := center.Ingest(ctx, "edge-a", []collectionalarm.Event{resolved})
	require.NoError(t, err)
	require.Equal(t, []string{resolved.ID}, ack)
	confirmed, err := center.Acknowledge(ctx, "edge-a", resolved.InstanceID, 1)
	require.NoError(t, err)
	require.Positive(t, confirmed.AcknowledgedAt)
	ack, err = center.Ingest(ctx, "edge-a", []collectionalarm.Event{open, resolved})
	require.NoError(t, err)
	require.Equal(t, []string{open.ID, resolved.ID}, ack)
	conflict := open
	conflict.Reason = "different-cause"
	_, err = center.Ingest(ctx, "edge-a", []collectionalarm.Event{later, conflict})
	require.ErrorIs(t, err, repo.ErrConflict)
	result, err := center.List(ctx, "edge-a", ListFilter{})
	require.NoError(t, err)
	require.Equal(t, int64(1), result.Total)
	require.Len(t, result.Items, 1)
	require.Equal(t, resolved.ID, result.Items[0].ID)
	require.Equal(t, collectionalarm.StateResolved, result.Items[0].State)
	require.Equal(t, open.OccurredAt, result.Items[0].OpenedAt)
	require.Equal(t, resolved.OccurredAt, result.Items[0].ResolvedAt)
	require.Equal(t, confirmed.AcknowledgedAt, result.Items[0].AcknowledgedAt)
	result, err = center.List(ctx, "edge-a", ListFilter{SourceID: 7, From: resolved.OccurredAt})
	require.NoError(t, err)
	require.Len(t, result.Items, 1)
	result, err = center.List(ctx, "edge-a", ListFilter{SourceID: 8})
	require.NoError(t, err)
	require.Empty(t, result.Items)
	_, err = center.Ingest(ctx, "edge-b", []collectionalarm.Event{other})
	require.NoError(t, err)
	result, err = center.List(ctx, "edge-b", ListFilter{InstanceID: open.InstanceID})
	require.NoError(t, err)
	require.Empty(t, result.Items)
	_, err = center.Acknowledge(ctx, "edge-b", open.InstanceID, 1)
	require.ErrorIs(t, err, repo.ErrNotFound)
}

func TestCenterLocalEventsUsePlatformNotificationPolicy(t *testing.T) {
	ctx := context.Background()
	store := centerTestStore(t)
	center := New(store, func(_ context.Context, node string, binding collectionalarm.Binding, userID int64) (bool, error) {
		return node == "" && (binding.SourceID == 7 || binding.StreamID == 9) && userID == 1, nil
	})
	open, resolved := alarmEvents()
	open.Target, resolved.Target = "", ""
	ids, err := center.IngestLocal(ctx, []collectionalarm.Event{open})
	require.NoError(t, err)
	require.Equal(t, []string{open.ID}, ids)
	require.NoError(t, center.DeliverPending(ctx))
	row, err := center.repo.FindEvent(ctx, "", open.ID)
	require.NoError(t, err)
	require.Equal(t, notifySent, row.NotifyState)

	config, err := center.GetNotification(ctx)
	require.NoError(t, err)
	config.OnResolved = true
	config, err = center.PutNotification(ctx, config)
	require.NoError(t, err)
	execution, _ := alarmEvents()
	execution.Target, execution.Rule.Kind = "", collectionalarm.KindStreamExecution
	execution.Rule.Binding = collectionalarm.Binding{StreamID: 9, VersionID: 1}
	write, _ := alarmEvents()
	write.Target, write.Rule.Kind = "", collectionalarm.KindStreamWrite
	write.Rule.Binding = execution.Rule.Binding
	threshold, _ := alarmEvents()
	threshold.Target, threshold.Rule.Kind = "", collectionalarm.KindThreshold
	threshold.Rule.Binding = collectionalarm.Binding{StreamID: 9, VersionID: 1, CollectionID: "samples", RecordID: "line-a", Field: "temperature"}
	high := 40.0
	threshold.Rule.High = &high
	events := []collectionalarm.Event{resolved, execution, write, threshold}
	_, err = center.IngestLocal(ctx, events)
	require.NoError(t, err)
	_, err = center.IngestLocal(ctx, events)
	require.NoError(t, err)
	require.NoError(t, center.DeliverPending(ctx))
	require.NoError(t, center.DeliverPending(ctx))
	for _, event := range events {
		row, err := center.repo.FindEvent(ctx, "", event.ID)
		require.NoError(t, err)
		require.Equal(t, notifySent, row.NotifyState)
	}
	var count int64
	require.NoError(t, store.CommonDB().Model(&repo.NotifyMessage{}).Count(&count).Error)
	require.EqualValues(t, 5, count)
	config.Kinds = []string{collectionalarm.KindSourceWatch}
	_, err = center.PutNotification(ctx, config)
	require.NoError(t, err)
	muted := threshold
	muted.ID = uuid.NewString()
	muted.InstanceID = muted.ID
	_, err = center.IngestLocal(ctx, []collectionalarm.Event{muted})
	require.NoError(t, err)
	require.NoError(t, center.DeliverPending(ctx))
	row, err = center.repo.FindEvent(ctx, "", muted.ID)
	require.NoError(t, err)
	require.Equal(t, notifySkipped, row.NotifyState)
}

func TestCenterLocalIngressRejectsAssignedEventsAndPreservesAtomicReceipts(t *testing.T) {
	ctx := context.Background()
	store := centerTestStore(t)
	center := New(store, nil)
	valid, _ := alarmEvents()
	valid.Target = ""
	for _, field := range []string{"target", "localAudience", "fleetAudience", "sequence", "rule"} {
		t.Run(field, func(t *testing.T) {
			invalid := valid
			switch field {
			case "target":
				invalid.Target = "another-center"
			case "localAudience":
				invalid.Rule.LocalAudience = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
			case "fleetAudience":
				invalid.Rule.FleetAudience = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
			case "sequence":
				invalid.Sequence = uint64(1) << 63
			case "rule":
				invalid.Rule.Binding.SourceID = 0
			}
			ids, err := center.IngestLocal(ctx, []collectionalarm.Event{valid, invalid})
			require.ErrorIs(t, err, repo.ErrInvalidArgument)
			require.Nil(t, ids)
		})
	}
	_, err := center.IngestLocal(ctx, nil)
	require.ErrorIs(t, err, repo.ErrInvalidArgument)
	_, err = center.IngestLocal(ctx, make([]collectionalarm.Event, maxEvents+1))
	require.ErrorIs(t, err, repo.ErrInvalidArgument)
	_, err = center.Ingest(ctx, "", []collectionalarm.Event{valid})
	require.ErrorIs(t, err, repo.ErrInvalidArgument)
	var count int64
	require.NoError(t, store.CommonDB().Model(&repo.CollectionAlarmEvent{}).Count(&count).Error)
	require.Zero(t, count)
	_, err = center.IngestLocal(ctx, []collectionalarm.Event{valid})
	require.NoError(t, err)
	fresh, _ := alarmEvents()
	fresh.Target = ""
	conflict := valid
	conflict.Reason = "conflicting-local-observation"
	ids, err := center.IngestLocal(ctx, []collectionalarm.Event{fresh, conflict})
	require.ErrorIs(t, err, repo.ErrConflict)
	require.Nil(t, ids)
	_, err = center.repo.FindEvent(ctx, "", fresh.ID)
	require.ErrorIs(t, err, repo.ErrNotFound)
	_, err = center.Ingest(ctx, "edge-a", []collectionalarm.Event{valid})
	require.NoError(t, err)
	for _, node := range []string{"", "edge-a"} {
		_, err = center.repo.FindEvent(ctx, node, valid.ID)
		require.NoError(t, err)
	}
}

func TestLocalAlarmMessagesLinkToTheirLocalResource(t *testing.T) {
	for _, kind := range []string{collectionalarm.KindThreshold, collectionalarm.KindStreamExecution, collectionalarm.KindStreamWrite, collectionalarm.KindSourceWatch} {
		t.Run(kind, func(t *testing.T) {
			event, _ := alarmEvents()
			event.Rule.Kind = kind
			event.Rule.Binding = collectionalarm.Binding{SourceID: 7, StreamID: 9, CollectionID: "samples", RecordID: "line-a", Field: "temperature"}
			message := inboxMessage("", event, map[string]string{event.State: "open", kind: "alarm"}, "")
			link, err := url.Parse(message.Link)
			require.NoError(t, err)
			require.Equal(t, "/connect", link.Path)
			query := link.Query()
			if kind == collectionalarm.KindSourceWatch {
				require.Equal(t, url.Values{"view": {"source"}, "sourceId": {"7"}}, query)
			} else if kind == collectionalarm.KindThreshold {
				require.Equal(t, url.Values{"view": {"stream"}, "streamId": {"9"}, "tab": {"alarms"}, "alarmInstanceId": {event.InstanceID}}, query)
				require.Equal(t, "line-a · temperature · alarm", message.Content)
			} else {
				require.Equal(t, url.Values{"view": {"stream"}, "streamId": {"9"}}, query)
				require.Equal(t, "alarm", message.Content)
			}
		})
	}
}

func TestCenterStateAndRateAlarmHistoryAndDelivery(t *testing.T) {
	ctx := context.Background()
	store := centerTestStore(t)
	const node = "edge-a"
	center := New(store, func(_ context.Context, nodeID string, binding collectionalarm.Binding, userID int64) (bool, error) {
		return nodeID == node && binding.StreamID == 7 && userID == 1, nil
	})
	rateKind := collectionalarm.KindRate
	stateKind := collectionalarm.KindState
	_, err := center.PutNotification(ctx, Notification{
		UserIDs: []string{"1"}, Kinds: []string{rateKind, stateKind}, OnOpen: true,
	})
	require.NoError(t, err)
	stateEvent, _ := alarmEvents()
	rateEvent, _ := alarmEvents()
	binding := collectionalarm.Binding{
		StreamID: 7, VersionID: 1, EntryID: "collect", CollectionID: "samples", RecordID: "line-a", Field: "active",
	}
	stateEvent.Rule.Kind, stateEvent.Rule.Binding = stateKind, binding
	stateEvent.Reason = "stateMatched"
	stateEvent.Rule.StateValue = json.RawMessage("false")
	stateEvent.ObservedState = json.RawMessage("false")
	binding.Field = "temperature"
	limit, measured := 10.0, 15.0
	rateEvent.Rule.Kind, rateEvent.Rule.Binding = rateKind, binding
	rateEvent.Reason = "rateExceeded"
	rateEvent.Rule.RateLimit = &limit
	rateEvent.Value = &measured

	ids, err := center.Ingest(ctx, node, []collectionalarm.Event{stateEvent, rateEvent})
	require.NoError(t, err)
	require.Equal(t, []string{stateEvent.ID, rateEvent.ID}, ids)
	require.NoError(t, center.DeliverPending(ctx))
	for _, event := range []collectionalarm.Event{stateEvent, rateEvent} {
		history, err := center.List(ctx, node, ListFilter{Kind: event.Rule.Kind})
		require.NoError(t, err)
		require.Len(t, history.Items, 1)
		entry := history.Items[0]
		require.Equal(t, event.ID, entry.ID)
		require.Equal(t, event.Value, entry.Value)
		require.Equal(t, event.ObservedState, entry.ObservedState)
		require.Equal(t, notifySent, entry.DeliveryState)
		require.Positive(t, entry.NotifyMessageID)
	}
	var notes []repo.NotifyMessage
	require.NoError(t, store.CommonDB().Find(&notes).Error)
	require.Len(t, notes, 2)
	require.Contains(t, notes[0].Content+notes[1].Content, "状态位")
	require.Contains(t, notes[0].Content+notes[1].Content, "变化率异常")
}

func TestCenterStreamDataQualityAlarmHistoryAndDelivery(t *testing.T) {
	ctx := context.Background()
	store := centerTestStore(t)
	const node = "edge-a"
	center := New(store, func(_ context.Context, nodeID string, binding collectionalarm.Binding, userID int64) (bool, error) {
		return nodeID == node && binding.StreamID == 7 && userID == 1, nil
	})
	kinds := []string{collectionalarm.KindStale, collectionalarm.KindFlat, collectionalarm.KindFrequency}
	_, err := center.PutNotification(ctx, Notification{UserIDs: []string{"1"}, Kinds: kinds, OnOpen: true})
	require.NoError(t, err)
	binding := collectionalarm.Binding{
		StreamID: 7, VersionID: 1, EntryID: "collect", CollectionID: "samples", RecordID: "line-a", Field: "temperature",
	}
	age, tolerance, deviation := 7.0, 20.0, 75.0
	stale, _ := alarmEvents()
	stale.Rule.Kind, stale.Rule.Binding, stale.Rule.DelayMS = collectionalarm.KindStale, binding, 3000
	stale.Reason, stale.Value = "sampleStale", &age
	flat, _ := alarmEvents()
	flat.Rule.Kind, flat.Rule.Binding, flat.Rule.DelayMS = collectionalarm.KindFlat, binding, 3000
	flat.Rule.ExpectedIntervalMS, flat.Reason = 1000, "flatSignal"
	frequency, _ := alarmEvents()
	frequency.Rule.Kind, frequency.Rule.Binding = collectionalarm.KindFrequency, binding
	frequency.Rule.ExpectedIntervalMS, frequency.Rule.FrequencyTolerancePercent = 1000, &tolerance
	frequency.Reason, frequency.Value = "frequencyDeviation", &deviation
	events := []collectionalarm.Event{stale, flat, frequency}
	ids, err := center.Ingest(ctx, node, events)
	require.NoError(t, err)
	require.Equal(t, []string{stale.ID, flat.ID, frequency.ID}, ids)
	require.NoError(t, center.DeliverPending(ctx))
	labels, err := center.alarmLabels("zh-CN")
	require.NoError(t, err)
	for _, event := range events {
		history, err := center.List(ctx, node, ListFilter{Kind: event.Rule.Kind})
		require.NoError(t, err)
		require.Len(t, history.Items, 1)
		entry := history.Items[0]
		require.Equal(t, event.ID, entry.ID)
		require.Equal(t, event.Reason, entry.Reason)
		require.Equal(t, event.Value, entry.Value)
		require.Equal(t, notifySent, entry.DeliveryState)
		var note repo.NotifyMessage
		require.NoError(t, store.CommonDB().First(&note, entry.NotifyMessageID).Error)
		require.NotEmpty(t, labels[event.Rule.Kind])
		require.Contains(t, note.Content, labels[event.Rule.Kind])
	}
}

func TestCenterDefaultNotificationTargetsActiveTier0AcrossNodes(t *testing.T) {
	ctx := context.Background()
	store := centerTestStore(t)
	db := store.CommonDB()
	const tier0ID = 84
	const node = "edge-a"
	require.NoError(t, db.Exec("UPDATE sys_user_info SET user_name = 'previous-admin' WHERE user_name = 'tier0'").Error)
	require.NoError(t, db.Exec("INSERT INTO sys_user_info (user_id, user_name, password, status) VALUES (?, 'tier0', '', 1)", tier0ID).Error)
	require.NoError(t, db.Create(&repo.CollectionAlarmNotification{
		NodeID: node, Revision: 10, Config: json.RawMessage(`{"userIds":["1"],"onOpen":true}`),
	}).Error)
	center := New(store, func(_ context.Context, nodeID string, _ collectionalarm.Binding, userID int64) (bool, error) {
		return (nodeID == node || nodeID == "edge-b") && userID == tier0ID, nil
	})

	config, err := center.GetNotification(ctx)
	require.NoError(t, err)
	require.Zero(t, config.Revision)
	require.Equal(t, []string{strconv.Itoa(tier0ID)}, config.UserIDs)
	require.True(t, config.OnOpen)
	require.False(t, config.OnResolved)
	require.Empty(t, config.Kinds)
	require.Empty(t, config.Severities)
	_, err = repo.NewCollectionAlarmRepo(store).PlatformNotification(ctx)
	require.ErrorIs(t, err, repo.ErrNotFound)
	open, resolved := alarmEvents()
	_, err = center.Ingest(ctx, node, []collectionalarm.Event{open, resolved})
	require.NoError(t, err)
	critical, _ := alarmEvents()
	critical.Rule.Severity = collectionalarm.SeverityCritical
	_, err = center.Ingest(ctx, "edge-b", []collectionalarm.Event{critical})
	require.NoError(t, err)
	require.NoError(t, center.DeliverPending(ctx))
	var inbox []repo.UserMessage
	require.NoError(t, db.Find(&inbox).Error)
	require.Len(t, inbox, 2)
	for _, message := range inbox {
		require.EqualValues(t, tier0ID, message.UserID)
	}
	history, err := center.List(ctx, "edge-b", ListFilter{})
	require.NoError(t, err)
	require.Len(t, history.Items, 1)
	require.Equal(t, critical.ID, history.Items[0].ID)
	require.Equal(t, notifySent, history.Items[0].DeliveryState)
	require.Equal(t, collectionalarm.SeverityCritical, history.Items[0].Rule.Severity)
	record, err := repo.NewCollectionAlarmRepo(store).FindEvent(ctx, node, open.ID)
	require.NoError(t, err)
	require.Equal(t, notifySent, record.NotifyState)
	record, err = repo.NewCollectionAlarmRepo(store).FindEvent(ctx, node, resolved.ID)
	require.NoError(t, err)
	require.Equal(t, notifySkipped, record.NotifyState)

	require.NoError(t, db.Exec("UPDATE sys_user_info SET status = 0 WHERE user_id = ?", tier0ID).Error)
	disabled, err := center.GetNotification(ctx)
	require.NoError(t, err)
	require.Empty(t, disabled.UserIDs)
	require.NoError(t, db.Exec("UPDATE sys_user_info SET status = 1 WHERE user_id = ?", tier0ID).Error)

	config.OnResolved = true
	config, err = center.PutNotification(ctx, config)
	require.NoError(t, err)
	require.EqualValues(t, 1, config.Revision)
	for _, edge := range []string{node, "edge-b"} {
		triggered, recovered := alarmEvents()
		_, err = center.Ingest(ctx, edge, []collectionalarm.Event{triggered, recovered})
		require.NoError(t, err)
		require.NoError(t, center.DeliverPending(ctx))
		require.NoError(t, center.DeliverPending(ctx))
		record, err = repo.NewCollectionAlarmRepo(store).FindEvent(ctx, edge, recovered.ID)
		require.NoError(t, err)
		require.Equal(t, notifySent, record.NotifyState)
	}

	config.UserIDs = nil
	config.Kinds = alarmKinds[:]
	config, err = center.PutNotification(ctx, config)
	require.NoError(t, err)
	require.EqualValues(t, 2, config.Revision)
	require.Len(t, config.Kinds, len(alarmKinds))
	saved, err := center.GetNotification(ctx)
	require.NoError(t, err)
	require.Empty(t, saved.UserIDs)
	muted, _ := alarmEvents()
	_, err = center.Ingest(ctx, "edge-b", []collectionalarm.Event{muted})
	require.NoError(t, err)
	record, err = repo.NewCollectionAlarmRepo(store).FindEvent(ctx, "edge-b", muted.ID)
	require.NoError(t, err)
	require.Equal(t, notifySkipped, record.NotifyState)
}

func TestCenterDeliveryRetriesInOrderAndRechecksRecipients(t *testing.T) {
	ctx := context.Background()
	store := centerTestStore(t)
	db := store.CommonDB()
	require.NoError(t, db.Exec("INSERT INTO sys_user_info (user_id, user_name, password) VALUES (2, 'not-authorized', '')").Error)
	groups := repo.NewUserGroupRepo(db)
	group, err := groups.Create(ctx, "Alarm operators", "", 1)
	require.NoError(t, err)
	require.NoError(t, groups.ReplaceMembers(ctx, group.ID, []int64{1, 2}, 1))
	accessError := errors.New("permission source temporarily unavailable")
	accessReady := false
	center := New(store, func(_ context.Context, nodeID string, binding collectionalarm.Binding, userID int64) (bool, error) {
		if !accessReady {
			return false, accessError
		}
		return nodeID == "edge-a" && binding.SourceID == 7 && userID == 1, nil
	})
	config := Notification{UserIDs: []string{"1"}, GroupIDs: []string{strconv.FormatInt(group.ID, 10)}, OnOpen: true, OnResolved: true}
	stored, err := center.PutNotification(ctx, config)
	require.NoError(t, err)
	require.Equal(t, int64(1), stored.Revision)
	_, err = center.PutNotification(ctx, config)
	require.ErrorIs(t, err, repo.ErrConflict)
	open, resolved := alarmEvents()
	ids, err := center.Ingest(ctx, "edge-a", []collectionalarm.Event{resolved, open})
	require.NoError(t, err)
	require.Equal(t, []string{resolved.ID, open.ID}, ids)
	require.ErrorIs(t, center.DeliverPending(ctx), accessError)
	var notes []repo.NotifyMessage
	require.NoError(t, db.Find(&notes).Error)
	require.Empty(t, notes)
	require.NoError(t, db.Model(&repo.CollectionAlarmEvent{}).Where("event_id = ?", open.ID).Update("notify_after", 0).Error)
	accessReady = true
	require.NoError(t, center.DeliverPending(ctx))
	require.NoError(t, db.Order("id").Find(&notes).Error)
	require.Len(t, notes, 1)
	require.Equal(t, "采集告警触发", notes[0].Title)
	require.Contains(t, notes[0].Link, "instanceId="+open.InstanceID)
	require.NoError(t, center.DeliverPending(ctx))
	_, err = center.Ingest(ctx, "edge-a", []collectionalarm.Event{open, resolved})
	require.NoError(t, err)
	require.NoError(t, center.DeliverPending(ctx))
	require.NoError(t, db.Order("id").Find(&notes).Error)
	require.Len(t, notes, 2)
	require.Equal(t, "采集告警恢复", notes[1].Title)
	var recipients []repo.UserMessage
	require.NoError(t, db.Find(&recipients).Error)
	require.Len(t, recipients, 2)
	for _, recipient := range recipients {
		require.Equal(t, int64(1), recipient.UserID)
	}
	result, err := center.List(ctx, "edge-a", ListFilter{InstanceID: open.InstanceID})
	require.NoError(t, err)
	require.Len(t, result.Items, 1)
	require.Equal(t, notifySent, result.Items[0].DeliveryState)
	require.Equal(t, notes[1].ID, result.Items[0].NotifyMessageID)
	adminOpen, adminClose := alarmEvents()
	adminClose.Reason = "ruleDisabled"
	_, err = center.Ingest(ctx, "edge-a", []collectionalarm.Event{adminOpen, adminClose})
	require.NoError(t, err)
	require.NoError(t, center.DeliverPending(ctx))
	require.NoError(t, center.DeliverPending(ctx))
	require.NoError(t, db.Order("id").Find(&notes).Error)
	require.Len(t, notes, 3)
	require.Equal(t, "采集告警触发", notes[2].Title)
}

func TestCenterNotificationAfterEdgeReconnect(t *testing.T) {
	ctx := context.Background()
	store := centerTestStore(t)
	const nodeID = "edge-a"
	center := New(store, func(_ context.Context, node string, binding collectionalarm.Binding, userID int64) (bool, error) {
		return node == nodeID && binding.StreamID == 7 && userID == 1, nil
	})
	config, err := center.GetNotification(ctx)
	require.NoError(t, err)
	require.True(t, config.OnOpen)
	require.False(t, config.OnResolved)
	config.UserIDs = []string{"1"}
	_, err = center.PutNotification(ctx, config)
	require.NoError(t, err)

	root := t.TempDir()
	rulesDir, eventsDir := filepath.Join(root, "rules"), filepath.Join(root, "events")
	edge, err := collectionalarm.OpenWithEventDirectory(rulesDir, eventsDir)
	require.NoError(t, err)
	target := "center:" + nodeID
	require.NoError(t, edge.SetTarget(target))
	high := 80.0
	rule, err := edge.Put(collectionalarm.Rule{
		ID: "temperature", Kind: collectionalarm.KindThreshold,
		Enabled: true, Severity: collectionalarm.SeverityWarning, High: &high,
		Binding: collectionalarm.Binding{
			StreamID: 7, VersionID: 1, EntryID: "collect",
			CollectionID: "samples", RecordID: "line-a", Field: "temperature",
		},
	}, 0)
	require.NoError(t, err)
	worker, stop := context.WithCancel(ctx)
	t.Cleanup(stop)
	edge.Start(worker)

	// 离线时先触发，再恢复。重启 Edge 后从事件目录补传两条状态变化。
	binding := rule.Binding
	binding.Field = ""
	edge.ObserveSample(binding, map[string]any{"temperature": 85}, "Good", time.Now())
	require.Eventually(t, func() bool { return len(edge.PendingFor(target, 2)) == 1 }, 3*time.Second, 10*time.Millisecond)
	edge.ObserveSample(binding, map[string]any{"temperature": 75}, "Good", time.Now())
	require.Eventually(t, func() bool { return len(edge.PendingFor(target, 2)) == 2 }, 3*time.Second, 10*time.Millisecond)
	stop()
	reopened, err := collectionalarm.OpenWithEventDirectory(rulesDir, eventsDir)
	require.NoError(t, err)
	batch := reopened.PendingFor(target, 2)
	require.Len(t, batch, 2)
	require.Equal(t, collectionalarm.StateOpen, batch[0].State)
	require.Equal(t, collectionalarm.StateResolved, batch[1].State)

	// 模拟中心成功提交但首次回执丢失。重复提交只产生一封触发消息。
	firstReceipt, err := center.Ingest(ctx, nodeID, batch)
	require.NoError(t, err)
	require.NoError(t, center.DeliverPending(ctx))
	retryReceipt, err := center.Ingest(ctx, nodeID, reopened.PendingFor(target, 2))
	require.NoError(t, err)
	require.Equal(t, firstReceipt, retryReceipt)
	require.NoError(t, reopened.AcknowledgeEvents(retryReceipt))
	require.Empty(t, reopened.PendingFor(target, 2))
	require.NoError(t, center.DeliverPending(ctx))

	var notes []repo.NotifyMessage
	require.NoError(t, store.CommonDB().Find(&notes).Error)
	require.Len(t, notes, 1)
	require.Equal(t, "采集告警触发", notes[0].Title)
	messageLink, err := url.Parse(notes[0].Link)
	require.NoError(t, err)
	require.Equal(t, "/edge-connection/nodes/"+nodeID, messageLink.Path)
	require.Equal(t, batch[0].InstanceID, messageLink.Query().Get("instanceId"))
	record, err := center.List(ctx, nodeID, ListFilter{InstanceID: batch[0].InstanceID})
	require.NoError(t, err)
	require.Len(t, record.Items, 1)
	require.Equal(t, collectionalarm.StateResolved, record.Items[0].State)
	require.Equal(t, notifySent, record.Items[0].DeliveryState)
	require.Equal(t, notes[0].ID, record.Items[0].NotifyMessageID)
}

func TestCenterDeliveryRollsBackMessageIfCompletionFails(t *testing.T) {
	ctx := context.Background()
	store := centerTestStore(t)
	db := store.CommonDB()
	center := New(store, func(_ context.Context, nodeID string, binding collectionalarm.Binding, userID int64) (bool, error) {
		return nodeID == "edge-a" && binding.SourceID == 7 && userID == 1, nil
	})
	_, err := center.PutNotification(ctx, Notification{UserIDs: []string{"1"}, OnOpen: true})
	require.NoError(t, err)
	open, _ := alarmEvents()
	_, err = center.Ingest(ctx, "edge-a", []collectionalarm.Event{open})
	require.NoError(t, err)
	require.NoError(t, db.Exec(`
CREATE FUNCTION fail_alarm_notification_completion() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.notify_state = 'sent' THEN
        RAISE EXCEPTION 'fixture rejected alarm notification completion';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER fail_alarm_notification_completion BEFORE UPDATE ON fleet_collection_alarm_event
    FOR EACH ROW EXECUTE FUNCTION fail_alarm_notification_completion();`).Error)
	require.ErrorContains(t, center.DeliverPending(ctx), "fixture rejected alarm notification completion")
	var notifications int64
	require.NoError(t, db.Model(&repo.NotifyMessage{}).Count(&notifications).Error)
	require.Zero(t, notifications)
	var recipients int64
	require.NoError(t, db.Model(&repo.UserMessage{}).Count(&recipients).Error)
	require.Zero(t, recipients)
	saved, err := repo.NewCollectionAlarmRepo(store).FindEvent(ctx, "edge-a", open.ID)
	require.NoError(t, err)
	require.Equal(t, notifyPending, saved.NotifyState)
	require.Zero(t, saved.NotifyMessageID)

	require.NoError(t, db.Exec("DROP TRIGGER fail_alarm_notification_completion ON fleet_collection_alarm_event").Error)
	require.NoError(t, db.Model(&repo.CollectionAlarmEvent{}).Where("event_id = ?", open.ID).Update("notify_after", 0).Error)
	require.NoError(t, center.DeliverPending(ctx))
	require.NoError(t, center.DeliverPending(ctx))
	require.NoError(t, db.Model(&repo.NotifyMessage{}).Count(&notifications).Error)
	require.EqualValues(t, 1, notifications)
	require.NoError(t, db.Model(&repo.UserMessage{}).Count(&recipients).Error)
	require.EqualValues(t, 1, recipients)
}

func centerTestStore(t *testing.T) *repo.Store {
	t.Helper()
	t.Chdir("../../..")
	t.Setenv("LANGUAGE", "zh-CN")
	ctx := context.Background()
	shared, _ := testkit.NewTestDB(t)
	require.Same(t, shared.CommonDB(), shared.UnsDB())
	require.False(t, shared.CommonDB().Migrator().HasTable(&repo.CollectionAlarmRecord{}))
	require.NoError(t, shared.MigrateCollectionAlarmCenter(ctx))
	require.NoError(t, shared.MigrateCollectionAlarmCenter(ctx))
	return shared
}

func TestCenterMigrationSupportsAliasedAndSplitSink(t *testing.T) {
	ctx := context.Background()
	common, commonDSN := testkit.NewTestDB(t)
	require.False(t, common.CommonDB().Migrator().HasTable(&repo.CollectionAlarmRecord{}))

	alias, err := url.Parse(commonDSN)
	require.NoError(t, err)
	params := alias.Query()
	params.Set("application_name", "alarm_center_alias_test")
	alias.RawQuery = params.Encode()
	sameDatabase, err := repo.Open(ctx, config.DatabaseConf{UnsDbUrl: commonDSN, SinkDbUrl: alias.String()})
	require.NoError(t, err)
	t.Cleanup(sameDatabase.Close)
	require.NotSame(t, sameDatabase.CommonDB(), sameDatabase.UnsDB())
	require.NoError(t, sameDatabase.MigrateCollectionAlarmCenter(ctx))
	open, _ := alarmEvents()
	_, err = New(sameDatabase, nil).Ingest(ctx, "edge-a", []collectionalarm.Event{open})
	require.NoError(t, err)

	_, sinkDSN := testkit.NewTestDB(t)
	host, err := repo.Open(ctx, config.DatabaseConf{UnsDbUrl: commonDSN, SinkDbUrl: sinkDSN})
	require.NoError(t, err)
	t.Cleanup(host.Close)
	require.NoError(t, host.MigrateCollectionAlarmCenter(ctx))
	require.NoError(t, host.MigrateCollectionAlarmCenter(ctx))
	require.True(t, host.CommonDB().Migrator().HasTable(&repo.CollectionAlarmRecord{}))
	require.False(t, host.UnsDB().Migrator().HasTable(&repo.CollectionAlarmRecord{}))
	result, err := New(host, nil).List(ctx, "edge-a", ListFilter{InstanceID: open.ID})
	require.NoError(t, err)
	require.Len(t, result.Items, 1)
	require.Equal(t, open.ID, result.Items[0].ID)
}

func alarmEvents() (collectionalarm.Event, collectionalarm.Event) {
	open := collectionalarm.Event{
		ID: uuid.NewString(), State: collectionalarm.StateOpen, Target: "center", Reason: "watch-failed",
		Sequence: 1, OccurredAt: time.Now().UnixMilli(),
		Rule: collectionalarm.Rule{ID: uuid.NewString(), Revision: 1, Kind: collectionalarm.KindSourceWatch,
			Enabled: true, Severity: collectionalarm.SeverityWarning, Binding: collectionalarm.Binding{SourceID: 7}},
	}
	open.InstanceID = open.ID
	resolved := open
	resolved.ID, resolved.State, resolved.Sequence = uuid.NewString(), collectionalarm.StateResolved, 2
	resolved.OccurredAt++
	resolved.Reason = "watch-recovered"
	return open, resolved
}

func TestPointAlarmRecipientsScopedAcrossRulesAndDirectories(t *testing.T) {
	ctx := context.Background()
	store := centerTestStore(t)
	db := store.CommonDB()
	require.NoError(t, db.Exec("INSERT INTO sys_user_info (user_id,user_name,password,status) VALUES (22,'operator','',1)").Error)
	require.NoError(t, db.Exec("INSERT INTO sys_user_group (id,group_name) VALUES (345,'operators')").Error)
	require.NoError(t, db.Exec("INSERT INTO sys_user_group_member (group_id,user_id) VALUES (345,22)").Error)
	center := New(store, func(_ context.Context, _ string, _ collectionalarm.Binding, id int64) (bool, error) {
		return id == 22, nil
	})
	event, _ := alarmEvents()
	event.Rule.Kind = collectionalarm.KindQuality
	event.Rule.Binding = collectionalarm.Binding{StreamID: 7, VersionID: 8, EntryID: "collect", CollectionID: "c", RecordID: "p"}
	selection := &collectionalarm.Recipients{Mode: "custom", UserIDs: []string{"22"}, GroupIDs: []string{"345"}}
	local, err := PrepareAudience(ctx, "", event.Rule, selection)
	require.NoError(t, err)
	remote, err := PrepareAudience(ctx, "edge", event.Rule, &collectionalarm.Recipients{Mode: "custom", GroupIDs: selection.GroupIDs})
	require.NoError(t, err)
	require.NotEqual(t, *local, *remote)
	event.Rule.LocalAudience = *local
	en := "en-US"
	_, err = repo.NewUserConfigRepo(db).UpdateUserConfig(ctx, 22, nil, &en)
	require.NoError(t, err)
	require.NoError(t, center.DeliverLocal(ctx, event))
	require.NoError(t, center.DeliverLocal(ctx, event))
	var count int64
	require.NoError(t, db.Model(&repo.UserMessage{}).Where("user_id = ?", 22).Count(&count).Error)
	require.EqualValues(t, 1, count)
	var localMessage repo.NotifyMessage
	require.NoError(t, db.First(&localMessage).Error)
	require.Equal(t, "Acquisition alarm triggered", localMessage.Title)
	require.Equal(t, "p · Bad sample quality", localMessage.Content)
	require.Contains(t, localMessage.Link, "alarmInstanceId="+event.ID)
	filter := ListFilter{StreamID: 7, InstanceID: event.ID}
	list, err := center.ListLocal(ctx, filter)
	require.NoError(t, err)
	require.Len(t, list.Items, 1)
	require.Zero(t, list.Items[0].AcknowledgedAt)
	require.Empty(t, list.Items[0].Rule.LocalAudience)
	require.Equal(t, notifySent, list.Items[0].DeliveryState)
	_, err = center.AcknowledgeLocal(ctx, 8, event.ID, 22)
	require.ErrorIs(t, err, repo.ErrNotFound)
	acked, err := center.AcknowledgeLocal(ctx, 7, event.ID, 22)
	require.NoError(t, err)
	require.Equal(t, collectionalarm.StateOpen, acked.State)
	require.Positive(t, acked.AcknowledgedAt)
	resolvedEvent := event
	resolvedEvent.ID = uuid.NewString()
	resolvedEvent.State = collectionalarm.StateResolved
	resolvedEvent.OccurredAt += 5000
	resolvedEvent.Reason = "recovered"
	require.NoError(t, center.DeliverLocal(ctx, resolvedEvent))
	require.NoError(t, center.DeliverLocal(ctx, resolvedEvent))
	require.NoError(t, center.DeliverLocal(ctx, event))
	closed, err := center.AcknowledgeLocal(ctx, 7, event.ID, 33)
	require.NoError(t, err)
	require.Equal(t, collectionalarm.StateResolved, closed.State)
	require.Equal(t, acked.AcknowledgedAt, closed.AcknowledgedAt)
	require.EqualValues(t, 22, closed.AcknowledgedBy)
	require.Equal(t, event.OccurredAt, closed.OpenedAt)
	require.Equal(t, resolvedEvent.OccurredAt, closed.ResolvedAt)
	require.NoError(t, db.Model(&repo.UserMessage{}).Where("user_id = ?", 22).Count(&count).Error)
	require.EqualValues(t, 1, count)
	event.Rule.LocalAudience = ""
	event.Rule.FleetAudience = *remote
	filters := Notification{OnOpen: true}
	ids, err := center.authorizedRecipients(ctx, "edge", event, filters)
	require.NoError(t, err)
	require.Equal(t, []int64{22}, ids)
	_, err = center.PutNotification(ctx, filters)
	require.NoError(t, err)
	_, err = center.Ingest(ctx, "edge", []collectionalarm.Event{event})
	require.NoError(t, err)
	require.NoError(t, center.DeliverPending(ctx))
	require.NoError(t, db.Model(&repo.UserMessage{}).Where("user_id = ?", 22).Count(&count).Error)
	require.EqualValues(t, 2, count)
	ids, err = center.authorizedRecipients(ctx, "another-edge", event, filters)
	require.NoError(t, err)
	require.Empty(t, ids)
	filters.OnOpen = false
	ids, err = center.authorizedRecipients(ctx, "edge", event, filters)
	require.NoError(t, err)
	require.Empty(t, ids)
	filters.OnOpen = true
	event.Rule.Binding.RecordID = "another-point"
	ids, err = center.authorizedRecipients(ctx, "edge", event, filters)
	require.NoError(t, err)
	require.Empty(t, ids)
	event.Rule.Binding.RecordID = "p"
	require.NoError(t, db.Exec("DELETE FROM sys_user_group_member WHERE group_id=345 AND user_id=22").Error)
	ids, err = center.authorizedRecipients(ctx, "edge", event, filters)
	require.NoError(t, err)
	require.Empty(t, ids)
	event.Rule.FleetAudience = ""
	filters.UserIDs = []string{"22"}
	ids, err = center.authorizedRecipients(ctx, "edge", event, filters)
	require.NoError(t, err)
	require.Equal(t, []int64{22}, ids)
}

// 同一次投递按收件人语言建信，切换偏好仅影响下一次发送。
func TestAlarmLanguageAtDelivery(t *testing.T) {
	ctx := context.Background()
	store := centerTestStore(t)
	db := store.CommonDB()
	require.NoError(t, db.Exec("INSERT INTO sys_user_info (user_id,user_name,password,status) VALUES (22,'operator','',1),(23,'operator-ja','',1)").Error)
	cfg := repo.NewUserConfigRepo(db)
	en, zh := "en_US", "zh-CN"
	_, err := cfg.UpdateUserConfig(ctx, 22, nil, &en)
	require.NoError(t, err)
	ja := "ja"
	_, err = cfg.UpdateUserConfig(ctx, 23, nil, &ja)
	require.NoError(t, err)
	center := New(store, func(context.Context, string, collectionalarm.Binding, int64) (bool, error) { return true, nil })
	_, err = center.PutNotification(ctx, Notification{UserIDs: []string{"1", "22", "23"}, OnOpen: true, OnResolved: true})
	require.NoError(t, err)
	open, resolved := alarmEvents()
	_, err = center.Ingest(ctx, "edge-01", []collectionalarm.Event{open})
	require.NoError(t, err)
	require.NoError(t, center.DeliverPending(ctx))
	_, err = cfg.UpdateUserConfig(ctx, 22, nil, &zh)
	require.NoError(t, err)
	_, err = center.Ingest(ctx, "edge-01", []collectionalarm.Event{resolved})
	require.NoError(t, err)
	require.NoError(t, center.DeliverPending(ctx))
	require.NoError(t, center.DeliverPending(ctx))
	type delivery struct {
		UserID               int64
		Title, Content, Link string
		MessageID            int64
	}
	var rows []delivery
	require.NoError(t, db.Raw("SELECT um.user_id, um.message_id, m.title,m.content,m.link FROM sys_user_message um JOIN sys_notify_message m ON m.id=um.message_id ORDER BY um.user_id,m.id").Scan(&rows).Error)
	require.Len(t, rows, 6)
	require.Equal(t, "采集告警触发", rows[0].Title)
	require.Equal(t, "Acquisition alarm triggered", rows[2].Title)
	require.Equal(t, "Site edge-01 · Source session or subscription failure · "+time.UnixMilli(open.OccurredAt).UTC().Format(time.RFC3339), rows[2].Content)
	require.Equal(t, rows[0].Link, rows[2].Link)
	require.Equal(t, "采集告警恢复", rows[3].Title)
	require.Equal(t, rows[1].MessageID, rows[3].MessageID)
	require.EqualValues(t, 23, rows[4].UserID)
	require.Equal(t, "データ収集アラームが発生しました", rows[4].Title)
	require.Equal(t, "データ収集アラームが復旧しました", rows[5].Title)
}

func TestCenterListRecordAccessFilteringAndPagination(t *testing.T) {
	ctx := context.Background()
	store := centerTestStore(t)
	center := New(store, nil)
	const node = "edge-access"

	sourceWatch, _ := alarmEvents()
	sourceWatch.Rule.Kind = collectionalarm.KindSourceWatch
	sourceWatch.Rule.Binding = collectionalarm.Binding{SourceID: 7}

	sourceQuality, _ := alarmEvents()
	sourceQuality.Rule.Kind = collectionalarm.KindQuality
	sourceQuality.Rule.Binding = collectionalarm.Binding{SourceID: 7, ResourceRef: "opcua:ns=2;s=temp"}

	visibleStream, _ := alarmEvents()
	visibleStream.Rule.Kind = collectionalarm.KindStreamExecution
	visibleStream.Rule.Binding = collectionalarm.Binding{StreamID: 101}

	hiddenStream, _ := alarmEvents()
	hiddenStream.Rule.Kind = collectionalarm.KindQuality
	hiddenStream.Rule.Binding = collectionalarm.Binding{
		SourceID: 7, StreamID: 202, CollectionID: "col", RecordID: "rec",
	}

	_, err := center.Ingest(ctx, node, []collectionalarm.Event{sourceWatch, sourceQuality, visibleStream, hiddenStream})
	require.NoError(t, err)

	got, err := center.Record(ctx, node, hiddenStream.InstanceID)
	require.NoError(t, err)
	streamID, sourceID := got.Rule.Owner()
	require.EqualValues(t, 202, streamID)
	require.Zero(t, sourceID)
	_, err = center.Record(ctx, node, "missing-instance")
	require.ErrorIs(t, err, repo.ErrNotFound)

	_, err = center.Acknowledge(ctx, node, sourceWatch.InstanceID, 1)
	require.NoError(t, err)
	acknowledged := false
	filter := ListFilter{Size: 1, State: collectionalarm.StateOpen, Acknowledged: &acknowledged,
		Access: &RecordAccess{Streams: true, Sources: true, HiddenStreamIDs: []string{"202"}}}
	outstanding, err := center.List(ctx, node, filter)
	require.NoError(t, err)
	require.EqualValues(t, 2, outstanding.Total)
	require.Len(t, outstanding.Items, 1)
	filter.Search = "TEMP"
	matched, err := center.List(ctx, node, filter)
	require.NoError(t, err)
	require.EqualValues(t, 1, matched.Total)
	require.Equal(t, sourceQuality.InstanceID, matched.Items[0].InstanceID)
	acknowledged = true
	filter.Search = ""
	confirmed, err := center.List(ctx, node, filter)
	require.NoError(t, err)
	require.EqualValues(t, 1, confirmed.Total)
	require.Equal(t, sourceWatch.InstanceID, confirmed.Items[0].InstanceID)

	bothFiltered, err := center.List(ctx, node, ListFilter{
		Page: 1, Size: 2,
		Access: &RecordAccess{Streams: true, Sources: true, HiddenStreamIDs: []string{"202"}},
	})
	require.NoError(t, err)
	require.EqualValues(t, 3, bothFiltered.Total)
	require.Len(t, bothFiltered.Items, 2)
	page2, err := center.List(ctx, node, ListFilter{
		Page: 2, Size: 2,
		Access: &RecordAccess{Streams: true, Sources: true, HiddenStreamIDs: []string{"202"}},
	})
	require.NoError(t, err)
	require.EqualValues(t, 3, page2.Total)
	require.Len(t, page2.Items, 1)
	seen := make([]string, 0, 3)
	for _, item := range append(bothFiltered.Items, page2.Items...) {
		seen = append(seen, item.InstanceID)
	}
	require.NotContains(t, seen, hiddenStream.InstanceID)
	require.ElementsMatch(t, []string{sourceWatch.InstanceID, sourceQuality.InstanceID, visibleStream.InstanceID}, seen)

	streamsOnly, err := center.List(ctx, node, ListFilter{
		Access: &RecordAccess{Streams: true, Sources: false, HiddenStreamIDs: []string{"202"}},
	})
	require.NoError(t, err)
	require.EqualValues(t, 1, streamsOnly.Total)
	require.Len(t, streamsOnly.Items, 1)
	require.Equal(t, visibleStream.InstanceID, streamsOnly.Items[0].InstanceID)

	sourcesOnly, err := center.List(ctx, node, ListFilter{
		Access: &RecordAccess{Streams: false, Sources: true},
	})
	require.NoError(t, err)
	require.EqualValues(t, 2, sourcesOnly.Total)
	require.ElementsMatch(t, []string{sourceWatch.InstanceID, sourceQuality.InstanceID}, []string{sourcesOnly.Items[0].InstanceID, sourcesOnly.Items[1].InstanceID})

	noneAllowed, err := center.List(ctx, node, ListFilter{
		Access: &RecordAccess{Streams: false, Sources: false},
	})
	require.NoError(t, err)
	require.Zero(t, noneAllowed.Total)
	require.Empty(t, noneAllowed.Items)
}

func TestThresholdNotificationShowsPointAndLimit(t *testing.T) {
	event, _ := alarmEvents()
	high, low, reading := 80., 10., 81.25
	event.Rule.Kind = collectionalarm.KindThreshold
	event.Rule.High, event.Rule.Low, event.Value = &high, &low, &reading
	event.Rule.Binding = collectionalarm.Binding{StreamID: 1, CollectionID: "a", RecordID: "opaque", Field: "value", Unit: "°C"}
	name := pointLabel(event.Rule.Binding, map[string]any{"name": "Outlet temperature"})
	require.Equal(t, "Outlet temperature · 81.25 > 80 °C", inboxMessage("", event, nil, name).Content)
	reading = 8
	require.Equal(t, "Outlet temperature · 8 < 10 °C", inboxMessage("", event, nil, name).Content)
}
