package sourceprotocol

import (
	"backend/internal/domain/sourcestream"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/stretchr/testify/require"
)

func TestDeviceBoundMQTTProfiles(t *testing.T) {
	dir := os.Getenv("TIER0_MQTT_TLS_FIXTURE")
	if dir == "" {
		t.Skip("requires the disposable MQTT TLS and client-ID ACL fixture")
	}
	read := func(file string) []byte {
		v, e := os.ReadFile(filepath.Join(dir, file))
		require.NoError(t, e)
		return v
	}
	ca := read("ca.pem")
	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM(ca))
	cert, e := tls.X509KeyPair(read("device.pem"), read("device.key"))
	require.NoError(t, e)
	for _, vendor := range []string{"aws-iot-core", "azure-iot-hub"} {
		t.Run(vendor, func(t *testing.T) {
			endpoint := "mqtts://localhost:56784"
			filter := "things/device-id/telemetry/#"
			topic := "things/device-id/telemetry/events"
			outbound := "things/device-id/commands"
			username, password := "", ""
			if vendor == "azure-iot-hub" {
				endpoint = "mqtts://localhost:56785"
				filter = "devices/device-id/messages/devicebound/#"
				topic = "devices/device-id/messages/devicebound/event"
				outbound = "devices/device-id/messages/events/"
				username = "fixture-hub.azure-devices.net/device-id/?api-version=2021-04-12"
				password = string(read("test-sas"))
			}
			opts := mqtt.NewClientOptions().AddBroker(endpoint).SetClientID("fixture-publisher").SetTLSConfig(&tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots, Certificates: []tls.Certificate{cert}}).SetAutoReconnect(false)
			if username != "" {
				opts.SetUsername(username)
				opts.SetPassword(password)
			}
			pub := mqtt.NewClient(opts)
			q := pub.Connect()
			require.True(t, q.WaitTimeout(3*time.Second))
			require.NoError(t, q.Error())
			defer pub.Disconnect(0)
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			ready := make(chan struct{}, 1)
			got := make(chan string, 1)
			done := make(chan error, 1)
			def := sourcestream.SourceDefinition{Protocol: sourcestream.MQTT, Role: sourcestream.ClientRole, RuntimeLocation: "local", Endpoint: endpoint, MQTT: &sourcestream.MQTTOptions{ClientID: "device-id", DeviceIdentity: true, QoS: 1, TopicFilters: []string{filter}, PublishTopics: []string{outbound}, CACertificate: string(ca)}}
			cred := sourcestream.Credential{Kind: "basic", Username: username, Secret: password}
			if username == "" {
				cred = sourcestream.Credential{Kind: "custom", Values: map[string]string{"caCertificatePem": string(ca), "clientCertificatePem": string(read("device.pem")), "clientPrivateKeyPem": string(read("device.key"))}}
			}
			d := New()
			defer d.Close()
			ctx = sourcestream.WithWatchObserver(ctx, func(active bool) {
				if active {
					select {
					case ready <- struct{}{}:
					default:
					}
				}
			})
			go func() {
				done <- d.Watch(ctx, 421, def, cred, func(v Input) error { got <- fmt.Sprint(v.Data); return nil })
			}()
			select {
			case <-ready:
			case e := <-done:
				t.Fatalf("subscribe: %v", e)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			require.Error(t, d.Probe(ctx, 421, def, cred), "a competing probe must not take over the reader")
			start := time.Now()
			received := make(chan string, 1)
			q = pub.Subscribe(outbound, 1, func(_ mqtt.Client, m mqtt.Message) { received <- string(m.Payload()) })
			require.True(t, q.WaitTimeout(3*time.Second))
			require.NoError(t, q.Error())
			_, e = d.Invoke(ctx, 421, def, cred, "mqtt:"+outbound, map[string]any{"code": "0007"})
			require.NoError(t, e)
			select {
			case v := <-received:
				require.JSONEq(t, `{"code":"0007"}`, v)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			q = pub.Publish(topic, 1, false, []byte("0007"))
			require.True(t, q.WaitTimeout(3*time.Second))
			require.NoError(t, q.Error())
			select {
			case v := <-got:
				require.Equal(t, "0007", v)
			case e := <-done:
				t.Fatal(e)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			t.Logf("%s MQTT device message %s", vendor, time.Since(start))
			cancel()
			<-done
		})
	}
}
