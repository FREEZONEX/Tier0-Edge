package fleetlink

import (
	"context"
	"crypto/tls"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/eclipse/paho.golang/packets"
	"github.com/eclipse/paho.golang/paho"
	"golang.org/x/net/websocket"
)

// $ keeps wildcard business subscriptions (#, +) out of the Fleet namespace.
const TopicRoot = "$tier0-fleet/v2/"
const UserPrefix = "fleet:v2:"
const ClientPrefix = "fleet-v2-"

// The SaaS subscriber sees encrypted reports only. A session can be decoded
// solely by its current owner. It cannot be a shared subscription.
const AllReports = TopicRoot + "+/+/report"

func topic(center, node, direction string) string {
	return TopicRoot + centerSegment(center) + "/" + node + "/" + direction
}

type Broker struct {
	URL      string `json:"url"`
	Username string `json:"username"`
	Password string `json:"password"`
	ClientID string `json:"clientId"`
}

func mqttProvider() Provider {
	return Provider{
		Name: MQTT, Channels: ManagementChannel | ReportChannel,
		ValidBrokerURL: ValidBrokerURL, ValidUpstream: validMQTTUpstream,
		ValidCredentials: validMQTTCredentials,
		BrokerCarrier: func(endpoint string) string {
			u, valid := mqttEndpoint(endpoint)
			if !valid || u.Scheme != "wss" && u.Scheme != "mqtts" {
				return ""
			}
			if u.Scheme == "mqtts" {
				return "tls"
			}
			return u.Scheme
		},
		DialBroker: dialMQTTChannel,
	}
}

func validMQTTUpstream(raw string) bool {
	u, ok := mqttEndpoint(raw)
	return ok && (u.Scheme == "ws" || u.Scheme == "wss")
}

func ValidBrokerURL(raw string) bool {
	u, ok := mqttEndpoint(raw)
	return ok && (u.Scheme == "wss" || u.Scheme == "mqtts" && u.Path == "")
}

func mqttEndpoint(raw string) (*url.URL, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.ContainsAny(raw, ",; #") || strings.HasSuffix(u.Host, ":") {
		return nil, false
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return nil, false
		}
	}
	return u, true
}

func validMQTTCredentials(b Broker) bool {
	return b.ClientID != "" && b.Username != "" && b.Password != ""
}

// Valid retains the MQTT validation contract for existing callers.
func (b Broker) Valid() bool { return ValidBrokerURL(b.URL) && validMQTTCredentials(b) }

type mqttConn struct {
	conn    net.Conn
	client  *paho.Client
	packets chan packet
	done    chan struct{}
	once    sync.Once
}

func dialMQTTChannel(ctx context.Context, channel Channel, b Broker, conf *tls.Config, center, node, upstream string) (Transport, error) {
	if channel == ManagementChannel {
		return DialMQTT(ctx, b, conf, center, node)
	}
	if upstream != "" {
		return DialLocalReports(ctx, upstream, b, conf, center)
	}
	return DialReports(ctx, b, conf, center, node)
}

// The MQTT 5 client deliberately uses clean sessions and never attempts MQTT
// 3.x. Paho's transport acknowledgement is independent of an operation result.
func DialMQTT(ctx context.Context, b Broker, conf *tls.Config, center, node string) (Transport, error) {
	return dialMQTT(ctx, b, conf, center, node, false)
}

// DialReports never subscribes on Edge. The Center has one read-only
// subscription, independent of all management traffic.
func DialReports(ctx context.Context, b Broker, conf *tls.Config, center, node string) (Transport, error) {
	return dialMQTT(ctx, b, conf, center, node, true)
}

// DialLocalReports is restricted to the Center's deployment-owned gateway
// upstream. The upstream is never supplied by a peer or a ticket. Only a
// read-only ephemeral subscription is used on this private hop.
func DialLocalReports(ctx context.Context, upstream string, b Broker, conf *tls.Config, center string) (Transport, error) {
	if !validCenter(center) && center != "+" || b.Username != UserPrefix+"center" || !b.Valid() || conf == nil || conf.InsecureSkipVerify {
		return nil, ErrInvalid
	}
	if !validMQTTUpstream(upstream) {
		return nil, ErrInvalid
	}
	u, _ := url.Parse(upstream)
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	cfg, err := websocket.NewConfig(upstream, "https://"+u.Host)
	if err != nil {
		return nil, ErrInvalid
	}
	cfg.Protocol = []string{"mqtt"}
	cfg.TlsConfig = conf
	ws, err := cfg.DialContext(ctx)
	if err != nil {
		return nil, err
	}
	ws.PayloadType = websocket.BinaryFrame
	ws.MaxPayloadBytes = maxFrame + 4096
	return connectMQTT(ctx, ws, b, center, "", true)
}

func dialMQTT(ctx context.Context, b Broker, conf *tls.Config, center, node string, reportsOnly bool) (Transport, error) {
	allReports := reportsOnly && node == "" && center == "+" && b.Username == UserPrefix+"center"
	if !validCenter(center) && !allReports || node != "" && !segment.MatchString(node) || !b.Valid() || conf == nil || conf.InsecureSkipVerify {
		return nil, ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	u, _ := url.Parse(b.URL)
	var conn net.Conn
	if u.Scheme == "wss" {
		if u.Path == "" {
			u.Path = "/mqtt"
		}
		cfg, err := websocket.NewConfig(u.String(), "https://"+u.Host)
		if err != nil {
			return nil, ErrInvalid
		}
		cfg.Protocol = []string{"mqtt"}
		cfg.TlsConfig = conf
		ws, err := cfg.DialContext(ctx)
		if err != nil {
			return nil, err
		}
		ws.PayloadType = websocket.BinaryFrame
		ws.MaxPayloadBytes = maxFrame + 4096
		conn = ws
	} else {
		port := u.Port()
		if port == "" {
			port = "8883"
		}
		d := tls.Dialer{Config: conf}
		c, err := d.DialContext(ctx, "tcp", net.JoinHostPort(u.Hostname(), port))
		if err != nil {
			return nil, err
		}
		conn = c
	}
	return connectMQTT(ctx, conn, b, center, node, reportsOnly)
}

func connectMQTT(ctx context.Context, conn net.Conn, b Broker, center, node string, reportsOnly bool) (Transport, error) {
	m := &mqttConn{conn: conn, packets: make(chan packet, 32), done: make(chan struct{})}
	m.client = paho.NewClient(paho.ClientConfig{Conn: packets.NewThreadSafeConn(conn), PacketTimeout: 5 * time.Second, OnPublishReceived: []func(paho.PublishReceived) (bool, error){m.onMessage}})
	maxSize := uint32(maxFrame + 4096)
	ack, err := m.client.Connect(ctx, &paho.Connect{ClientID: b.ClientID, Username: b.Username, UsernameFlag: true, Password: []byte(b.Password), PasswordFlag: true, CleanStart: true, KeepAlive: 30, Properties: &paho.ConnectProperties{MaximumPacketSize: &maxSize}})
	if err != nil || ack == nil || ack.ReasonCode != 0 || ack.SessionPresent {
		m.Close()
		return nil, ErrOffline
	}
	sub := topic(center, node, "down")
	if node == "" {
		sub = topic(center, "+", "up")
	}
	if reportsOnly {
		if node != "" {
			return m, nil
		}
		sub = topic(center, "+", "report")
		if center == "+" {
			sub = AllReports
		}
	}
	result, err := m.client.Subscribe(ctx, &paho.Subscribe{Subscriptions: []paho.SubscribeOptions{{Topic: sub, QoS: 1, RetainHandling: 2, RetainAsPublished: true}}})
	if err != nil || result == nil || len(result.Reasons) != 1 || result.Reasons[0] != 1 {
		m.Close()
		return nil, ErrOffline
	}
	return m, nil
}
func (m *mqttConn) onMessage(msg paho.PublishReceived) (bool, error) {
	p := msg.Packet
	if p == nil || p.Retain || p.QoS != 1 || p.Properties == nil || len(p.Payload) > maxFrame || len(p.Properties.CorrelationData) > sessionLength {
		return true, nil
	}
	incoming := packet{data: p.Payload, topic: p.Topic, response: p.Properties.ResponseTopic, correlation: string(p.Properties.CorrelationData)}
	select {
	case m.packets <- incoming:
	case <-m.done:
	default:
		// Backpressure must not block the MQTT reader (including PUBACK).
		m.Close()
	}
	return true, nil
}
func (m *mqttConn) receive(ctx context.Context) (packet, error) {
	select {
	case p := <-m.packets:
		return p, nil
	case <-m.done:
		return packet{}, ErrOffline
	case <-m.client.Done():
		return packet{}, ErrOffline
	case <-ctx.Done():
		return packet{}, ctx.Err()
	}
}
func (m *mqttConn) send(ctx context.Context, p packet) error {
	ack, err := m.client.Publish(ctx, &paho.Publish{QoS: 1, Topic: p.topic, Payload: p.data, Properties: &paho.PublishProperties{ResponseTopic: p.response, CorrelationData: []byte(p.correlation), MessageExpiry: &p.ttl}})
	if err != nil || ack == nil || ack.ReasonCode != 0 {
		return ErrOffline
	}
	return nil
}
func (m *mqttConn) Close() { m.once.Do(func() { close(m.done); _ = m.conn.Close() }) }
