package fleetlink

import (
	"context"
	"crypto/tls"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReportCarrierUsesPublicOrPinnedEndpoint(t *testing.T) {
	r := Providers()
	for _, tc := range []struct {
		url, local, carrier string
		external            bool
	}{
		{"wss://public.example/mqtt", "mqtts://private.example:8883", "wss", false},
		{"mqtts://public.example:8883", "", "tls", false},
		{"", "wss://site.example/mqtt", "wss", true},
		{"", "mqtts://site.example:8883", "tls", true},
		{"", "mqtt://site.example:1883", "", true},
		{"", "mqtts://private.example:8883", "", false},
	} {
		p, err := r.Select(WSS, WSS, BrokerConfig{Provider: MQTT, URL: tc.url, External: tc.external})
		require.NoError(t, err)
		require.Equal(t, tc.carrier, r.ReportCarrier(p, tc.local))
	}
}

func TestRegistryRejectsInvalidProviders(t *testing.T) {
	data := Provider{Name: "fixture", Channels: DataChannel}
	incomplete := mqttProvider()
	incomplete.ValidCredentials = nil
	for _, registrations := range [][]Provider{
		nil, {incomplete}, {data, data}, {{Name: "auto", Channels: DataChannel}},
		{{Name: "bad/name", Channels: DataChannel}}, {{Name: "missing"}},
		{{Name: "unknown", Channels: Channel(128)}},
		{{Name: HTTPS, Channels: ManagementChannel}},
		{{Name: "no-session", Channels: ReportChannel}},
		{{Name: "incomplete", Channels: ReportChannel, ValidBrokerURL: ValidBrokerURL}},
		{{Name: "upstream", Channels: DataChannel, ValidUpstream: validMQTTUpstream}},
	} {
		_, err := NewRegistry(registrations...)
		require.ErrorIs(t, err, ErrInvalid)
	}
	input := []Provider{data}
	r, err := NewRegistry(input...)
	require.NoError(t, err)
	input[0].Name = "changed"
	r.Entries()[0].Channels = ManagementChannel
	require.True(t, r.Supports("fixture", DataChannel))
	require.False(t, r.Supports("fixture", ManagementChannel))
	require.False(t, Providers().Supports("fixture", DataChannel))
}

func TestRegistryOpensAdditionalReportProvider(t *testing.T) {
	const name, endpoint = "fixture", "fixture://reports"
	ctx, binding := t.Context(), testBinding(WSS)
	control, events := new(recorder), new(recorder)
	var dials []Channel
	fixture := Provider{
		Name: name, Channels: ReportChannel,
		ValidBrokerURL:   func(url string) bool { return url == endpoint },
		ValidCredentials: func(login Broker) bool { return login.ClientID != "" && login.Username != "" },
		IssueBroker: func(url, node, id string) *Broker {
			return &Broker{URL: url, Username: node, ClientID: id}
		},
		IssueSubscriber: func(_ *Hub, url string, ch Channel) Broker {
			require.Equal(t, ReportChannel, ch)
			return Broker{URL: url, Username: "subscriber", ClientID: "local"}
		},
		DialBroker: func(_ context.Context, ch Channel, login Broker, _ *tls.Config, center, node, upstream string) (Transport, error) {
			require.Equal(t, ReportChannel, ch)
			require.Equal(t, binding.Center, center)
			require.Equal(t, binding.Node, node)
			require.Equal(t, node, login.Username)
			require.Empty(t, login.Password, "credential format belongs to the provider")
			require.Empty(t, upstream)
			return events, nil
		},
	}
	r, err := NewRegistry(append(Providers().Entries(), fixture)...)
	require.NoError(t, err)
	plan, err := r.Select(WSS, HTTPS, BrokerConfig{Provider: name, URL: endpoint})
	require.NoError(t, err)
	require.Equal(t, name, plan.Report)
	require.False(t, plan.Valid(), "unregistered peer must reject the plan")
	ticket, err := r.NewPlanTicket(binding, plan)
	require.NoError(t, err)
	login, err := r.SubscriberLogin(new(Hub), BrokerConfig{Provider: name, URL: endpoint}, ReportChannel)
	require.NoError(t, err)
	require.Equal(t, Broker{URL: endpoint, Username: "subscriber", ClientID: "local"}, login)
	require.True(t, r.Matches(ticket, plan))
	require.Equal(t, ticket.ID, ticket.Broker.ClientID)
	dial := func(ctx context.Context, protocol string, channel Channel, login *Broker) (Transport, error) {
		dials = append(dials, channel)
		if channel == ManagementChannel {
			require.Equal(t, WSS, protocol)
			require.Nil(t, login, "report credentials are not management credentials")
			return control, nil
		}
		require.Equal(t, name, protocol)
		require.NotNil(t, login)
		return r.DialBroker(ctx, protocol, channel, *login, nil, binding.Center, binding.Node, "")
	}
	edge, err := r.OpenEdge(ctx, ticket, dial)
	require.NoError(t, err)
	require.Equal(t, []Channel{ManagementChannel}, dials)
	ticket.Broker.URL = "fixture://wrong"
	edge.ready.Store(true)
	require.NoError(t, edge.Report(ctx, []byte("{}")), "a lazy publisher retains the authenticated endpoint")
	require.Equal(t, []Channel{ManagementChannel, ReportChannel}, dials)
	require.Empty(t, control.p.data)
	event, err := edge.decode(events.p, "report")
	require.NoError(t, err)
	require.Equal(t, "event", event.Kind)
	require.JSONEq(t, "{}", string(event.Event))

	require.False(t, r.Matches(ticket, plan))
	_, err = r.OpenEdge(ctx, ticket, dial)
	require.ErrorIs(t, err, ErrInvalid)
	require.Len(t, dials, 2, "ticket must be rejected before dialing")
}

func TestRegistryPolicyAndNoDowngrade(t *testing.T) {
	r := Providers()
	broker := BrokerConfig{Provider: MQTT, URL: "wss://broker.example/mqtt"}
	for _, bad := range []struct {
		management, data string
		broker           BrokerConfig
	}{
		{HTTPS, WSS, broker}, {WSS, MQTT, broker}, {WSS, "unknown", broker},
		{MQTT, WSS, BrokerConfig{}}, {WSS, HTTPS, BrokerConfig{Provider: "unknown"}},
		{WSS, WSS, BrokerConfig{Provider: MQTT, URL: "ws://broker"}},
		{WSS, WSS, BrokerConfig{Provider: WSS, URL: broker.URL}},
	} {
		_, err := r.Select(bad.management, bad.data, bad.broker)
		require.ErrorIs(t, err, ErrInvalid)
	}
	plan, err := r.Select(WSS, "auto", broker)
	require.NoError(t, err)
	require.Equal(t, Plan{Version: PlanVersion, Management: WSS, Report: MQTT, Data: WSS, BrokerURL: broker.URL}, plan)
	without, err := r.Select(WSS, "", BrokerConfig{})
	require.NoError(t, err)
	require.Equal(t, WSS, without.Report)
	for _, mutate := range []func(*Plan){
		func(p *Plan) { p.Report = "unknown" },
		func(p *Plan) { p.Data = MQTT },
		func(p *Plan) { p.External = true },
		func(p *Plan) { p.BrokerURL = "" },
		func(p *Plan) { p.Management = MQTT; p.Report = WSS; p.BrokerURL = "" },
	} {
		bad := plan
		mutate(&bad)
		require.False(t, r.Valid(bad))
	}
	for _, raw := range []string{"", "auto", HTTPS} {
		require.True(t, LegacyDataPreference(raw))
	}
	for _, raw := range []string{WSS, MQTT, "unknown"} {
		require.False(t, LegacyDataPreference(raw))
	}
}

func TestBrokerUpstreamIsPrivate(t *testing.T) {
	r := Providers()
	for _, raw := range []string{"ws://broker:8083/mqtt", "wss://broker/mqtt"} {
		require.True(t, r.ValidBrokerUpstream(MQTT, raw))
		require.False(t, r.ValidBrokerUpstream(WSS, raw))
	}
	for _, raw := range []string{"", "mqtts://broker", "ws://user@broker", "ws://broker/mqtt?", "ws://broker?x=1", "ws://broker#x", "ws://broker#", "ws://broker:0", "ws://broker:", "ws://broker:65536"} {
		require.False(t, r.ValidBrokerUpstream(MQTT, raw))
	}
	login := newBroker("wss://broker.example/mqtt", "center", "id")
	for _, channel := range []Channel{ManagementChannel, ReportChannel, DataChannel} {
		_, err := r.DialBroker(t.Context(), MQTT, channel, *login, nil, "center", "edge", "ws://broker/mqtt")
		require.ErrorIs(t, err, ErrInvalid)
	}
}

func TestManagedSubscriberCredentialScope(t *testing.T) {
	r := Providers()
	h := new(Hub)
	cfg := BrokerConfig{Provider: MQTT, URL: "wss://broker.example/mqtt"}
	login, err := r.SubscriberLogin(h, cfg, ReportChannel)
	require.NoError(t, err)
	require.True(t, h.Authenticate(login.Username, login.Password, login.ClientID))
	require.True(t, h.Authorize("center", login.Username, login.ClientID, topic("center", "+", "report"), "subscribe"))
	require.False(t, h.Authorize("center", login.Username, login.ClientID, topic("center", "+", "up"), "subscribe"))
	for _, invalid := range []BrokerConfig{
		{Provider: MQTT, URL: cfg.URL, External: true},
		{Provider: MQTT, URL: "ws://private.example/mqtt"},
		{Provider: WSS, URL: cfg.URL},
	} {
		_, err = r.SubscriberLogin(h, invalid, ReportChannel)
		require.ErrorIs(t, err, ErrInvalid)
	}
	for _, unsupported := range []Channel{0, DataChannel, ManagementChannel | ReportChannel} {
		_, err = r.SubscriberLogin(h, cfg, unsupported)
		require.ErrorIs(t, err, ErrInvalid)
	}
	require.True(t, h.Authenticate(login.Username, login.Password, login.ClientID), "refused requests cannot rotate a valid identity")
	changed, err := r.SubscriberLogin(h, cfg, ManagementChannel)
	require.NoError(t, err)
	require.False(t, h.Authenticate(login.Username, login.Password, login.ClientID))
	require.True(t, h.Authorize("center", changed.Username, changed.ClientID, topic("center", "+", "up"), "subscribe"))
	h.Close()
	_, err = r.SubscriberLogin(h, cfg, ReportChannel)
	require.Error(t, err)
}
