package collectionalarmcenter

import (
	"backend/internal/domain/sourcestream"
	"encoding/json"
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

func queuedAlarmMessages(t *testing.T, store *repo.Store, key string, count int) map[int64]connector.Message {
	t.Helper()
	var rows []repo.ConnectorDelivery
	require.NoError(t, store.CommonDB().Find(&rows).Error)
	require.Len(t, rows, count)
	cipher, err := sourcestream.NewCredentialCipher(key)
	require.NoError(t, err)
	messages := map[int64]connector.Message{}
	for _, row := range rows {
		plain, err := cipher.OpenSource("connector:message:"+row.ID, row.SealedMessage)
		require.NoError(t, err)
		var msg connector.Message
		require.NoError(t, json.Unmarshal([]byte(plain.Values["data"]), &msg))
		require.NotContains(t, messages, msg.Timestamp)
		messages[msg.Timestamp] = msg
	}
	return messages
}

func alarmPointEvents() (collectionalarm.Event, collectionalarm.Event) {
	open, resolved := alarmEvents()
	open.Rule.Kind = collectionalarm.KindQuality
	open.Rule.Binding = collectionalarm.Binding{StreamID: 7, VersionID: 8, EntryID: "collect", CollectionID: "c", RecordID: "p"}
	resolved.Rule = open.Rule
	return open, resolved
}

func TestPointConnectorAudience(t *testing.T) {
	ctx := t.Context()
	store := localTestStore(t)
	center := New(store, nil)
	svc := connector.New(store, strings.Repeat("ab", 32))
	center.SetConnectors(svc)
	local := alarmConnector(t, svc, "local", "discord")
	other := alarmConnector(t, svc, "other", "teams")
	open, resolved := alarmPointEvents()
	_, err := PrepareAudience(ctx, "", open.Rule, &collectionalarm.Recipients{Mode: "inherit", ConnectorIDs: []string{local.ID}})
	require.ErrorIs(t, err, repo.ErrInvalidArgument)
	_, err = PrepareAudience(ctx, "", open.Rule, &collectionalarm.Recipients{Mode: "custom", ConnectorIDs: []string{local.ID}, MessageTemplate: "{{unknown}}"})
	require.ErrorIs(t, err, repo.ErrInvalidArgument)
	localKey, err := PrepareAudience(ctx, "", open.Rule, &collectionalarm.Recipients{Mode: "custom", ConnectorIDs: []string{local.ID, local.ID}, TitleTemplate: "Local {{severity}}", MessageTemplate: "Reading {{pointName}}"})
	require.NoError(t, err)
	open.Rule.LocalAudience = *localKey
	resolved.Rule = open.Rule
	rules := []collectionalarm.Rule{open.Rule}
	require.NoError(t, LoadAudiences(ctx, "", rules))
	require.Equal(t, []string{local.ID}, rules[0].Recipients.ConnectorIDs)
	for range 2 {
		require.NoError(t, center.DeliverLocal(ctx, open))
		require.NoError(t, center.DeliverLocal(ctx, resolved))
	}
	requireAlarmDeliveries(t, svc, local.ID)

	msg := queuedAlarmMessages(t, store, strings.Repeat("ab", 32), 1)[open.OccurredAt]
	require.Equal(t, "Local "+open.Rule.Severity, msg.Title)
	require.Equal(t, "Reading "+msg.PointName, msg.Content)
	require.NotEmpty(t, msg.PointName)
	next, _ := alarmPointEvents()
	next.Rule.FleetAudience = *localKey
	require.NoError(t, center.DeliverLocal(ctx, next))
	requireAlarmDeliveries(t, svc, local.ID)
	_, err = svc.Save(ctx, connector.SaveInput{Option: other, Enabled: false})
	require.NoError(t, err)
	require.NoError(t, svc.Delete(ctx, local.ID, local.Revision))
	for _, id := range []string{other.ID, local.ID, uuid.NewString(), "not-an-id"} {
		_, err = PrepareAudience(ctx, "", open.Rule, &collectionalarm.Recipients{Mode: "custom", ConnectorIDs: []string{id}})
		require.ErrorIs(t, err, repo.ErrInvalidArgument)
	}
}
