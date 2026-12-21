package sourceprotocol

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"backend/internal/domain/sourcestream"
	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestMQTTAsyncFailureKind(t *testing.T) {
	for _, test := range []struct {
		err  error
		kind string
	}{
		{context.Canceled, "canceled"},
		{context.DeadlineExceeded, "timeout"},
		{fmt.Errorf("wrapped: %w", mqtt.ErrNotConnected), "disconnected"},
		{sourcestream.ErrCredential, "credential"},
		{sourcestream.ErrUnavailable, "unavailable"},
		{errors.New("private error details"), "other"},
	} {
		require.Equal(t, test.kind, mqttAsyncFailureKind(test.err))
	}
}

func TestMQTTAsyncPublicationRetainsSingleMessages(t *testing.T) {
	def, _, receiver := mqttRecoveryFixture(t)
	def.MQTT.QoS = 0
	def.MQTT.AsyncPublish = true
	topic := def.MQTT.ClientID + "/async"
	var received atomic.Int32
	values := make(chan int, 200)
	mqttToken(t, receiver.Subscribe(topic, 0, func(_ mqtt.Client, message mqtt.Message) {
		var value struct {
			Sequence int `json:"sequence"`
		}
		if json.Unmarshal(message.Payload(), &value) == nil && value.Sequence >= 0 && value.Sequence < 200 {
			received.Add(1)
			values <- value.Sequence
		}
	}))
	runtime := New()
	t.Cleanup(runtime.Close)
	ctx, cancel := context.WithTimeout(WithSourceRevision(context.Background(), 1), 20*time.Second)
	defer cancel()
	for i := 0; i < 200; i++ {
		result, err := runtime.Invoke(ctx, 9911, def, sourcestream.Credential{}, "mqtt:"+topic, map[string]any{"sequence": i})
		require.NoError(t, err)
		require.Equal(t, "accepted", result.(map[string]any)["receipt"])
	}
	require.Eventually(t, func() bool { return received.Load() == 200 }, 10*time.Second, 10*time.Millisecond)
	for i := 0; i < 200; i++ {
		require.Equal(t, i, <-values)
	}
	runtime.asyncMQTT.mu.Lock()
	p := runtime.asyncMQTT.items[9911]
	runtime.asyncMQTT.mu.Unlock()
	require.NotNil(t, p)
	require.Eventually(t, func() bool { return p.written.Load() == 200 }, 5*time.Second, 10*time.Millisecond)
	require.EqualValues(t, 200, p.accepted.Load())
	require.Zero(t, p.failed.Load())
}

func TestMQTTAsyncPublicationRejectsOverflowAndInvalidTargets(t *testing.T) {
	runtime := New()
	defer runtime.Close()
	ctx := WithSourceRevision(context.Background(), 1)
	def := (sourcestream.SourceDefinition{Protocol: sourcestream.MQTT, Endpoint: "mqtt://127.0.0.1:1883", RuntimeLocation: "local", MQTT: &sourcestream.MQTTOptions{ClientID: "bounded", AsyncPublish: true}}).Connection()
	key, err := sourceConnectionKey(ctx, 42, def, sourcestream.Credential{})
	require.NoError(t, err)
	life, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := &mqttAsyncPublisher{id: 42, key: key, ctx: life, cancel: cancel, queue: make(chan mqttAsyncMessage, 1), pending: mqttAsyncMaxMessages}
	runtime.asyncMQTT.items = map[int64]*mqttAsyncPublisher{42: p}
	result, err := runtime.enqueueMQTT(ctx, 42, def, sourcestream.Credential{}, "mqtt:test/topic", map[string]any{"v": 1})
	require.NoError(t, err)
	require.Equal(t, "dropped", result.(map[string]any)["receipt"])
	require.EqualValues(t, 1, p.rejected.Load())
	require.Zero(t, runtime.asyncMQTT.bytes)
	for _, ref := range []string{"mqtt:", "mqtt:bad/+", "mqtt:bad/#", "mqtt:bad/\x00"} {
		_, err = runtime.enqueueMQTT(ctx, 42, def, sourcestream.Credential{}, ref, nil)
		require.ErrorIs(t, err, ErrProtocol)
	}
	def.MQTT.QoS = 1
	_, err = runtime.enqueueMQTT(ctx, 42, def, sourcestream.Credential{}, "mqtt:test/topic", nil)
	require.ErrorIs(t, err, ErrProtocol)
}

func TestMQTTAsyncFailureIsCountedAndSourceReleaseCancels(t *testing.T) {
	runtime := New()
	t.Cleanup(runtime.Close)
	def := (sourcestream.SourceDefinition{Protocol: sourcestream.MQTT, Endpoint: "mqtt://127.0.0.1:1", RuntimeLocation: "local", MQTT: &sourcestream.MQTTOptions{ClientID: "unreachable", AsyncPublish: true}}).Connection()
	ctx, cancel := context.WithTimeout(WithSourceRevision(context.Background(), 1), 10*time.Second)
	defer cancel()
	result, err := runtime.Invoke(ctx, 77, def, sourcestream.Credential{}, "mqtt:test/topic", map[string]any{"value": 1})
	require.NoError(t, err)
	require.Equal(t, "accepted", result.(map[string]any)["receipt"])
	runtime.asyncMQTT.mu.Lock()
	publisher := runtime.asyncMQTT.items[77]
	runtime.asyncMQTT.mu.Unlock()
	require.NotNil(t, publisher)
	require.Eventually(t, func() bool { return publisher.failed.Load() == 1 }, 8*time.Second, 10*time.Millisecond)
	require.Zero(t, publisher.written.Load())
	runtime.ReleaseSource(77)
	require.ErrorIs(t, publisher.ctx.Err(), context.Canceled)
	runtime.asyncMQTT.mu.Lock()
	_, exists := runtime.asyncMQTT.items[77]
	runtime.asyncMQTT.mu.Unlock()
	require.False(t, exists)
}

func TestMQTTProbeDoesNotEvictLivePublisherConnection(t *testing.T) {
	runtime := New()
	t.Cleanup(runtime.Close)
	def := (sourcestream.SourceDefinition{Protocol: sourcestream.MQTT, Endpoint: "mqtt://127.0.0.1:1", RuntimeLocation: "local", MQTT: &sourcestream.MQTTOptions{ClientID: "probe-isolation", AsyncPublish: true}}).Connection()
	ctx := WithSourceRevision(context.Background(), 1)
	entry, err := runtime.connections.entry(ctx, 77, def, sourcestream.Credential{})
	require.NoError(t, err)
	liveCtx := entry.ctx
	probeCtx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_ = runtime.Probe(probeCtx, 77, def, sourcestream.Credential{})
	require.NoError(t, liveCtx.Err(), "health probing must not cancel the live publisher connection")
	again, err := runtime.connections.entry(ctx, 77, def, sourcestream.Credential{})
	require.NoError(t, err)
	require.Same(t, entry, again)
}

func TestMQTTSynchronousPublicationKeepsExistingReceipt(t *testing.T) {
	def, _, _ := mqttRecoveryFixture(t)
	runtime := New()
	t.Cleanup(runtime.Close)
	ctx, cancel := context.WithTimeout(WithSourceRevision(context.Background(), 1), 10*time.Second)
	defer cancel()
	for _, tc := range []struct {
		qos     int
		receipt string
	}{{0, "transport-written"}, {1, "broker-accepted"}} {
		def.MQTT.QoS = tc.qos
		result, err := runtime.Invoke(ctx, 9911, def, sourcestream.Credential{}, "mqtt:"+def.MQTT.ClientID+"/sync", map[string]any{"value": 1})
		require.NoError(t, err)
		require.Equal(t, tc.receipt, result.(map[string]any)["receipt"])
	}
}

func TestMQTTAsyncRejectsStaleRevisionAndGlobalByteLimit(t *testing.T) {
	runtime := New()
	defer runtime.Close()
	def := (sourcestream.SourceDefinition{Protocol: sourcestream.MQTT, Endpoint: "mqtt://127.0.0.1:1883", RuntimeLocation: "local", MQTT: &sourcestream.MQTTOptions{ClientID: "revision", AsyncPublish: true}}).Connection()
	newCtx := WithSourceRevision(context.Background(), 2)
	key, err := sourceConnectionKey(newCtx, 42, def, sourcestream.Credential{})
	require.NoError(t, err)
	life, cancel := context.WithCancel(context.Background())
	defer cancel()
	publisher := &mqttAsyncPublisher{id: 42, revision: 2, key: key, ctx: life, cancel: cancel, queue: make(chan mqttAsyncMessage, 1)}
	runtime.asyncMQTT.items = map[int64]*mqttAsyncPublisher{42: publisher}
	_, err = runtime.enqueueMQTT(WithSourceRevision(context.Background(), 1), 42, def, sourcestream.Credential{}, "mqtt:test/topic", nil)
	require.ErrorIs(t, err, sourcestream.ErrUnavailable)
	require.NoError(t, publisher.ctx.Err())
	runtime.asyncMQTT.mu.Lock()
	runtime.asyncMQTT.bytes = mqttAsyncMaxBytes
	runtime.asyncMQTT.mu.Unlock()
	result, err := runtime.enqueueMQTT(newCtx, 42, def, sourcestream.Credential{}, "mqtt:test/topic", nil)
	require.NoError(t, err)
	require.Equal(t, "dropped", result.(map[string]any)["receipt"])
	require.EqualValues(t, 2, publisher.rejected.Load())
	require.Zero(t, publisher.accepted.Load())
}

func TestMQTTAsyncPublicationComponentLoad(t *testing.T) {
	if os.Getenv("PMI_ASYNC_MQTT_COMPONENT_LOAD") != "1" {
		t.Skip("explicit isolated component load only")
	}
	broker := os.Getenv("TEST_SOURCE_MQTT_URL")
	require.NotEmpty(t, broker)
	seconds := 30
	if value := os.Getenv("PMI_ASYNC_MQTT_COMPONENT_SECONDS"); value != "" {
		parsed, err := strconv.Atoi(value)
		require.NoError(t, err)
		require.GreaterOrEqual(t, parsed, 1)
		require.LessOrEqual(t, parsed, 600)
		seconds = parsed
	}
	runtime := New()
	defer runtime.Close()
	ctx, cancel := context.WithTimeout(WithSourceRevision(context.Background(), 1), time.Duration(seconds+30)*time.Second)
	defer cancel()
	def := (sourcestream.SourceDefinition{Protocol: sourcestream.MQTT, Endpoint: strings.Replace(broker, "tcp://", "mqtt://", 1), RuntimeLocation: "local", MQTT: &sourcestream.MQTTOptions{ClientID: "pmi-async-component-load", QoS: 0, AsyncPublish: true}}).Connection()
	const id = int64(987654321)
	start := time.Now()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	offered, accepted, dropped := 0, 0, 0
	for offered < seconds*10000 && time.Since(start) < time.Duration(seconds)*time.Second {
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-ticker.C:
		}
		target := min(seconds*10000, 100+int(time.Since(start).Seconds()*10000))
		for offered < target && time.Since(start) < time.Duration(seconds)*time.Second {
			result, err := runtime.Invoke(ctx, id, def, sourcestream.Credential{}, "mqtt:pmi/perf/async-component", map[string]any{"pointId": fmt.Sprintf("%064x", offered%10000), "sample": map[string]any{"value": offered}, "time": start.UnixMilli() + int64(offered/10000)*1000, "quality": "Good"})
			require.NoError(t, err)
			offered++
			switch result.(map[string]any)["receipt"] {
			case "accepted":
				accepted++
			case "dropped":
				dropped++
			default:
				t.Fatal("unexpected publication receipt")
			}
		}
	}
	elapsed := time.Since(start)
	runtime.asyncMQTT.mu.Lock()
	p := runtime.asyncMQTT.items[id]
	runtime.asyncMQTT.mu.Unlock()
	require.NotNil(t, p)
	require.Eventually(t, func() bool { return p.written.Load()+p.failed.Load() == uint64(accepted) }, 20*time.Second, 20*time.Millisecond)
	t.Logf("component_only duration=%.3fs offered=%d accepted=%d dropped=%d written=%d failed=%d offered_per_second=%.1f written_per_second=%.1f", elapsed.Seconds(), offered, accepted, dropped, p.written.Load(), p.failed.Load(), float64(offered)/elapsed.Seconds(), float64(p.written.Load())/elapsed.Seconds())
	require.Equal(t, seconds*10000, offered, "producer must sustain the requested offered load")
	require.Zero(t, dropped, "a completed load test with a full buffer is not a capacity pass")
	require.Zero(t, p.failed.Load())
	require.EqualValues(t, offered, p.written.Load())
}

func TestMQTTAsyncFreezesAcceptedConfiguration(t *testing.T) {
	runtime := New()
	t.Cleanup(runtime.Close)
	keepAlive := uint16(20)
	def := (sourcestream.SourceDefinition{Protocol: sourcestream.MQTT, Endpoint: "mqtt://127.0.0.1:1", RuntimeLocation: "local", MQTT: &sourcestream.MQTTOptions{ClientID: "frozen", AsyncPublish: true, KeepAliveSeconds: &keepAlive, TopicFilters: []string{"original/#"}, PublishTopics: []string{"original/out"}, Subscriptions: map[string]byte{"original/#": 0}}, Extensions: map[string]json.RawMessage{"sample": json.RawMessage(`{"mode":"original"}`)}}).Connection()
	credential := sourcestream.Credential{Kind: "basic", Username: "test", Secret: "test", Values: map[string]string{"example": "original"}}
	ctx := WithSourceRevision(context.Background(), 1)
	_, err := runtime.Invoke(ctx, 88, def, credential, "mqtt:original/out", map[string]any{"value": 1})
	require.NoError(t, err)
	runtime.asyncMQTT.mu.Lock()
	publisher := runtime.asyncMQTT.items[88]
	runtime.asyncMQTT.mu.Unlock()
	require.NotNil(t, publisher)
	def.MQTT.ClientID = "changed"
	def.MQTT.TopicFilters[0] = "changed/#"
	def.MQTT.PublishTopics[0] = "changed/out"
	def.MQTT.Subscriptions["original/#"] = 2
	*def.MQTT.KeepAliveSeconds = 99
	def.Extensions["sample"][0] = '['
	credential.Values["example"] = "changed"
	require.Equal(t, "frozen", publisher.definition.MQTT.ClientID)
	require.Equal(t, []string{"original/#"}, publisher.definition.MQTT.TopicFilters)
	require.Equal(t, []string{"original/out"}, publisher.definition.MQTT.PublishTopics)
	require.EqualValues(t, 0, publisher.definition.MQTT.Subscriptions["original/#"])
	require.EqualValues(t, 20, *publisher.definition.MQTT.KeepAliveSeconds)
	require.JSONEq(t, `{"mode":"original"}`, string(publisher.definition.Extensions["sample"]))
	require.Equal(t, "original", publisher.credential.Values["example"])
}

func TestMQTTAsyncConcurrentCloseReleasesBuffer(t *testing.T) {
	broker := os.Getenv("TEST_SOURCE_MQTT_URL")
	if broker == "" {
		t.Skip("requires dedicated real MQTT protocol test Broker")
	}
	def := (sourcestream.SourceDefinition{Protocol: sourcestream.MQTT, Endpoint: strings.Replace(broker, "tcp://", "mqtt://", 1), RuntimeLocation: "local", MQTT: &sourcestream.MQTTOptions{ClientID: "async-close-" + uuid.NewString(), AsyncPublish: true}}).Connection()
	runtime := New()
	ctx, cancel := context.WithTimeout(WithSourceRevision(context.Background(), 1), 15*time.Second)
	defer cancel()
	var workers sync.WaitGroup
	start := make(chan struct{})
	failures := make(chan error, 8)
	for i := 0; i < 8; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			for n := 0; n < 500; n++ {
				_, err := runtime.Invoke(ctx, 111, def, sourcestream.Credential{}, "mqtt:async-close/test", map[string]any{"value": n})
				if err != nil && !errors.Is(err, sourcestream.ErrUnavailable) {
					failures <- err
					return
				}
			}
		}()
	}
	close(start)
	time.Sleep(20 * time.Millisecond)
	runtime.Close()
	workers.Wait()
	close(failures)
	for err := range failures {
		require.NoError(t, err)
	}
	require.Eventually(t, func() bool {
		runtime.asyncMQTT.mu.Lock()
		defer runtime.asyncMQTT.mu.Unlock()
		return runtime.asyncMQTT.closed && runtime.asyncMQTT.bytes == 0 && len(runtime.asyncMQTT.items) == 0
	}, 10*time.Second, 10*time.Millisecond)
}

func TestMQTTAsyncAcceptsTenThousandPointBurst(t *testing.T) {
	broker := os.Getenv("TEST_SOURCE_MQTT_URL")
	if broker == "" {
		t.Skip("requires dedicated real MQTT protocol test Broker")
	}
	def := (sourcestream.SourceDefinition{Protocol: sourcestream.MQTT, Endpoint: strings.Replace(broker, "tcp://", "mqtt://", 1), RuntimeLocation: "local", MQTT: &sourcestream.MQTTOptions{ClientID: "async-burst-" + uuid.NewString(), AsyncPublish: true}}).Connection()
	runtime := New()
	defer runtime.Close()
	ctx, cancel := context.WithTimeout(WithSourceRevision(context.Background(), 1), 30*time.Second)
	defer cancel()
	for i := 0; i < 10000; i++ {
		result, err := runtime.Invoke(ctx, 199, def, sourcestream.Credential{}, "mqtt:async-burst/test", map[string]any{"point": i})
		require.NoError(t, err)
		require.Equal(t, "accepted", result.(map[string]any)["receipt"])
	}
	runtime.asyncMQTT.mu.Lock()
	publisher := runtime.asyncMQTT.items[199]
	runtime.asyncMQTT.mu.Unlock()
	require.NotNil(t, publisher)
	require.Eventually(t, func() bool { return publisher.written.Load()+publisher.failed.Load() == 10000 }, 20*time.Second, 20*time.Millisecond)
	require.EqualValues(t, 10000, publisher.written.Load())
	require.Zero(t, publisher.failed.Load())
	require.Zero(t, publisher.rejected.Load())
}
