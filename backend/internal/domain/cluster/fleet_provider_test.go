package cluster

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"backend/internal/config"
	"backend/internal/fleetlink"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestFleetMissingSocketRoutes(t *testing.T) {
	var status atomic.Int32
	status.Store(http.StatusNotFound)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != fleetlink.Path && r.URL.Path != fleetlink.DataPath {
			http.Error(w, "unexpected route", http.StatusBadRequest)
			return
		}
		http.Error(w, "private upstream response", int(status.Load()))
	}))
	defer server.Close()
	dir := t.TempDir()
	ca := filepath.Join(dir, "ca.pem")
	require.NoError(t, os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600))
	s := &Service{cfg: config.ClusterConf{IdentityDir: dir, TLSCAFile: ca}}
	c := storageConnection{CenterURL: server.URL, NodeID: "edge", RegisteredAt: 1, ManagementTransport: fleetlink.WSS}
	dial := func() error {
		_, err := s.dialManagementWSS(t.Context(), fleetlink.ManagementChannel, sessionTarget{origin: server.URL, session: "00000000-0000-4000-8000-000000000000"})
		s.recordManagementDial(c, err)
		return err
	}
	require.ErrorIs(t, s.managementCheck(c), errWaitingForManagement)
	require.ErrorIs(t, dial(), fleetlink.ErrEndpointNotFound)
	require.ErrorIs(t, s.managementCheck(c), fleetlink.ErrEndpointNotFound)
	other := c
	other.RegisteredAt++
	require.ErrorIs(t, s.managementCheck(other), errWaitingForManagement)
	_, _, err := s.dialStorageWSS(t.Context(), c, "fixture")
	require.ErrorIs(t, err, fleetlink.ErrEndpointNotFound)
	require.NotContains(t, err.Error(), "private upstream response")
	s.recordManagementDial(c, nil)
	require.ErrorIs(t, s.managementCheck(c), errWaitingForManagement)
	status.Store(http.StatusForbidden)
	require.Error(t, dial())
	require.ErrorIs(t, s.managementCheck(c), errWaitingForManagement)
	_, _, err = s.dialStorageWSS(t.Context(), c, "fixture")
	require.ErrorIs(t, err, ErrUnauthorized)
}

func TestFleetProviderExtension(t *testing.T) {
	// Install an independent protocol in a private registry. The normal
	// management and data routes must use its separate factories.
	const name = "fixture"
	wire := fleetlink.Provider{Name: name, Channels: fleetlink.ManagementChannel | fleetlink.ReportChannel | fleetlink.DataChannel}
	reg, err := fleetlink.NewRegistry(append(fleetlink.Providers().Entries(), wire)...)
	require.NoError(t, err)
	stopped := errors.New("fixture disconnected")
	var dials, sends int
	var lifecycle []string
	fake := fleetProvider{
		name: name,
		dial: func(_ *Service, _ context.Context, ch fleetlink.Channel, target sessionTarget) (fleetlink.Transport, error) {
			dials++
			require.Equal(t, fleetlink.ManagementChannel, ch)
			require.Equal(t, "edge", target.node)
			require.NotEmpty(t, target.session)
			return nil, stopped
		},
		data: storageTransport{
			stop:      func(*Service) { lifecycle = append(lifecycle, "stop") },
			closeIdle: func(*Service) { lifecycle = append(lifecycle, "release") },
			send: func(_ *Service, _ context.Context, _ storageConnection, scope, token string, payload []byte, _ int) (json.RawMessage, error) {
				sends++
				require.Equal(t, "storage.target", scope)
				require.Equal(t, "grant", token)
				require.JSONEq(t, "{}", string(payload))
				return json.RawMessage("true"), nil
			}},
	}
	for _, bad := range []fleetProvider{wssProvider(), {name: name, dial: fake.dial}, {name: name, data: fake.data}} {
		_, err := bindFleetProviders(reg, wssProvider(), mqttProvider(), httpsProvider(), bad)
		require.ErrorIs(t, err, ErrInvalid)
	}
	r, err := bindFleetProviders(reg, wssProvider(), mqttProvider(), httpsProvider(), fake)
	require.NoError(t, err)
	s := &Service{cfg: config.ClusterConf{ManagementTransport: name, DataTransport: name}}
	plan, err := r.plan(s.cfg, name, "auto")
	require.NoError(t, err)
	c := storageConnection{CenterType: "enterprise", CenterID: "center", NodeID: "edge", ManagementTransport: name, Channels: plan}
	ticket := fleetlink.Ticket{
		Binding: fleetlink.Binding{Center: c.CenterID, Node: c.NodeID, Mode: name, Installation: "site", Registered: 1},
		ID:      uuid.NewString(), Key: make([]byte, 32), OpenBefore: time.Now().Add(time.Minute).UnixMilli(), Report: plan.Report,
	}
	_, err = r.openEdge(t.Context(), s, c, ticket)
	require.ErrorIs(t, err, stopped, "a failed dial must not trigger a fallback")
	require.Equal(t, 1, dials)
	require.Zero(t, sends)
	data := r.storageRequest(c, "auto", "storage.target")
	require.Equal(t, name, data.name)
	require.NotNil(t, data.send)
	raw, err := data.send(s, t.Context(), c, "storage.target", "grant", []byte("{}"), 128)
	require.NoError(t, err)
	require.Equal(t, "true", string(raw))
	require.Equal(t, 1, sends)
	require.Equal(t, 1, dials)
	r.stopData(s)
	require.Equal(t, []string{"stop"}, lifecycle)
	r.closeIdleData(s)
	require.Equal(t, []string{"stop", "release"}, lifecycle)
	require.Nil(t, enterpriseFleet.storage(c, "auto").send, "the test registry must not mutate production policy")
}

func TestFleetProviderBindingAndReceiptPolicy(t *testing.T) {
	s := &Service{}
	plan, err := s.channelPlan(fleetlink.WSS, "auto")
	require.NoError(t, err)
	c := storageConnection{CenterType: "enterprise", ManagementTransport: fleetlink.WSS, Channels: plan}
	data := s.storageTransport(c)
	require.Equal(t, fleetlink.WSS, data.name)
	require.True(t, data.probe)
	require.Nil(t, data.window)
	require.Nil(t, enterpriseFleet.storageRequest(c, "", "storage.unknown").send)
	require.Nil(t, enterpriseFleet.storageRequest(c, "", FleetHeartbeatScope).send)
	require.Equal(t, fleetlink.HTTPS, enterpriseFleet.storageRequest(c, "", "alarms.ingest").name)
	require.Equal(t, fleetlink.HTTPS, enterpriseFleet.storageRequest(storageConnection{}, "", FleetHeartbeatScope).name)
	s.cfg.DataTransport = fleetlink.HTTPS
	data = s.storageTransport(c)
	require.False(t, data.probe)
	require.NotNil(t, data.window)
	s.cfg.DataTransport = "unknown"
	_, err = s.callStorageConnection(t.Context(), c, "storage.definition", "node", nil)
	require.ErrorIs(t, err, ErrUnauthorized)
	s.cfg.DataTransport = "auto"
	c.Channels.Data = "unknown"
	require.False(t, validStorageChannels(c))
	require.Nil(t, s.storageTransport(c).send)
	c.Channels = plan
	c.ManagementTransport = fleetlink.MQTT
	require.False(t, validStorageChannels(c))
	require.False(t, s.acceptsManagement("unknown"))
	s.cfg.ManagementTransport = fleetlink.WSS
	require.False(t, s.acceptsManagement(fleetlink.MQTT))
	require.False(t, s.acceptsManagement(""))
}

func TestFleetBrokerConfiguration(t *testing.T) {
	const url = "wss://broker.example/mqtt"
	s := &Service{cfg: config.ClusterConf{ManagementMQTTURL: url, ManagedReportUpstream: "ws://broker/mqtt"}}
	require.NoError(t, ValidateFleetTransports(s.cfg))
	plan, err := s.channelPlan(fleetlink.WSS, "auto")
	require.NoError(t, err)
	require.Equal(t, fleetlink.MQTT, plan.Report)
	require.Equal(t, "wss", s.reportCarrier(plan))
	require.True(t, enterpriseFleet.acceptsPlan(s.cfg, plan))
	s.cfg.ManagedReportUpstream += "?"
	require.Error(t, ValidateFleetTransports(s.cfg))
	s.cfg.ManagedReportUpstream = ""
	s.cfg.ManagementMQTTFile = "credentials.json"
	require.False(t, enterpriseFleet.acceptsPlan(s.cfg, plan))
	external, err := s.channelPlan(fleetlink.WSS, "auto")
	require.NoError(t, err)
	require.True(t, external.External)
	require.Empty(t, external.BrokerURL)
	require.True(t, enterpriseFleet.acceptsPlan(s.cfg, external))
	s.cfg.ManagementMQTTFile = ""
	require.False(t, enterpriseFleet.acceptsPlan(s.cfg, external))
	s.cfg.ManagementMQTTURL = "ws://broker"
	require.Error(t, ValidateFleetTransports(s.cfg))
	_, err = s.channelPlan(fleetlink.WSS, "auto")
	require.ErrorIs(t, err, ErrInvalid)
}

func TestFleetConflictingBrokers(t *testing.T) {
	// Configuration order must not decide which broker receives credentials.
	wire, ok := fleetlink.Providers().Lookup(fleetlink.MQTT, fleetlink.ReportChannel)
	require.True(t, ok)
	wire.Name = "fixture"
	reg, err := fleetlink.NewRegistry(append(fleetlink.Providers().Entries(), wire)...)
	require.NoError(t, err)
	other := mqttProvider()
	other.name = wire.Name
	other.broker = func(config.ClusterConf) (string, bool) { return "mqtts://second.example", false }
	r, err := bindFleetProviders(reg, wssProvider(), mqttProvider(), httpsProvider(), other)
	require.NoError(t, err)
	cfg := config.ClusterConf{ManagementMQTTURL: "wss://first.example/mqtt"}
	_, err = r.plan(cfg, fleetlink.WSS, "auto")
	require.ErrorIs(t, err, ErrInvalid)

}
