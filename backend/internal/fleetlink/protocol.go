// Package fleetlink carries typed Fleet messages over Edge-initiated
// connections. Issuing a ticket requires a fresh installation proof over HTTPS.
// No broker principal, URL or caller credential grants a business operation.
package fleetlink

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"regexp"
	"time"

	"github.com/google/uuid"
)

const (
	WSS           = "wss"
	MQTT          = "mqtt5"
	Path          = "/api/node/v2/fleet/session"
	SessionScope  = "management.session"
	MaxBody       = 1 << 20
	maxFrame      = 2 << 20
	sessionLength = 36
	heartbeat     = 15 * time.Second
	stale         = 3 * heartbeat
	maxLifetime   = 135 * time.Second
	handshake     = 30 * time.Second
)

var (
	ErrInvalid  = errors.New("invalid Fleet session or message")
	ErrOffline  = errors.New("Fleet management session unavailable")
	ErrUnknown  = errors.New("Fleet operation outcome unknown")
	segment     = regexp.MustCompile("^[A-Za-z0-9_-]{1,128}$")
	cloudCenter = regexp.MustCompile("^cloud:[A-Za-z0-9_.-]{1,128}:[A-Za-z0-9_-]{1,128}$")
)

func Outbound(mode string) bool { return Providers().Supports(mode, ManagementChannel) }

func validCenter(id string) bool { return segment.MatchString(id) || cloudCenter.MatchString(id) }

// Keep signed center IDs intact. An encoded cloud ID cannot collide with
// an enterprise ID or introduce another MQTT topic level.
func centerSegment(id string) string {
	if segment.MatchString(id) {
		return id
	}
	return "~" + base64.RawURLEncoding.EncodeToString([]byte(id))
}

type nodeKey struct{ center, node string }

func (b Binding) key() nodeKey { return nodeKey{b.Center, b.Node} }

// Key also scopes data connections and distributed routes by tenant.
func (b Binding) Key() string { return centerSegment(b.Center) + "/" + b.Node }

// Binding is immutable for a session. A switch or reinstall needs a new ticket.
type Binding struct {
	Center       string `json:"centerId"`
	Node         string `json:"nodeId"`
	Installation string `json:"installationId"`
	Mode         string `json:"mode"`
	Registered   int64  `json:"registeredAt"`
}

func (b Binding) valid() bool { return Providers().validBinding(b) }

func (r Registry) validBinding(b Binding) bool {
	return validCenter(b.Center) && segment.MatchString(b.Node) && segment.MatchString(b.Installation) && r.Supports(b.Mode, ManagementChannel) && b.Registered > 0
}
func (b Binding) topic(direction string) string {
	return topic(b.Center, b.Node, direction)
}

// Ticket is returned only over authenticated HTTPS. The random key never
// enters MQTT, a WebSocket URL, connection.json, or the operation journal.
type Ticket struct {
	Broker *Broker `json:"broker,omitempty"`
	Report string  `json:"report,omitempty"`
	Binding
	ID         string `json:"sessionId"`
	Key        []byte `json:"key"`
	OpenBefore int64  `json:"openBefore"`
}

// Matches binds the unsigned exchange response to the plan authenticated
// at enrollment. External brokers must never receive advertised credentials.
func (r Registry) Matches(t Ticket, p Plan) bool {
	if !r.Valid(p) || t.Mode != p.Management || t.Report != p.Report {
		return false
	}
	if p.BrokerURL == "" {
		return t.Broker == nil
	}
	provider, _ := r.Lookup(p.Report, ReportChannel)
	return t.Broker != nil && t.Broker.URL == p.BrokerURL && provider.validLogin(*t.Broker)
}

func NewTicket(b Binding) (Ticket, error) { return Providers().newTicket(b) }

func (r Registry) newTicket(b Binding) (Ticket, error) {
	if !r.validBinding(b) {
		return Ticket{}, ErrInvalid
	}
	t := Ticket{Binding: b, Report: b.Mode, ID: uuid.NewString(), Key: make([]byte, 32), OpenBefore: time.Now().Add(handshake).UnixMilli()}
	_, err := rand.Read(t.Key)
	return t, err
}

type Request struct {
	ReceiptOnly bool              `json:"receiptOnly,omitempty"`
	Scope       string            `json:"scope"`
	Resource    string            `json:"resource"`
	Token       string            `json:"token"`
	Body        []byte            `json:"body"`
	Headers     map[string]string `json:"headers,omitempty"`
}
type Result struct {
	Status int    `json:"status"`
	Body   []byte `json:"body"`
}
type message struct {
	Kind    string          `json:"kind"`
	ID      string          `json:"id,omitempty"`
	Expires int64           `json:"expires"`
	Seq     uint64          `json:"seq,omitempty"`
	Request *Request        `json:"request,omitempty"`
	Result  *Result         `json:"result,omitempty"`
	Event   json.RawMessage `json:"event,omitempty"`
}

type packet struct {
	data                         []byte
	topic, response, correlation string
	ttl                          uint32
}

func (p packet) id() string {
	if len(p.data) <= sessionLength || len(p.data) > maxFrame {
		return ""
	}
	return string(p.data[:sessionLength])
}

// Transport has exactly one reader. Writes may come from concurrent calls.
// A Center MQTT transport can carry multiple individually authenticated sessions.
type Transport interface {
	send(context.Context, packet) error
	receive(context.Context) (packet, error)
	Close()
}

type codec struct {
	Binding
	id       string
	aead     cipher.AEAD
	brokered bool
}

func newCodec(t Ticket) (*codec, error) { return Providers().newCodec(t) }

func (r Registry) newCodec(t Ticket) (*codec, error) {
	if !r.validBinding(t.Binding) || len(t.Key) != 32 || len(t.ID) != sessionLength || uuid.Validate(t.ID) != nil || t.OpenBefore < time.Now().UnixMilli() || t.OpenBefore > time.Now().Add(handshake+time.Minute).UnixMilli() {
		return nil, ErrInvalid
	}
	if !r.sessionChannels(t.Mode, t.Report) {
		return nil, ErrInvalid
	}
	management, _ := r.Lookup(t.Mode, ManagementChannel)
	report, _ := r.Lookup(t.Report, ReportChannel)
	if t.Broker != nil && !report.validLogin(*t.Broker) {
		return nil, ErrInvalid
	}
	block, err := aes.NewCipher(t.Key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	return &codec{Binding: t.Binding, id: t.ID, aead: aead, brokered: management.Brokered()}, nil
}

// Bind direction, route, session and installation. Even a broker that rewrites
// properties cannot redirect a reply or turn an event into a command.
func (c *codec) aad(direction string) []byte {
	return []byte(c.topic(direction) + "/" + c.Installation + "/" + c.Mode + "/" + c.id)
}
func (c *codec) route(direction string, m message) packet {
	p := packet{topic: c.topic(direction)}
	switch m.Kind {
	case "call":
		p.response = c.topic("up")
		p.correlation = m.ID
	case "accepted", "result":
		p.correlation = m.ID
	}
	return p
}
func (c *codec) send(ctx context.Context, t Transport, direction string, m message) error {
	if m.Expires == 0 {
		m.Expires = time.Now().Add(handshake).UnixMilli()
	}
	remaining := time.Until(time.UnixMilli(m.Expires))
	if remaining <= 0 || remaining > maxLifetime {
		return ErrInvalid
	}
	raw, err := json.Marshal(m)
	if err != nil || len(raw)+sessionLength+c.aead.Overhead() > maxFrame {
		return ErrInvalid
	}
	p := c.route(direction, m)
	p.ttl = uint32((remaining + time.Second - 1) / time.Second)
	p.data = c.aead.Seal([]byte(c.id), nil, raw, c.aad(direction))
	sendCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return t.send(sendCtx, p)
}
func (c *codec) decode(p packet, direction string) (message, error) {
	var m message
	if p.id() != c.id {
		return m, ErrInvalid
	}
	raw, err := c.aead.Open(nil, nil, p.data[sessionLength:], c.aad(direction))
	if err != nil || json.Unmarshal(raw, &m) != nil {
		return m, ErrInvalid
	}
	remaining := time.Until(time.UnixMilli(m.Expires))
	if remaining <= 0 || remaining > maxLifetime+30*time.Second {
		return m, ErrInvalid
	}
	if c.brokered || direction == "report" {
		expected := c.route(direction, m)
		if p.topic != expected.topic || p.response != expected.response || p.correlation != expected.correlation {
			return m, ErrInvalid
		}
	}
	return m, nil
}
