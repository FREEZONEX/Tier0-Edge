package sourcestreamworker

import (
	"fmt"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

// TestMQTTLoad publishes plain JSON payloads into an EMQX topic so the whole
// device -> EMQX -> Source -> RAW -> collector window path is exercised.
// Environment: MQTT_LOAD_URL, MQTT_LOAD_USER, MQTT_LOAD_PASS, MQTT_LOAD_TOPIC,
// MQTT_LOAD_RATE, MQTT_LOAD_SECONDS, MQTT_LOAD_WORKERS.
func TestMQTTLoad(t *testing.T) {
	url := os.Getenv("MQTT_LOAD_URL")
	if url == "" {
		t.Skip("set MQTT_LOAD_URL to publish MQTT load")
	}
	mustInt := func(key string) int64 {
		value, err := strconv.ParseInt(os.Getenv(key), 10, 64)
		if err != nil || value <= 0 {
			t.Fatalf("%s must be a positive integer", key)
		}
		return value
	}
	rate := mustInt("MQTT_LOAD_RATE")
	seconds := mustInt("MQTT_LOAD_SECONDS")
	workers := int(mustInt("MQTT_LOAD_WORKERS"))
	topic := os.Getenv("MQTT_LOAD_TOPIC")
	if topic == "" {
		topic = "telemetry/value"
	}
	var published, failed atomic.Int64
	var wg sync.WaitGroup
	deadline := time.Now().Add(time.Duration(seconds) * time.Second)
	perWorker := float64(rate) / float64(workers)
	for worker := 0; worker < workers; worker++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			opts := mqtt.NewClientOptions().AddBroker(url).SetClientID(fmt.Sprintf("perf-load-%d-%d", time.Now().UnixNano(), id))
			opts.SetUsername(os.Getenv("MQTT_LOAD_USER"))
			opts.SetPassword(os.Getenv("MQTT_LOAD_PASS"))
			opts.SetAutoReconnect(true)
			opts.SetConnectTimeout(5 * time.Second)
			client := mqtt.NewClient(opts)
			if token := client.Connect(); token.Wait() && token.Error() != nil {
				failed.Add(1)
				return
			}
			defer client.Disconnect(200)
			interval := time.Duration(float64(time.Second) / perWorker)
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for n := int64(0); time.Now().Before(deadline); n++ {
				<-ticker.C
				payload := fmt.Sprintf(`{"value":%d}`, n)
				token := client.Publish(topic, 0, false, payload)
				if token.WaitTimeout(2*time.Second) && token.Error() != nil {
					failed.Add(1)
					continue
				}
				published.Add(1)
			}
		}(worker)
	}
	started := time.Now()
	wg.Wait()
	elapsed := time.Since(started)
	t.Logf("published=%d failed=%d rate=%.0f/s elapsed=%s", published.Load(), failed.Load(),
		float64(published.Load())/elapsed.Seconds(), elapsed.Round(time.Millisecond))
}
