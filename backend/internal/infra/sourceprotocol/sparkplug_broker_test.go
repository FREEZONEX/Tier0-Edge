package sourceprotocol

import (
	"backend/internal/domain/sourcestream"
	"backend/internal/infra/sparkplug"
	"backend/internal/infra/sparkplug/wire"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestSparkplugRealBrokerStream(t *testing.T) {
	def, _, publisher := mqttRecoveryFixture(t)
	group := def.MQTT.ClientID
	def.MQTT.TopicFilters = []string{"spBv1.0/" + group + "/#"}
	def.MQTT.PayloadFormat = sparkplug.Format
	prefix := "spBv1.0/" + group + "/"
	def.MQTT.PublishTopics = []string{prefix + "NCMD/Mill", prefix + "DCMD/Mill/Drive"}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ready := make(chan struct{}, 1)
	ctx = sourcestream.WithWatchObserver(ctx, func(ok bool) {
		if ok {
			select {
			case ready <- struct{}{}:
			default:
			}
		}
	})
	runtime := New()
	defer runtime.Close()
	ch := make(chan Input, 5)
	done := make(chan error, 1)
	go func() {
		done <- runtime.Watch(ctx, 9911, def, sourcestream.Credential{}, func(v Input) error { ch <- v; return nil })
	}()
	select {
	case <-ready:
	case e := <-done:
		t.Fatal(e)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	metric := &wire.Payload_Metric{Name: proto.String("bdSeq"), Datatype: proto.Uint32(8), Value: &wire.Payload_Metric_LongValue{LongValue: 1}}
	count := &wire.Payload_Metric{Name: proto.String("count"), Alias: proto.Uint64(17), Datatype: proto.Uint32(7), Value: &wire.Payload_Metric_IntValue{IntValue: 32}}
	next := &wire.Payload_Metric{Alias: proto.Uint64(17), Value: &wire.Payload_Metric_IntValue{IntValue: 33}}
	send := func(kind, state string, seq uint64, metrics ...*wire.Payload_Metric) {
		qos := byte(0)
		if kind == "NDEATH" {
			qos = 1
		}
		raw, e := proto.Marshal(&wire.Payload{Seq: proto.Uint64(seq), Metrics: metrics})
		require.NoError(t, e)
		started := time.Now()
		mqttToken(t, publisher.Publish("spBv1.0/"+group+"/"+kind+"/Mill", qos, false, raw))
		select {
		case v := <-ch:
			var event sparkplug.Event
			encoded, e := json.Marshal(v.Data)
			require.NoError(t, e)
			require.NoErrorf(t, json.Unmarshal(encoded, &event), "input=%s", encoded)
			require.Equal(t, state, event.State)
			if state == "data" {
				require.Len(t, event.Metrics, len(metrics))
				require.Equal(t, "count", event.Metrics[0].Name)
			}
			t.Logf("%s %s", kind, time.Since(started))
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case e := <-done:
			t.Fatal(e)
		}
	}
	send("NBIRTH", "online", 0, metric, count)
	for _, topic := range []string{prefix + "NCMD/Mill", prefix + "DCMD/Mill/Drive"} {
		commands := make(chan mqtt.Message, 1)
		subscription := publisher.Subscribe(topic, 1, func(_ mqtt.Client, m mqtt.Message) { commands <- m })
		require.True(t, subscription.WaitTimeout(2*time.Second))
		require.NoError(t, subscription.Error())
		raw := []byte(`{"metrics":[{"name":"counter","datatype":7,"intValue":7}]}`)
		start := time.Now()
		var payload any
		require.NoError(t, json.Unmarshal(raw, &payload))
		_, e := runtime.Invoke(ctx, 9911, def, sourcestream.Credential{}, "mqtt:"+topic, payload)
		require.NoError(t, e)
		select {
		case m := <-commands:
			require.Zero(t, m.Qos())
			require.False(t, m.Retained())
			var cmd wire.Payload
			require.NoError(t, proto.Unmarshal(m.Payload(), &cmd))
			require.Nil(t, cmd.Seq)
			require.NotNil(t, cmd.Timestamp)
			require.Len(t, cmd.Metrics, 1)
			require.Equal(t, uint32(7), cmd.Metrics[0].GetIntValue())
			t.Logf("duplex %s %s", m.Topic(), time.Since(start))
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	send("NDATA", "data", 1, next)
	send("NDATA", "needs-rebirth", 3, next)
	send("NBIRTH", "online", 0, metric, count)
	if os.Getenv("TIER0_SPARKPLUG_LOAD") == "1" {
		birthDefs := []*wire.Payload_Metric{metric}
		aliases := make([]*wire.Payload_Metric, 0, 100)
		for i := 0; i < 100; i++ {
			name := fmt.Sprintf("point%03d", i)
			if i == 0 {
				name = "count"
			}
			a := uint64(i + 100)
			v := &wire.Payload_Metric_IntValue{IntValue: uint32(i)}
			birthDefs = append(birthDefs, &wire.Payload_Metric{Name: proto.String(name), Alias: proto.Uint64(a), Datatype: proto.Uint32(7), Value: v})
			aliases = append(aliases, &wire.Payload_Metric{Alias: proto.Uint64(a), Value: v})
		}
		send("NBIRTH", "online", 0, birthDefs...)
		start := time.Now()
		for i := 1; i <= 100; i++ {
			send("NDATA", "data", uint64(i), aliases...)
		}
		t.Logf("10000 Sparkplug metrics in 100 QoS0 data messages: %s", time.Since(start))
	}
	send("NDEATH", "offline", 0, metric)
	cancel()
	<-done
}
