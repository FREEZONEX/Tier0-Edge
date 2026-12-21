package sourcestreamworker_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"backend/internal/config"
	"backend/internal/contextx"
	"backend/internal/domain/dataingest"
	"backend/internal/domain/sourcestream"
	"backend/internal/domain/unsmeta"
	"backend/internal/infra/sourceprotocol"
	"backend/internal/infra/sourcestreamworker"
	"backend/internal/repo"
	"backend/internal/testkit"
	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestSourceEventWritesSampleAndAsyncMQTT(t *testing.T) {
	natsURL, broker := os.Getenv("TEST_SOURCE_NATS_URL"), os.Getenv("TEST_SOURCE_MQTT_URL")
	if natsURL == "" || broker == "" {
		t.Skip("requires isolated NATS and MQTT")
	}
	store, dsn := testkit.NewTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	ctx = contextx.WithSubject(ctx, contextx.Subject{UserID: 1, ResourceKeys: map[string]struct{}{"uns.read": {}, "uns.write": {}, "uns.source": {}, "uns.stream.manage": {}, "uns.stream.execute": {}}})
	sink, err := dataingest.New(ctx, config.DataIngestConf{Enabled: true}, dsn)
	require.NoError(t, err)
	defer sink.Close()
	runtime := sourceprotocol.New()
	runtime.Register(sourcestream.TCP, &sourceprotocol.TCPDriver{})
	service := sourcestream.New(runtime, startExecutor(t, ctx), base64.StdEncoding.EncodeToString(make([]byte, 32)))
	defer service.Close()
	service.SetProgramUNS(nil, sink)
	require.NoError(t, service.StartProgramExecutions(ctx))
	worker, err := sourcestreamworker.Start(ctx, natsURL, service, sink)
	require.NoError(t, err)
	defer worker.Close()
	service.SetAsyncReady(worker.Ready)
	service.SetWatchState(worker.WatchState)
	require.Eventually(t, worker.Ready, 10*time.Second, 50*time.Millisecond)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	connections := make(chan net.Conn, 1)
	go func() {
		p, e := listener.Accept()
		if e != nil {
			return
		}
		_ = p.Close()
		c, e := listener.Accept()
		if e == nil {
			connections <- c
		}
	}()
	in, err := service.CreateSource(ctx, sourcestream.SourceDefinition{Name: "Async event input", Protocol: sourcestream.TCP, Role: sourcestream.ClientRole, Endpoint: "tcp://" + listener.Addr().String(), RuntimeLocation: "local", TCP: &sourcestream.TCPOptions{Framing: "delimiter", DelimiterHex: "0a", MaxFrameBytes: 1024}}, 0)
	require.NoError(t, err)
	inID := in["id"].(int64)
	in, err = testkit.SetLegacySourceState(ctx, service, inID, in["revision"].(int64), "enabled")
	require.NoError(t, err)
	_, err = service.Probe(ctx, inID, nil, 5000)
	require.NoError(t, err)
	topic := "tier0-async-event/" + uuid.NewString()
	out, err := service.CreateSource(ctx, sourcestream.SourceDefinition{Name: "Async event output", Protocol: sourcestream.MQTT, Role: sourcestream.ClientRole, Endpoint: strings.Replace(broker, "tcp://", "mqtt://", 1), RuntimeLocation: "local", MQTT: &sourcestream.MQTTOptions{ClientID: uuid.NewString(), QoS: 0, AsyncPublish: true, PublishTopics: []string{topic}}}, 0)
	require.NoError(t, err)
	outID := out["id"].(int64)
	_, err = service.Probe(ctx, outID, nil, 5000)
	require.NoError(t, err)
	out, err = service.Source(ctx, outID)
	require.NoError(t, err)
	pair, err := unsmeta.New().CreateCollection(ctx, "", unsmeta.Document{Name: "Async event samples", RecordSchema: &unsmeta.Schema{Type: "object"}, SampleSchema: &unsmeta.Schema{Type: "object"}})
	require.NoError(t, err)
	collection := pair["collection"].(repo.UnsMeta).ID
	received := make(chan []byte, 1)
	client := mqtt.NewClient(mqtt.NewClientOptions().AddBroker(broker).SetClientID("async-event-observer-" + uuid.NewString()))
	token := client.Connect()
	require.True(t, token.WaitTimeout(5*time.Second))
	require.NoError(t, token.Error())
	defer client.Disconnect(100)
	token = client.Subscribe(topic, 0, func(_ mqtt.Client, m mqtt.Message) { received <- append([]byte(nil), m.Payload()...) })
	require.True(t, token.WaitTimeout(5*time.Second))
	require.NoError(t, token.Error())
	resource := sourcestream.TCPFramesResource
	code := fmt.Sprintf(`module.exports=api=>{const source=api.sources.use('in');const out=api.sources.use('out');const target=api.uns.use({collectionId:%q,access:'write'});api.stream.onMessage({id:'collect',source,resourceRefs:[%q]},async ctx=>{const value=atob(ctx.input.payload);await target.write({recordId:'point-1',record:{name:'point-1'},sample:{value}});await out.publish(%q,{value});});};`, collection, resource, "mqtt:"+topic)
	def := sourcestream.StreamDefinition{Name: "Async event", Model: sourcestream.ProgramAccess, Script: sourcestream.ScriptDefinition{Code: code, TimeoutMs: 5000}, ProgramSources: []sourcestream.ProgramSourceBinding{{Alias: "in", SourceID: fmt.Sprint(inID), ConfigRevision: in["configRevision"].(int64), Resources: []string{resource}}, {Alias: "out", SourceID: fmt.Sprint(outID), ConfigRevision: out["configRevision"].(int64), Resources: []string{"mqtt:" + topic}}}}
	stream, err := service.SaveStream(ctx, 0, 0, def)
	require.NoError(t, err)
	_, err = service.Deploy(ctx, stream["id"].(int64), stream["revision"].(int64), in["configRevision"].(int64), 0)
	require.NoError(t, err)
	var connection net.Conn
	select {
	case connection = <-connections:
		defer connection.Close()
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	_, err = connection.Write([]byte("42\n"))
	require.NoError(t, err)
	select {
	case payload := <-received:
		var value map[string]any
		require.NoError(t, json.Unmarshal(payload, &value))
		require.Equal(t, "42", value["value"])
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	require.Eventually(t, func() bool {
		var count int64
		return store.UnsDB().Model(&repo.UnsSample{}).Where("collection_id=? AND record_id=?", collection, "point-1").Count(&count).Error == nil && count == 1
	}, 20*time.Second, 50*time.Millisecond)
}
