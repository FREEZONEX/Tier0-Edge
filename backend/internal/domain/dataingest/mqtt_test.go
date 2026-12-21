package dataingest

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"backend/internal/config"
	"backend/internal/repo"

	"github.com/eclipse/paho.mqtt.golang/packets"
	"github.com/stretchr/testify/require"
)

type mqttHealthChannel chan ConnectorHealthSignal

func (events mqttHealthChannel) RecordConnectorHealth(_ context.Context, signal ConnectorHealthSignal) {
	events <- signal
}

func requireMQTTHealth(t *testing.T, events mqttHealthChannel, state, reason string) {
	t.Helper()
	select {
	case signal := <-events:
		require.Equal(t, ConnectorSourceMQTT, signal.Source)
		require.Equal(t, state, signal.State)
		require.Equal(t, reason, signal.ErrorCode)
	case <-time.After(8 * time.Second):
		t.Fatalf("MQTT state %s (%s) was not reported", state, reason)
	}
}

func mqttTestListener(t *testing.T, address string) *net.TCPListener {
	t.Helper()
	target, err := net.ResolveTCPAddr("tcp", address)
	require.NoError(t, err)
	listener, err := net.ListenTCP("tcp", target)
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}

func mqttTestService(t *testing.T, listener *net.TCPListener) (*Service, mqttHealthChannel) {
	t.Helper()
	service, err := New(context.Background(), config.DataIngestConf{
		Enabled: true, MqttEnabled: true, MqttBrokers: "tcp://" + listener.Addr().String(),
		MqttClientID: "ingest-test", MqttTopic: "fixture/#",
	}, "")
	require.NoError(t, err)
	t.Cleanup(service.Close)
	events := make(mqttHealthChannel, 16)
	service.SetConnectorHealthObserver(events)
	return service, events
}

func acceptMQTTConnect(t *testing.T, listener *net.TCPListener) net.Conn {
	t.Helper()
	conn, connect := readMQTTConnect(t, listener)
	require.Equal(t, "ingest-test", connect.ClientIdentifier)
	require.False(t, connect.CleanSession)
	return conn
}

func readMQTTConnect(t *testing.T, listener *net.TCPListener) (net.Conn, *packets.ConnectPacket) {
	t.Helper()
	require.NoError(t, listener.SetDeadline(time.Now().Add(8*time.Second)))
	conn, err := listener.Accept()
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.SetDeadline(time.Now().Add(8*time.Second)))
	message, err := packets.ReadPacket(conn)
	require.NoError(t, err)
	connect, ok := message.(*packets.ConnectPacket)
	require.True(t, ok, "expected CONNECT, got %T", message)
	return conn, connect
}

func ackMQTTConnect(t *testing.T, conn net.Conn) {
	t.Helper()
	require.NoError(t, (&packets.ConnackPacket{
		FixedHeader: packets.FixedHeader{MessageType: packets.Connack},
		ReturnCode:  packets.Accepted,
	}).Write(conn))
}

func acceptMQTT(t *testing.T, listener *net.TCPListener) net.Conn {
	t.Helper()
	conn := acceptMQTTConnect(t, listener)
	ackMQTTConnect(t, conn)
	return conn
}

func readMQTTSub(t *testing.T, conn net.Conn) *packets.SubscribePacket {
	t.Helper()
	message, err := packets.ReadPacket(conn)
	require.NoError(t, err)
	subscribe, ok := message.(*packets.SubscribePacket)
	require.True(t, ok, "expected SUBSCRIBE, got %T", message)
	require.Equal(t, []string{"fixture/#"}, subscribe.Topics)
	require.Equal(t, []byte{1}, subscribe.Qoss)
	return subscribe
}

func ackMQTTSub(t *testing.T, conn net.Conn, subscribe *packets.SubscribePacket, qos byte) {
	t.Helper()
	require.NoError(t, (&packets.SubackPacket{
		FixedHeader: packets.FixedHeader{MessageType: packets.Suback},
		MessageID:   subscribe.MessageID,
		ReturnCodes: []byte{qos},
	}).Write(conn))
}

func TestDefaultSinkOnlyConnectsForOpenAPIPublish(t *testing.T) {
	ctx := context.Background()
	listener := mqttTestListener(t, "127.0.0.1:0")
	service, health := mqttTestService(t, listener)
	service.cfg.MqttEnabled = false
	require.NoError(t, service.Start(ctx))
	requireMQTTHealth(t, health, ConnectorStateDisabled, "mqttIngestDisabled")
	require.NoError(t, listener.SetDeadline(time.Now().Add(100*time.Millisecond)))
	_, err := listener.Accept()
	var timeout net.Error
	require.ErrorAs(t, err, &timeout)
	require.True(t, timeout.Timeout())

	result := make(chan error, 1)
	node := repo.UnsNode{ID: 1, Namespace: "fixture/out", Type: 2, TopicType: metricTopicType}
	go func() { result <- service.WriteOpenAPIValue(ctx, node, "value", 0, 1, true) }()
	conn, connect := readMQTTConnect(t, listener)
	require.True(t, strings.HasPrefix(connect.ClientIdentifier, "tier0-openapi-write-"))
	require.True(t, connect.CleanSession)
	ackMQTTConnect(t, conn)
	message, err := packets.ReadPacket(conn)
	require.NoError(t, err)
	publish, ok := message.(*packets.PublishPacket)
	require.True(t, ok, "expected PUBLISH, got %T", message)
	require.Equal(t, "fixture/out", publish.TopicName)
	require.Equal(t, []byte("value"), publish.Payload)
	require.Equal(t, byte(1), publish.Qos)
	require.True(t, publish.Retain)
	ack := packets.NewControlPacket(packets.Puback).(*packets.PubackPacket)
	ack.MessageID = publish.MessageID
	require.NoError(t, ack.Write(conn))
	message, err = packets.ReadPacket(conn)
	require.NoError(t, err)
	require.IsType(t, &packets.DisconnectPacket{}, message)
	require.NoError(t, <-result)
}

func TestOpenAPIPublishCancelledDuringConnectDoesNotPublish(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	listener := mqttTestListener(t, "127.0.0.1:0")
	service, _ := mqttTestService(t, listener)
	service.cfg.MqttEnabled = false
	result := make(chan error, 1)
	go func() { result <- service.publishOpenAPIWrite(ctx, "fixture/out", 0, false, []byte("value")) }()
	conn, connect := readMQTTConnect(t, listener)
	require.True(t, connect.CleanSession)
	cancel()
	ackMQTTConnect(t, conn)
	message, err := packets.ReadPacket(conn)
	require.NoError(t, err)
	require.IsType(t, &packets.DisconnectPacket{}, message)
	require.ErrorIs(t, <-result, context.Canceled)
}

func TestBackgroundMQTTRecoversInitialConnectionSubscriptionAndConnectionLoss(t *testing.T) {
	reserved := mqttTestListener(t, "127.0.0.1:0")
	service, health := mqttTestService(t, reserved)
	require.NoError(t, reserved.Close())

	require.NoError(t, service.StartWithBackgroundMQTT(context.Background()))
	require.True(t, service.started.Load(), "the local sink should already be running")
	requireMQTTHealth(t, health, ConnectorStateLost, "mqttConnectFailed")
	require.ErrorContains(t, service.publishOpenAPIWrite(context.Background(), "fixture/out", 1, false, []byte("{}")), "broker is not connected")

	listener := mqttTestListener(t, reserved.Addr().String())
	conn := acceptMQTT(t, listener)
	ackMQTTSub(t, conn, readMQTTSub(t, conn), 0x80)
	requireMQTTHealth(t, health, ConnectorStateLost, "mqttSubscribeFailed")
	ackMQTTSub(t, conn, readMQTTSub(t, conn), 1)
	requireMQTTHealth(t, health, ConnectorStateConnected, "")

	require.NoError(t, conn.Close())
	requireMQTTHealth(t, health, ConnectorStateLost, "mqttConnectionLost")
	conn = acceptMQTT(t, listener)
	ackMQTTSub(t, conn, readMQTTSub(t, conn), 1)
	requireMQTTHealth(t, health, ConnectorStateConnected, "")
}

func TestBackgroundMQTTCloseCancelsPendingSubscription(t *testing.T) {
	listener := mqttTestListener(t, "127.0.0.1:0")
	service, health := mqttTestService(t, listener)
	require.NoError(t, service.StartWithBackgroundMQTT(context.Background()))
	conn := acceptMQTT(t, listener)
	readMQTTSub(t, conn)

	done := make(chan struct{})
	go func() { service.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Close waited for an MQTT subscription ACK")
	}
	require.False(t, service.started.Load())
	require.ErrorContains(t, service.StartWithBackgroundMQTT(context.Background()), "service is closed")
	require.Empty(t, health, "a cancelled subscription must not report MQTT connected")
	require.NoError(t, listener.SetDeadline(time.Now().Add(100*time.Millisecond)))
	_, err := listener.Accept()
	var timeout net.Error
	require.ErrorAs(t, err, &timeout, "expected no new MQTT connection")
	require.True(t, timeout.Timeout())
}

func TestBackgroundMQTTCloseWaitsForInFlightConnect(t *testing.T) {
	listener := mqttTestListener(t, "127.0.0.1:0")
	service, health := mqttTestService(t, listener)
	require.NoError(t, service.StartWithBackgroundMQTT(context.Background()))
	conn := acceptMQTTConnect(t, listener)

	done := make(chan struct{})
	go func() { service.Close(); close(done) }()
	require.Eventually(t, func() bool { return !service.started.Load() }, time.Second, 5*time.Millisecond)
	select {
	case <-done:
		t.Fatal("Close returned while a connection attempt was pending")
	default:
	}
	ackMQTTConnect(t, conn)
	message, err := packets.ReadPacket(conn)
	require.NoError(t, err)
	require.IsType(t, &packets.DisconnectPacket{}, message, "shutdown should disconnect without subscribing")
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Close did not return after the connection attempt completed")
	}
	require.Empty(t, health)
}

func TestSynchronousMQTTCloseCancelsPendingConnect(t *testing.T) {
	listener := mqttTestListener(t, "127.0.0.1:0")
	service, health := mqttTestService(t, listener)
	started := make(chan error, 1)
	go func() { started <- service.Start(context.Background()) }()
	acceptMQTTConnect(t, listener)

	done := make(chan struct{})
	go func() { service.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("legacy Close waited for the pending connection handshake")
	}
	select {
	case err := <-started:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("legacy Start did not return after cancellation")
	}
	require.Empty(t, health)
}

func TestSynchronousMQTTReconnectUsesFallbackBroker(t *testing.T) {
	primary := mqttTestListener(t, "127.0.0.1:0")
	secondary := mqttTestListener(t, "127.0.0.1:0")
	service, health := mqttTestService(t, primary)
	service.cfg.MqttBrokers += ",tcp://" + secondary.Addr().String()

	started := make(chan error, 1)
	go func() { started <- service.Start(context.Background()) }()
	conn := acceptMQTT(t, primary)
	ackMQTTSub(t, conn, readMQTTSub(t, conn), 1)
	requireMQTTHealth(t, health, ConnectorStateConnected, "")
	select {
	case err := <-started:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("synchronous Start did not return")
	}

	require.NoError(t, conn.Close())
	requireMQTTHealth(t, health, ConnectorStateLost, "mqttConnectionLost")
	// Leave the primary CONNECT unanswered. It consumes one broker's entire
	// timeout before Paho can send the secondary CONNECT.
	acceptMQTTConnect(t, primary)
	conn = acceptMQTTConnect(t, secondary)
	// Ensure the outer five-second startup timer would have expired before
	// the healthy broker responds, even if the two timers fire together.
	time.Sleep(100 * time.Millisecond)
	ackMQTTConnect(t, conn)
	ackMQTTSub(t, conn, readMQTTSub(t, conn), 1)
	requireMQTTHealth(t, health, ConnectorStateConnected, "")

	require.NoError(t, conn.Close())
	requireMQTTHealth(t, health, ConnectorStateLost, "mqttConnectionLost")
	acceptMQTTConnect(t, primary)
	done := make(chan struct{})
	go func() { service.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("synchronous Close waited for a pending reconnect")
	}
	require.Empty(t, health)
}
