package sourcestream_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"backend/internal/contextx"
	domain "backend/internal/domain/sourcestream"
	"backend/internal/infra/sourceprotocol"
	"backend/internal/testkit"
	paho "github.com/eclipse/paho.mqtt.golang"
	"github.com/google/uuid"
	"github.com/simonvetter/modbus"
	"github.com/stretchr/testify/require"
)

type edgePushHIDFixture struct {
	protocolFixture
}

func (*edgePushHIDFixture) Watch(ctx context.Context, _ int64, _ domain.RuntimeSource, _ domain.Credential, emit func(domain.SourceInput) error) error {
	domain.ReportWatchReady(ctx, true)
	if err := emit(domain.SourceInput{ResourceRef: domain.HIDTextResource, ReceivedAt: time.Now().UnixMilli(),
		Data: map[string]any{"text": "owned-fixture"}}); err != nil {
		return err
	}
	<-ctx.Done()
	return ctx.Err()
}

func TestEdgeSourceHIDAdapterPushOverTLS(t *testing.T) {
	service, sub, ctx := edgePushTLSFixture(t, &edgePushHIDFixture{})
	definition := domain.SourceDefinition{Name: "edge push hid", Protocol: domain.USBHID, RuntimeLocation: "local",
		Endpoint: "usb-hid://device/1234/5678/12345678"}
	created, err := service.CreateSource(ctx, definition, 0)
	require.NoError(t, err)
	req := domain.EdgeSubscriptionRequest{DeliveryMode: "http-v1", Action: "exchange", ID: fmt.Sprint(created["id"]),
		SubscriptionID: uuid.NewString(), ConfigRevision: created["configRevision"].(int64),
		Resources: []string{domain.HIDTextResource}}
	event := receiveEdgePushEvent(t, service, sub, ctx, req)
	require.JSONEq(t, `{"text":"owned-fixture"}`, string(event.Data))
}

type edgePushModbusRegisters struct {
	modbus.RequestHandler
}

func (edgePushModbusRegisters) HandleHoldingRegisters(req *modbus.HoldingRegistersRequest) ([]uint16, error) {
	if req.UnitId != 7 || req.IsWrite || req.Addr != 0 || req.Quantity != 1 {
		return nil, modbus.ErrIllegalDataAddress
	}
	return []uint16{37}, nil
}

func TestEdgeSourceModbusPushOverTLS(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	endpoint := "tcp://" + listener.Addr().String()
	require.NoError(t, listener.Close())
	server, err := modbus.NewServer(&modbus.ServerConfiguration{URL: endpoint, Timeout: time.Second,
		MaxClients: 2, Logger: log.New(io.Discard, "", 0)}, edgePushModbusRegisters{})
	require.NoError(t, err)
	require.NoError(t, server.Start())
	t.Cleanup(func() { require.NoError(t, server.Stop()) })
	runtime := sourceprotocol.New()
	runtime.Register(domain.ModbusTCP, sourceprotocol.ModbusDriver{})
	service, sub, ctx := edgePushTLSFixture(t, runtime)
	rangeDef := domain.ModbusRange{ID: "temperature", Table: "holding-register", Quantity: 1}
	definition := domain.SourceDefinition{Name: "edge push modbus", Protocol: domain.ModbusTCP, Endpoint: endpoint, RuntimeLocation: "local",
		Modbus: &domain.ModbusOptions{UnitID: 7, PollIntervalMs: 100, Ranges: []domain.ModbusRange{rangeDef}}}
	created, err := service.CreateSource(ctx, definition, 0)
	require.NoError(t, err)
	address := 0
	req := domain.EdgeSubscriptionRequest{DeliveryMode: "http-v1", Action: "exchange", ID: fmt.Sprint(created["id"]),
		SubscriptionID: uuid.NewString(), ConfigRevision: created["configRevision"].(int64), Resources: []string{"modbus:temperature"},
		PollIntervalMs: 100, Ranges: []domain.EdgeSubscriptionRange{{ID: rangeDef.ID, Table: rangeDef.Table, Address: &address, Quantity: 1}}}
	event := receiveEdgePushEvent(t, service, sub, ctx, req)
	var data struct{ Values []uint16 }
	require.NoError(t, json.Unmarshal(event.Data, &data))
	require.Equal(t, []uint16{37}, data.Values)
}

func TestEdgeSourceOPCUAPushOverTLS(t *testing.T) {
	socket, endpoint := os.Getenv("EDGE_TEST_OPCUA_SOCKET"), os.Getenv("EDGE_TEST_OPCUA_ENDPOINT")
	if socket == "" || endpoint == "" {
		t.Skip("isolated OPC UA fixture required")
	}
	runtime := sourceprotocol.New()
	runtime.Register(domain.OPCUA, sourceprotocol.NewOPCUA(socket))
	service, sub, ctx := edgePushTLSFixture(t, runtime)
	definition := domain.SourceDefinition{Name: "edge push opc ua", Protocol: domain.OPCUA, Endpoint: endpoint, RuntimeLocation: "local",
		OPCUA: &domain.OPCUAOptions{SecurityMode: "None", SecurityPolicy: "None", NodeIDs: []string{"ns=1;s=Temperature"}}}
	created, err := service.CreateSource(ctx, definition, 0)
	require.NoError(t, err)
	req := domain.EdgeSubscriptionRequest{DeliveryMode: "http-v1", Action: "exchange", ID: fmt.Sprint(created["id"]),
		SubscriptionID: uuid.NewString(), ConfigRevision: created["configRevision"].(int64),
		Resources: []string{"opcua:ns=1;s=Temperature"}, SamplingIntervalMs: 100}
	event := receiveEdgePushEvent(t, service, sub, ctx, req)
	var data struct{ Value float64 }
	require.NoError(t, json.Unmarshal(event.Data, &data))
	require.Equal(t, 37.0, data.Value)
}

// The device connection and HTTPS are real. The signed Fleet middleware is
// covered separately; this test supplies its authorized subject.
func TestEdgeSourceMQTTPushOverTLS(t *testing.T) {
	broker := os.Getenv("EDGE_TEST_MQTT_URL")
	if broker == "" {
		t.Skip("isolated MQTT fixture required")
	}
	runtime := sourceprotocol.New()
	service, sub, ctx := edgePushTLSFixture(t, runtime)
	topic := "edge-push/" + uuid.NewString()
	opts := paho.NewClientOptions().AddBroker(broker).SetClientID(uuid.NewString()).
		SetUsername(os.Getenv("EDGE_TEST_MQTT_USER")).SetPassword(os.Getenv("EDGE_TEST_MQTT_PASSWORD"))
	pub := paho.NewClient(opts)
	token := pub.Connect()
	require.True(t, token.WaitTimeout(5*time.Second))
	require.NoError(t, token.Error())
	defer pub.Disconnect(50)
	document := domain.SourceDefinition{Name: "edge push", Protocol: domain.MQTT, Endpoint: broker, RuntimeLocation: "local",
		MQTT: &domain.MQTTConnection{ClientID: uuid.NewString(), TopicFilters: []string{topic}}}
	created, err := service.CreateSource(ctx, document, 0)
	require.NoError(t, err)
	id := created["id"].(int64)
	if user := os.Getenv("EDGE_TEST_MQTT_USER"); user != "" {
		created, err = service.SaveCredential(ctx, id, created["revision"].(int64), domain.Credential{
			Kind: "basic", Username: user, Secret: os.Getenv("EDGE_TEST_MQTT_PASSWORD"),
		}, "")
		require.NoError(t, err)
	}
	remote := contextx.WithSubject(ctx, contextx.Subject{FleetTask: &contextx.FleetTaskSubject{NodeID: "center", GrantID: "owner"},
		ResourceKeys: map[string]struct{}{"uns.source": {}}})
	req := domain.EdgeSubscriptionRequest{DeliveryMode: "http-v1", DeliveryToken: "owned-subscription-token", DeliveryExpiresAt: time.Now().Add(90 * time.Second).UnixMilli(), Action: "exchange", ID: fmt.Sprint(id), SubscriptionID: uuid.NewString(),
		ConfigRevision: created["configRevision"].(int64), Resources: []string{"mqtt:" + topic}, QoS: 1}
	var batch domain.EdgeSubscriptionBatch
	require.Eventually(t, func() bool {
		batch, err = service.ExchangeEdgeSubscription(remote, req)
		return err == nil && batch.AcquisitionState == "running"
	}, 8*time.Second, 100*time.Millisecond)
	require.Equal(t, "http-v1", batch.DeliveryMode)
	require.Empty(t, batch.Events)
	token = pub.Publish(topic, 1, false, `{"value":17}`)
	require.True(t, token.WaitTimeout(5*time.Second))
	require.NoError(t, token.Error())
	msg, err := sub.NextMsg(5 * time.Second)
	require.NoError(t, err)
	var event domain.EdgeSubscriptionEvent
	require.NoError(t, json.Unmarshal(msg.Data, &event))
	require.Equal(t, req.SubscriptionID, event.SubscriptionID)
	require.Equal(t, batch.Epoch, event.Epoch)
	require.Equal(t, "mqtt:"+topic, event.ResourceRef)
	require.EqualValues(t, 1, event.Sequence)
	pull := req
	pull.DeliveryMode = ""
	pullBatch, err := service.ExchangeEdgeSubscription(remote, pull)
	require.NoError(t, err, "existing polling subscriptions remain available")
	require.Empty(t, pullBatch.DeliveryMode)
	pull.Action, pull.Epoch = "cancel", pullBatch.Epoch
	_, err = service.ExchangeEdgeSubscription(remote, pull)
	require.NoError(t, err)
	other := contextx.WithSubject(ctx, contextx.Subject{FleetTask: &contextx.FleetTaskSubject{NodeID: "other-center", GrantID: "owner"},
		ResourceKeys: map[string]struct{}{"uns.source": {}}})
	cancelOther := req
	cancelOther.Action, cancelOther.Epoch = "cancel", batch.Epoch
	_, err = service.ExchangeEdgeSubscription(other, cancelOther)
	require.NoError(t, err)
	batch, err = service.ExchangeEdgeSubscription(remote, req)
	require.NoError(t, err)
	require.EqualValues(t, 1, batch.LastSequence)
	require.Empty(t, batch.Events)
	req.Action, req.Epoch = "cancel", batch.Epoch
	_, err = service.ExchangeEdgeSubscription(remote, req)
	require.NoError(t, err)
}

type edgePushHTTPMessage struct{ Data []byte }
type edgePushHTTPEvents struct{ messages chan *edgePushHTTPMessage }

func (e *edgePushHTTPEvents) NextMsg(timeout time.Duration) (*edgePushHTTPMessage, error) {
	select {
	case message := <-e.messages:
		return message, nil
	case <-time.After(timeout):
		return nil, fmt.Errorf("HTTP fixture timeout")
	}
}

func edgePushTLSFixture(t *testing.T, runtime domain.ProtocolRuntime) (*domain.Service, *edgePushHTTPEvents, context.Context) {
	return edgePushHTTPFixture(t, runtime, nil)
}

func edgePushHTTPFixture(t *testing.T, runtime domain.ProtocolRuntime, handler http.HandlerFunc) (*domain.Service, *edgePushHTTPEvents, context.Context) {
	t.Helper()
	testkit.NewTestDB(t)
	sub := &edgePushHTTPEvents{messages: make(chan *edgePushHTTPMessage, 64)}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != domain.EdgeSourceEventsPath || r.Header.Get("Authorization") != "Bearer owned-subscription-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if handler != nil {
			handler(w, r)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, (256<<10)+4097))
		if err != nil || len(body) > (256<<10)+4096 || !json.Valid(body) {
			http.Error(w, "invalid", http.StatusBadRequest)
			return
		}
		select {
		case sub.messages <- &edgePushHTTPMessage{Data: body}:
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(server.Close)
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600))
	service := domain.New(runtime, nil, base64.StdEncoding.EncodeToString(make([]byte, 32)))
	t.Cleanup(service.Close)
	require.NoError(t, service.ConfigureEdgeSourcePush(func(_ context.Context, peer string) (string, error) {
		if peer != "center" {
			return "", domain.ErrForbidden
		}
		return server.URL + domain.EdgeSourceEventsPath, nil
	}, caFile))
	return service, sub, contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1,
		ResourceKeys: map[string]struct{}{"uns.read": {}, "uns.write": {}}})
}

type edgePushControlledWatch struct {
	ctx  context.Context
	emit func(domain.SourceInput) error
}

type edgePushControlledFixture struct {
	protocolFixture
	watches chan edgePushControlledWatch
}

func (f *edgePushControlledFixture) Watch(ctx context.Context, _ int64, _ domain.RuntimeSource, _ domain.Credential, emit func(domain.SourceInput) error) error {
	domain.ReportWatchReady(ctx, true)
	select {
	case f.watches <- edgePushControlledWatch{ctx, emit}:
	case <-ctx.Done():
		return ctx.Err()
	}
	<-ctx.Done()
	return ctx.Err()
}

func edgePushControlledSubscription(t *testing.T, service *domain.Service, ctx context.Context, runtime *edgePushControlledFixture) (domain.EdgeSubscriptionRequest, domain.EdgeSubscriptionBatch, edgePushControlledWatch) {
	t.Helper()
	created, err := service.CreateSource(ctx, domain.SourceDefinition{Name: uuid.NewString(), Protocol: domain.USBHID,
		RuntimeLocation: "local", Endpoint: "usb-hid://device/1234/5678/12345678"}, 0)
	require.NoError(t, err)
	req := domain.EdgeSubscriptionRequest{DeliveryMode: "http-v1", DeliveryToken: "owned-subscription-token",
		DeliveryExpiresAt: time.Now().Add(90 * time.Second).UnixMilli(), Action: "exchange", ID: fmt.Sprint(created["id"]),
		SubscriptionID: uuid.NewString(), ConfigRevision: created["configRevision"].(int64), Resources: []string{domain.HIDTextResource}}
	batch, err := service.ExchangeEdgeSubscription(edgePushRemote(ctx), req)
	require.NoError(t, err)
	select {
	case watch := <-runtime.watches:
		return req, batch, watch
	case <-time.After(5 * time.Second):
		t.Fatal("watch did not start")
		return req, batch, edgePushControlledWatch{}
	}
}

func edgePushRemote(ctx context.Context) context.Context {
	return contextx.WithSubject(ctx, contextx.Subject{FleetTask: &contextx.FleetTaskSubject{NodeID: "center", GrantID: "owner"},
		ResourceKeys: map[string]struct{}{"uns.source": {}}})
}

func TestEdgeSourceHTTPBoundedFairAndOrdered(t *testing.T) {
	runtime := &edgePushControlledFixture{watches: make(chan edgePushControlledWatch, 2)}
	blocked, stopped := make(chan struct{}), make(chan struct{})
	var slowID atomic.Value
	type received struct {
		event      domain.EdgeSubscriptionEvent
		connection string
	}
	fast := make(chan received, 2)
	service, _, ctx := edgePushHTTPFixture(t, runtime, func(w http.ResponseWriter, r *http.Request) {
		var event domain.EdgeSubscriptionEvent
		if json.NewDecoder(r.Body).Decode(&event) != nil {
			w.WriteHeader(400)
			return
		}
		if event.SubscriptionID == slowID.Load() {
			close(blocked)
			<-r.Context().Done()
			close(stopped)
			return
		}
		fast <- received{event, r.RemoteAddr}
		w.WriteHeader(204)
	})
	slowReq, slowBatch, slowWatch := edgePushControlledSubscription(t, service, ctx, runtime)
	slowID.Store(slowReq.SubscriptionID)
	fastReq, _, fastWatch := edgePushControlledSubscription(t, service, ctx, runtime)
	emit := func(watch edgePushControlledWatch, value int) {
		require.NoError(t, watch.emit(domain.SourceInput{ResourceRef: domain.HIDTextResource,
			ReceivedAt: time.Now().UnixMilli(), Data: map[string]any{"text": fmt.Sprint(value)}}))
	}
	emit(slowWatch, 0)
	select {
	case <-blocked:
	case <-time.After(2 * time.Second):
		t.Fatal("slow request did not start")
	}
	for i := range 40 {
		emit(slowWatch, i+1)
	}
	status, err := service.ExchangeEdgeSubscription(edgePushRemote(ctx), slowReq)
	require.NoError(t, err)
	require.EqualValues(t, 41, status.LastSequence)
	require.EqualValues(t, 8, status.Dropped, "one in flight plus 32 queued, incoming overflow dropped")
	var connection string
	for i := range 2 {
		emit(fastWatch, i)
		select {
		case got := <-fast:
			require.Equal(t, fastReq.SubscriptionID, got.event.SubscriptionID)
			require.EqualValues(t, i+1, got.event.Sequence)
			if i == 0 {
				connection = got.connection
			} else {
				require.Equal(t, connection, got.connection, "sequential deliveries reuse the TLS connection")
			}
		case <-time.After(time.Second):
			t.Fatal("slow subscription blocked another subscription")
		}
	}
	slowReq.Action, slowReq.Epoch = "cancel", slowBatch.Epoch
	_, err = service.ExchangeEdgeSubscription(edgePushRemote(ctx), slowReq)
	require.NoError(t, err)
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("cancel did not stop in-flight request")
	}
}

func TestEdgeSourceHTTPRejectsRedirectWithoutRetry(t *testing.T) {
	var leaked, requests atomic.Int32
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked.Add(1)
		w.WriteHeader(204)
	}))
	t.Cleanup(target.Close)
	runtime := &edgePushControlledFixture{watches: make(chan edgePushControlledWatch, 1)}
	service, _, ctx := edgePushHTTPFixture(t, runtime, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Location", target.URL)
		w.WriteHeader(http.StatusTemporaryRedirect)
	})
	req, _, watch := edgePushControlledSubscription(t, service, ctx, runtime)
	require.NoError(t, watch.emit(domain.SourceInput{ResourceRef: domain.HIDTextResource, ReceivedAt: time.Now().UnixMilli(), Data: map[string]any{"text": "one"}}))
	require.Eventually(t, func() bool {
		status, err := service.ExchangeEdgeSubscription(edgePushRemote(ctx), req)
		return err == nil && status.Dropped == 1
	}, 3*time.Second, 20*time.Millisecond)
	require.EqualValues(t, 1, requests.Load())
	require.Zero(t, leaked.Load())
}

func TestEdgeSourceHTTPOptionalConfigurationIsLazy(t *testing.T) {
	service := domain.New(nil, nil, "")
	t.Cleanup(service.Close)
	require.NoError(t, service.ConfigureEdgeSourcePush(func(context.Context, string) (string, error) {
		t.Error("unbound installation resolved a cloud destination")
		return "", domain.ErrForbidden
	}, filepath.Join(t.TempDir(), "optional-ca-not-present.pem")))
}

func TestEdgeSourceHTTPCredentialExpiryAndRenewal(t *testing.T) {
	runtime := &edgePushControlledFixture{watches: make(chan edgePushControlledWatch, 1)}
	service, events, ctx := edgePushTLSFixture(t, runtime)
	req, original, watch := edgePushControlledSubscription(t, service, ctx, runtime)
	bad := req
	bad.DeliveryToken = "token\ninvalid"
	_, err := service.ExchangeEdgeSubscription(edgePushRemote(ctx), bad)
	require.Error(t, err)
	bad.DeliveryToken, bad.DeliveryExpiresAt = req.DeliveryToken, time.Now().Add(-time.Second).UnixMilli()
	_, err = service.ExchangeEdgeSubscription(edgePushRemote(ctx), bad)
	require.Error(t, err)
	req.DeliveryExpiresAt = time.Now().Add(100 * time.Millisecond).UnixMilli()
	_, err = service.ExchangeEdgeSubscription(edgePushRemote(ctx), req)
	require.NoError(t, err)
	time.Sleep(150 * time.Millisecond)
	emit := func() {
		require.NoError(t, watch.emit(domain.SourceInput{ResourceRef: domain.HIDTextResource,
			ReceivedAt: time.Now().UnixMilli(), Data: map[string]any{"text": "value"}}))
	}
	emit()
	req.DeliveryExpiresAt = time.Now().Add(90 * time.Second).UnixMilli()
	renewed, err := service.ExchangeEdgeSubscription(edgePushRemote(ctx), req)
	require.NoError(t, err)
	require.Equal(t, original.Epoch, renewed.Epoch, "credential renewal retains the watch and sequence")
	require.EqualValues(t, 1, renewed.Dropped)
	emit()
	message, err := events.NextMsg(3 * time.Second)
	require.NoError(t, err)
	var event domain.EdgeSubscriptionEvent
	require.NoError(t, json.Unmarshal(message.Data, &event))
	require.EqualValues(t, 2, event.Sequence, "expired event is dropped and never replayed")
	require.Empty(t, runtime.watches)
}

func receiveEdgePushEvent(t *testing.T, service *domain.Service, sub *edgePushHTTPEvents, ctx context.Context, req domain.EdgeSubscriptionRequest) domain.EdgeSubscriptionEvent {
	t.Helper()
	remote := contextx.WithSubject(ctx, contextx.Subject{FleetTask: &contextx.FleetTaskSubject{NodeID: "center", GrantID: "owner"},
		ResourceKeys: map[string]struct{}{"uns.source": {}}})
	req.DeliveryToken, req.DeliveryExpiresAt = "owned-subscription-token", time.Now().Add(90*time.Second).UnixMilli()
	batch, err := service.ExchangeEdgeSubscription(remote, req)
	require.NoError(t, err)
	require.Equal(t, "http-v1", batch.DeliveryMode)
	require.Empty(t, batch.Events)
	msg, err := sub.NextMsg(10 * time.Second)
	require.NoError(t, err)
	var event domain.EdgeSubscriptionEvent
	require.NoError(t, json.Unmarshal(msg.Data, &event))
	require.Equal(t, req.SubscriptionID, event.SubscriptionID)
	require.Equal(t, batch.Epoch, event.Epoch)
	require.Equal(t, req.Resources[0], event.ResourceRef)
	req.Action, req.Epoch = "cancel", batch.Epoch
	_, err = service.ExchangeEdgeSubscription(remote, req)
	require.NoError(t, err)
	return event
}
