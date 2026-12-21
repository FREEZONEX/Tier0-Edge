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
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestManagedMQTTSourceStreamCollection(t *testing.T) {
	broker := os.Getenv("TEST_SOURCE_MQTT_URL")
	natsURL := os.Getenv("TEST_SOURCE_NATS_URL")
	if broker == "" || natsURL == "" || os.Getenv("TEST_STREAM_EXECUTOR_BINARY") == "" {
		t.Skip("requires isolated MQTT, NATS, PostgreSQL and a prebuilt Stream executor")
	}
	store, dsn := testkit.NewTestDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = contextx.WithSubject(ctx, contextx.Subject{UserID: 1, ResourceKeys: map[string]struct{}{
		"uns.read": {}, "uns.write": {}, "uns.source": {}, "uns.stream.manage": {}, "uns.stream.execute": {},
	}})
	executor := capacityExecutor(t, ctx)
	sink, err := dataingest.New(ctx, config.DataIngestConf{Enabled: true}, dsn)
	require.NoError(t, err)
	t.Cleanup(sink.Close)
	runtime := sourceprotocol.New()
	runtime.RegisterServer(sourcestream.MQTT, sourceprotocol.MQTTServerDriver{
		Endpoint:   strings.Replace(broker, "tcp://", "mqtt://", 1),
		Credential: sourcestream.Credential{Kind: "basic", Username: "bridge", Secret: "test-only"},
	})
	service := sourcestream.New(runtime, executor, base64.StdEncoding.EncodeToString(make([]byte, 32)))
	t.Cleanup(service.Close)
	service.SetProgramUNS(nil, sink)
	require.NoError(t, service.StartProgramExecutions(ctx))
	worker, err := sourcestreamworker.Start(ctx, natsURL, service, sink)
	require.NoError(t, err)
	t.Cleanup(worker.Close)
	service.SetAsyncReady(worker.Ready)
	service.SetWatchState(worker.WatchState)
	require.Eventually(t, worker.Ready, 10*time.Second, 50*time.Millisecond)

	name := "managed-mqtt-" + uuid.NewString()
	source, err := service.CreateSource(ctx, sourcestream.SourceDefinition{Name: name, Protocol: sourcestream.MQTT,
		Role: sourcestream.ServerRole, Endpoint: "mqtt://managed", RuntimeLocation: "local",
		MQTT: &sourcestream.MQTTOptions{ClientID: name, QoS: 1, TopicFilters: []string{"telemetry/+"}}}, 0)
	require.NoError(t, err)
	sourceID := source["id"].(int64)
	source, err = service.SaveCredential(ctx, sourceID, source["revision"].(int64), sourcestream.Credential{Kind: "basic", Username: "device", Secret: "test-only"}, "")
	require.NoError(t, err)
	source, err = testkit.SetLegacySourceState(ctx, service, sourceID, source["revision"].(int64), "enabled")
	require.NoError(t, err)
	_, err = service.Probe(ctx, sourceID, nil, 5000)
	require.NoError(t, err)
	_, err = service.Discover(ctx, sourceID, source["revision"].(int64), "")
	require.NoError(t, err)
	source, err = service.Source(ctx, sourceID)
	require.NoError(t, err)
	prefix := source["mqttServer"].(map[string]any)["topicPrefix"].(string)
	configRevision := source["configRevision"].(int64)
	pair, err := unsmeta.New().CreateCollection(ctx, "", unsmeta.Document{Name: name,
		RecordSchema: &unsmeta.Schema{Type: "object"}, SampleSchema: &unsmeta.Schema{Type: "object"}})
	require.NoError(t, err)
	collectionID := pair["collection"].(repo.UnsMeta).ID
	resource := "mqtt:telemetry/+"
	code := fmt.Sprintf(`module.exports=api=>{const source=api.sources.use("sensor");const target=api.uns.use({collectionId:%q,access:"write"});api.stream.onMessage({id:"collect",source,resourceRefs:[%q],qos:1},async ctx=>{await target.write({recordId:"sensor",record:{name:"sensor"},time:ctx.input.time,sample:{value:ctx.input.value}});});};`, collectionID, resource)
	definition := sourcestream.StreamDefinition{Name: name, Model: sourcestream.ProgramAccess, Script: sourcestream.ScriptDefinition{Code: code, TimeoutMs: 5000},
		ProgramSources: []sourcestream.ProgramSourceBinding{{Alias: "sensor", SourceID: fmt.Sprint(sourceID), ConfigRevision: configRevision, Resources: []string{resource}, Acquisition: map[string]json.RawMessage{"qos": json.RawMessage("1")}}}}
	stream, err := service.SaveStream(ctx, 0, 0, definition)
	require.NoError(t, err)
	_, err = service.Deploy(ctx, stream["id"].(int64), stream["revision"].(int64), configRevision, 0)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		plans, err := service.Plans(ctx)
		return err == nil && len(plans) == 1 && plans[0].SourceAcquisitionKey() != "" && worker.WatchState(plans[0].ProgramWatchQuery()) == "ready"
	}, 20*time.Second, 100*time.Millisecond)

	device := mqtt.NewClient(mqtt.NewClientOptions().AddBroker(broker).SetClientID("device-" + uuid.NewString()).SetConnectTimeout(3 * time.Second))
	token := device.Connect()
	require.True(t, token.WaitTimeout(5*time.Second))
	require.NoError(t, token.Error())
	defer device.Disconnect(100)
	stamp := time.Now().UnixMilli()
	for i := 0; i < 2; i++ {
		payload := fmt.Sprintf(`{"time":%d,"value":%d}`, stamp+int64(i), i+41)
		token = device.Publish(prefix+"telemetry/temperature", 1, false, payload)
		require.True(t, token.WaitTimeout(5*time.Second))
		require.NoError(t, token.Error())
	}
	if !assert.Eventually(t, func() bool {
		var count int64
		return store.UnsDB().Model(&repo.UnsSample{}).Where("collection_id=? AND record_id=?", collectionID, "sensor").Count(&count).Error == nil && count == 2
	}, 30*time.Second, 100*time.Millisecond) {
		runs, count, runErr := repo.NewSourceStreamRepo(ctx).Runs(ctx, repo.StreamRunFilter{StreamID: stream["id"].(int64), Size: 20})
		t.Logf("stream runs=%d error=%v details=%+v", count, runErr, runs)
		t.FailNow()
	}
	var samples []repo.UnsSample
	require.NoError(t, store.UnsDB().Where("collection_id=? AND record_id=?", collectionID, "sensor").Order("time").Find(&samples).Error)
	require.Len(t, samples, 2)
	require.JSONEq(t, `{"value":41}`, string(samples[0].Data))
	require.JSONEq(t, `{"value":42}`, string(samples[1].Data))
	for _, topic := range []string{prefix + "other/temperature", "telemetry/temperature"} {
		token = device.Publish(topic, 1, false, fmt.Sprintf(`{"time":%d,"value":99}`, stamp+2))
		require.True(t, token.WaitTimeout(5*time.Second))
		require.NoError(t, token.Error())
	}
	time.Sleep(500 * time.Millisecond)
	var count int64
	require.NoError(t, store.UnsDB().Model(&repo.UnsSample{}).Where("collection_id=? AND record_id=?", collectionID, "sensor").Count(&count).Error)
	require.EqualValues(t, 2, count, "unmatched and unprefixed topics must not enter the Collection")
	t.Log("managed MQTT Source -> published Stream -> Collection: two Samples verified; unmatched topics ignored")
}
