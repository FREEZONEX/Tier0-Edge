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
	ticket := testTicket(binding)
	ticket.Report = name
	ticket.Broker = &Broker{URL: endpoint, Username: binding.Node, ClientID: ticket.ID}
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
	login := &Broker{URL: "wss://broker.example/mqtt", Username: "center", ClientID: "id", Password: "fixture"}
	for _, channel := range []Channel{ManagementChannel, ReportChannel, DataChannel} {
		_, err := r.DialBroker(t.Context(), MQTT, channel, *login, nil, "center", "edge", "ws://broker/mqtt")
		require.ErrorIs(t, err, ErrInvalid)
	}
}
