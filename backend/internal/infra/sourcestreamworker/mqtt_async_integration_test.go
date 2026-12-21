package sourcestreamworker_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"backend/internal/contextx"
	"backend/internal/domain/auth"
	"backend/internal/domain/sourcestream"
	"backend/internal/infra/sourceprotocol"
	"backend/internal/repo"
	"backend/internal/testkit"
	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestStreamCallsAsyncMQTTSourceWithRealBroker(t *testing.T) {
	broker := os.Getenv("TEST_SOURCE_MQTT_URL")
	if broker == "" {
		t.Skip("requires dedicated MQTT Broker")
	}
	testkit.NewTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	ctx = contextx.WithSubject(ctx, contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{
		"uns.read": {}, "uns.write": {}, "uns.source": {}, "uns.stream.manage": {}, "uns.stream.execute": {},
	}})
	topic := "tier0-async-test/" + uuid.NewString()
	observed := make(chan []byte, 1)
	client := mqtt.NewClient(mqtt.NewClientOptions().AddBroker(broker).SetClientID("async-observer-" + uuid.NewString()))
	token := client.Connect()
	require.True(t, token.WaitTimeout(5*time.Second))
	require.NoError(t, token.Error())
	defer client.Disconnect(100)
	token = client.Subscribe(topic, 0, func(_ mqtt.Client, message mqtt.Message) { observed <- append([]byte(nil), message.Payload()...) })
	require.True(t, token.WaitTimeout(5*time.Second))
	require.NoError(t, token.Error())
	runtime := sourceprotocol.New()
	service := sourcestream.New(runtime, startExecutor(t, ctx), base64.StdEncoding.EncodeToString(make([]byte, 32)))
	defer service.Close()
	authority := auth.New(ctx, "mqtt-async-integration")
	current, err := authority.ResolveProgramAuthority(ctx, repo.ProgramAuthorityRef{Kind: "user", ID: 1})
	require.NoError(t, err)
	require.True(t, contextx.HasResource(current, "uns.write"))
	require.True(t, contextx.HasResource(current, "uns.stream.execute"))
	service.SetProgramAuthorityResolver(func(check context.Context, ref repo.ProgramAuthorityRef) (contextx.Subject, error) {
		current, err := authority.ResolveProgramAuthority(check, ref)
		if auth.IsUnauthorized(err) {
			return contextx.Subject{}, sourcestream.ErrForbidden
		}
		return current, err
	})
	service.SetAsyncReady(func() bool { return true })
	service.SetWatchState(func(sourcestream.WatchQuery) string { return "ready" })
	require.NoError(t, service.StartProgramExecutions(ctx))
	source, err := service.CreateSource(ctx, sourcestream.SourceDefinition{Name: "Async MQTT integration", Protocol: sourcestream.MQTT, Endpoint: strings.Replace(broker, "tcp://", "mqtt://", 1), RuntimeLocation: "local", MQTT: &sourcestream.MQTTOptions{ClientID: uuid.NewString(), QoS: 0, AsyncPublish: true, PublishTopics: []string{topic}}}, 0)
	require.NoError(t, err)
	sourceID := source["id"].(int64)
	_, err = service.Probe(ctx, sourceID, nil, 5000)
	require.NoError(t, err)
	source, err = service.Source(ctx, sourceID)
	require.NoError(t, err)
	revision := source["configRevision"].(int64)
	code := fmt.Sprintf(`module.exports=api=>{const out=api.sources.use('out');api.stream.onRequest({id:'send'},async ctx=>await out.publish(%q,ctx.input));};`, "mqtt:"+topic)
	def := sourcestream.StreamDefinition{Name: "Async MQTT integration", Model: sourcestream.ProgramAccess, Script: sourcestream.ScriptDefinition{Code: code, TimeoutMs: 5000}, ProgramSources: []sourcestream.ProgramSourceBinding{{Alias: "out", SourceID: fmt.Sprint(sourceID), ConfigRevision: revision, Resources: []string{"mqtt:" + topic}}}}
	stream, err := service.SaveStream(ctx, 0, 0, def)
	require.NoError(t, err)
	stream, err = service.Deploy(ctx, stream["id"].(int64), stream["revision"].(int64), 0, 0)
	require.NoError(t, err)
	result, err := service.InvokeEntry(ctx, stream["id"].(int64), stream["activeVersion"].(int64), "send", "async-integration", map[string]any{"value": 42}, 5000)
	require.NoError(t, err)
	require.Contains(t, fmt.Sprint(result), "accepted")
	select {
	case payload := <-observed:
		var body map[string]any
		require.NoError(t, json.Unmarshal(payload, &body))
		require.EqualValues(t, 42, body["value"])
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
