package collectionalarmcenter

import (
	"context"
	"net/url"
	"testing"
	"time"

	"backend/internal/domain/collectionalarm"
	"backend/internal/repo"
	"backend/internal/testkit"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestLocalAlarmMessagesLinkToTheirLocalResource(t *testing.T) {
	for _, kind := range []string{collectionalarm.KindThreshold, collectionalarm.KindStreamExecution, collectionalarm.KindStreamWrite, collectionalarm.KindSourceWatch} {
		t.Run(kind, func(t *testing.T) {
			event, _ := alarmEvents()
			event.Rule.Kind = kind
			event.Rule.Binding = collectionalarm.Binding{SourceID: 7, StreamID: 9, CollectionID: "samples", RecordID: "line-a", Field: "temperature"}
			message := inboxMessage(event, map[string]string{event.State: "open", kind: "alarm"}, "")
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

func localTestStore(t *testing.T) *repo.Store {
	t.Helper()
	t.Chdir("../../..")
	t.Setenv("LANGUAGE", "zh-CN")
	shared, _ := testkit.NewTestDB(t)
	require.True(t, shared.CommonDB().Migrator().HasTable("point_alarm_audience"))
	require.True(t, shared.CommonDB().Migrator().HasTable("point_alarm_local_receipt"))
	return shared
}

func alarmEvents() (collectionalarm.Event, collectionalarm.Event) {
	open := collectionalarm.Event{
		ID: uuid.NewString(), State: collectionalarm.StateOpen, Reason: "watch-failed",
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
	store := localTestStore(t)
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
	replay := resolvedEvent
	replay.OccurredAt++
	replay.Reason = "ignored-replay"
	require.NoError(t, center.DeliverLocal(ctx, replay))
	require.NoError(t, center.DeliverLocal(ctx, event))
	closed, err := center.AcknowledgeLocal(ctx, 7, event.ID, 33)
	require.NoError(t, err)
	require.Equal(t, collectionalarm.StateResolved, closed.State)
	require.Equal(t, acked.AcknowledgedAt, closed.AcknowledgedAt)
	require.EqualValues(t, 22, closed.AcknowledgedBy)
	require.Equal(t, event.OccurredAt, closed.OpenedAt)
	require.Equal(t, resolvedEvent.OccurredAt, closed.ResolvedAt)
	require.Equal(t, resolvedEvent.Reason, closed.Reason)
	require.NoError(t, db.Model(&repo.UserMessage{}).Where("user_id = ?", 22).Count(&count).Error)
	require.EqualValues(t, 1, count)
	// A different point cannot reuse this audience. A remote key is never applied locally.
	next, _ := alarmPointEvents()
	next.Rule.LocalAudience = *local
	next.Rule.Binding.RecordID = "another-point"
	require.NoError(t, center.DeliverLocal(ctx, next))
	next, _ = alarmPointEvents()
	next.Rule.FleetAudience = *local
	require.NoError(t, center.DeliverLocal(ctx, next))
	denied := New(store, func(context.Context, string, collectionalarm.Binding, int64) (bool, error) { return false, nil })
	next, _ = alarmPointEvents()
	next.Rule.LocalAudience = *local
	require.NoError(t, denied.DeliverLocal(ctx, next))
	require.NoError(t, db.Model(&repo.UserMessage{}).Where("user_id = ?", 22).Count(&count).Error)
	require.EqualValues(t, 1, count)
}

// 同一次投递按收件人语言建信，切换偏好仅影响下一次发送。
func TestAlarmLanguageAtDelivery(t *testing.T) {
	ctx := context.Background()
	store := localTestStore(t)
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
	open, _ := alarmPointEvents()
	key, err := PrepareAudience(ctx, "", open.Rule, &collectionalarm.Recipients{Mode: "custom", UserIDs: []string{"1", "22", "23"}})
	require.NoError(t, err)
	open.Rule.LocalAudience = *key
	require.NoError(t, center.DeliverLocal(ctx, open))
	_, err = cfg.UpdateUserConfig(ctx, 22, nil, &zh)
	require.NoError(t, err)
	next, _ := alarmPointEvents()
	next.Rule.LocalAudience = *key
	require.NoError(t, center.DeliverLocal(ctx, next))
	type delivery struct {
		UserID      int64
		Title, Link string
		MessageID   int64
	}
	var rows []delivery
	require.NoError(t, db.Raw("SELECT um.user_id, um.message_id, m.title,m.link FROM sys_user_message um JOIN sys_notify_message m ON m.id=um.message_id ORDER BY um.user_id,m.id").Scan(&rows).Error)
	require.Len(t, rows, 6)
	require.Equal(t, "采集告警触发", rows[0].Title)
	require.Equal(t, "Acquisition alarm triggered", rows[2].Title)
	require.Equal(t, rows[0].Link, rows[2].Link)
	require.Equal(t, "采集告警触发", rows[3].Title)
	require.Equal(t, rows[1].MessageID, rows[3].MessageID)
	require.EqualValues(t, 23, rows[4].UserID)
	require.Equal(t, "データ収集アラームが発生しました", rows[4].Title)
	require.Equal(t, "データ収集アラームが発生しました", rows[5].Title)
}

func TestThresholdNotificationShowsPointAndLimit(t *testing.T) {
	event, _ := alarmEvents()
	high, low, reading := 80., 10., 81.25
	event.Rule.Kind = collectionalarm.KindThreshold
	event.Rule.High, event.Rule.Low, event.Value = &high, &low, &reading
	event.Rule.Binding = collectionalarm.Binding{StreamID: 1, CollectionID: "a", RecordID: "opaque", Field: "value", Unit: "°C"}
	name := pointLabel(event.Rule.Binding, map[string]any{"name": "Outlet temperature"})
	require.Equal(t, "Outlet temperature · 81.25 > 80 °C", inboxMessage(event, nil, name).Content)
	reading = 8
	require.Equal(t, "Outlet temperature · 8 < 10 °C", inboxMessage(event, nil, name).Content)
}
