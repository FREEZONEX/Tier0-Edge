package collectionalarmcenter

// 验证连接器仅按已选的目标投递，默认策略、点位覆盖与各节点的回执互相隔离。
import (
	"strings"
	"testing"

	"backend/internal/domain/collectionalarm"
	"backend/internal/domain/connector"
	"backend/internal/repo"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func alarmConnector(t *testing.T, service *connector.Service, name, kind string) connector.Option {
	t.Helper()
	dest, err := service.Save(t.Context(), connector.SaveInput{
		Option: connector.Option{Name: name, Kind: kind}, Enabled: true,
		Config: connector.Config{URL: "https://example.invalid/"},
	})
	require.NoError(t, err)
	return dest
}

func requireAlarmDeliveries(t *testing.T, service *connector.Service, expected ...string) {
	t.Helper()
	history, err := service.History(t.Context())
	require.NoError(t, err)
	var actual []string
	for _, d := range history {
		require.Equal(t, "alarm", d.Source)
		require.Equal(t, "pending", d.Status)
		actual = append(actual, d.ConnectorID)
	}
	require.ElementsMatch(t, expected, actual)
}

func alarmPointEvents() (collectionalarm.Event, collectionalarm.Event) {
	open, resolved := alarmEvents()
	open.Rule.Kind = collectionalarm.KindQuality
	open.Rule.Binding = collectionalarm.Binding{StreamID: 7, VersionID: 8, EntryID: "collect", CollectionID: "c", RecordID: "p"}
	resolved.Rule = open.Rule
	return open, resolved
}

func TestConnectorAlarmReceipt(t *testing.T) {
	ctx := t.Context()
	store := centerTestStore(t)
	center := New(store, nil)
	svc := connector.New(store, strings.Repeat("ab", 32))
	center.SetConnectors(svc, true)
	dest := alarmConnector(t, svc, "selected", "slack")
	other := alarmConnector(t, svc, "other", "teams")
	removed := alarmConnector(t, svc, "removed", "discord")
	open, _ := alarmEvents()
	_, err := center.Ingest(ctx, "edge", []collectionalarm.Event{open})
	require.NoError(t, err)
	requireAlarmDeliveries(t, svc)

	cfg, err := center.PutNotification(ctx, Notification{OnOpen: true, ConnectorIDs: []string{dest.ID, dest.ID}})
	require.NoError(t, err)
	saved, err := center.GetNotification(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{dest.ID}, saved.ConnectorIDs)
	open, resolved := alarmEvents()
	for _, node := range []string{"edge", "edge", "another-edge"} {
		_, err = center.Ingest(ctx, node, []collectionalarm.Event{open, resolved})
		require.NoError(t, err)
	}
	requireAlarmDeliveries(t, svc, dest.ID, dest.ID)
	point, _ := alarmPointEvents()
	point.Target = ""
	for range 2 {
		_, err = center.IngestLocal(ctx, []collectionalarm.Event{point})
		require.NoError(t, err)
		require.NoError(t, center.DeliverLocal(ctx, point))
	}
	requireAlarmDeliveries(t, svc, dest.ID, dest.ID, dest.ID)

	cfg.ConnectorIDs = []string{dest.ID, other.ID, removed.ID}
	cfg, err = center.PutNotification(ctx, cfg)
	require.NoError(t, err)
	_, err = svc.Save(ctx, connector.SaveInput{Option: other, Enabled: false})
	require.NoError(t, err)
	require.NoError(t, svc.Delete(ctx, removed.ID, removed.Revision))
	for _, id := range []string{other.ID, removed.ID, uuid.NewString(), "not-an-id"} {
		cfg.ConnectorIDs = []string{id}
		_, err = center.PutNotification(ctx, cfg)
		require.ErrorIs(t, err, repo.ErrInvalidArgument)
		_, err = PrepareAudience(ctx, "", point.Rule, &collectionalarm.Recipients{Mode: "custom", ConnectorIDs: []string{id}})
		require.ErrorIs(t, err, repo.ErrInvalidArgument)
	}
	next, _ := alarmEvents()
	next.Target = ""
	_, err = center.IngestLocal(ctx, []collectionalarm.Event{next})
	require.NoError(t, err)
	requireAlarmDeliveries(t, svc, dest.ID, dest.ID, dest.ID, dest.ID)
}

func TestPointConnectorAudience(t *testing.T) {
	ctx := t.Context()
	store := centerTestStore(t)
	center := New(store, nil)
	svc := connector.New(store, strings.Repeat("ab", 32))
	center.SetConnectors(svc, true)
	inherited := alarmConnector(t, svc, "platform", "teams")
	local := alarmConnector(t, svc, "local", "discord")
	remote := alarmConnector(t, svc, "remote", "slack")
	_, err := center.PutNotification(ctx, Notification{OnOpen: true, OnResolved: true, ConnectorIDs: []string{inherited.ID}})
	require.NoError(t, err)
	open, resolved := alarmPointEvents()
	_, err = PrepareAudience(ctx, "", open.Rule, &collectionalarm.Recipients{Mode: "inherit", ConnectorIDs: []string{local.ID}})
	require.ErrorIs(t, err, repo.ErrInvalidArgument)
	localKey, err := PrepareAudience(ctx, "", open.Rule, &collectionalarm.Recipients{Mode: "custom", ConnectorIDs: []string{local.ID, local.ID}})
	require.NoError(t, err)
	remoteKey, err := PrepareAudience(ctx, "edge", open.Rule, &collectionalarm.Recipients{Mode: "custom", ConnectorIDs: []string{remote.ID}})
	require.NoError(t, err)
	open.Rule.LocalAudience, open.Rule.FleetAudience = *localKey, *remoteKey
	resolved.Rule = open.Rule
	rules := []collectionalarm.Rule{open.Rule}
	require.NoError(t, LoadAudiences(ctx, "", rules))
	require.Equal(t, []string{local.ID}, rules[0].Recipients.ConnectorIDs)
	for range 2 {
		require.NoError(t, center.DeliverLocal(ctx, open))
		require.NoError(t, center.DeliverLocal(ctx, resolved))
	}
	requireAlarmDeliveries(t, svc, local.ID, local.ID)
	open.Rule.LocalAudience, resolved.Rule.LocalAudience = "", ""
	for _, node := range []string{"edge", "other-edge"} {
		_, err = center.Ingest(ctx, node, []collectionalarm.Event{open, resolved})
		require.NoError(t, err)
	}
	requireAlarmDeliveries(t, svc, local.ID, local.ID, remote.ID, remote.ID)

	// User-only overrides also replace the inherited connector selection.
	point, _ := alarmPointEvents()
	onlyUsers, err := PrepareAudience(ctx, "edge", point.Rule, &collectionalarm.Recipients{Mode: "custom", UserIDs: []string{"1"}})
	require.NoError(t, err)
	point.Rule.FleetAudience = *onlyUsers
	_, err = center.Ingest(ctx, "edge", []collectionalarm.Event{point})
	require.NoError(t, err)
	requireAlarmDeliveries(t, svc, local.ID, local.ID, remote.ID, remote.ID)

	center.SetConnectors(svc, false)
	standalone, closed := alarmPointEvents()
	standalone.Rule.LocalAudience, closed.Rule.LocalAudience = *localKey, *localKey
	require.NoError(t, center.DeliverLocal(ctx, standalone))
	require.NoError(t, center.DeliverLocal(ctx, closed))
	requireAlarmDeliveries(t, svc, local.ID, local.ID, remote.ID, remote.ID, local.ID)
}
