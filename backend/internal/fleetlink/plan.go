package fleetlink

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

const (
	PlanVersion = 2
	HTTPS       = "https"
)

// Plan is signed as part of the registration challenge. It contains only
// public endpoints. External report brokers require local credentials at
// both ends, which must never be sent to an advertised broker.
type Plan struct {
	Version    int    `json:"version"`
	Management string `json:"management"`
	Report     string `json:"report"`
	Data       string `json:"data"`
	BrokerURL  string `json:"brokerUrl,omitempty"`
	External   bool   `json:"external,omitempty"`
}

// SelectPlan has no deployment dependencies. A managed broker is available
// only when the Center has an advertised secure endpoint. Runtime failure
// never changes this choice. Explicit MQTT management is retained for sites
// that already pinned that mode.
func SelectPlan(mode, data, brokerURL string, external bool) (Plan, error) {
	return Providers().Select(mode, data, BrokerConfig{Provider: MQTT, URL: brokerURL, External: external})
}

func (r Registry) Select(management, data string, broker BrokerConfig) (Plan, error) {
	if data == "" || data == "auto" {
		data = WSS
	}
	p := Plan{Version: PlanVersion, Management: management, Data: data, Report: management}
	if broker != (BrokerConfig{}) {
		report, ok := r.Lookup(broker.Provider, ReportChannel)
		if !ok || !report.Brokered() || broker.URL != "" && !report.ValidBrokerURL(broker.URL) {
			return Plan{}, ErrInvalid
		}
		switch {
		case broker.External:
			p.Report, p.External = report.Name, true
		case broker.URL != "":
			p.Report, p.BrokerURL = report.Name, broker.URL
		}
	}
	if !r.Valid(p) {
		return Plan{}, ErrInvalid
	}
	return p, nil
}

func (p Plan) Valid() bool { return Providers().Valid(p) }

func (r Registry) Valid(p Plan) bool {
	if p.Version != PlanVersion || !r.Supports(p.Data, DataChannel) || !r.sessionChannels(p.Management, p.Report) {
		return false
	}
	report, _ := r.Lookup(p.Report, ReportChannel)
	if !report.Brokered() {
		return p.BrokerURL == "" && !p.External
	}
	return p.External && p.BrokerURL == "" || !p.External && report.ValidBrokerURL(p.BrokerURL)
}

// Signed structures have a fixed field order. Omitted v2 fields preserve the
// canonical v1 JSON for older installations.
type EnrollmentProof struct {
	ManagementTransport string `json:"managementTransport,omitempty"`
	CenterID            string `json:"centerId,omitempty"`
	Challenge           string `json:"challenge,omitempty"`
	TLSFingerprint      string `json:"tlsFingerprint,omitempty"`
	InstallationID      string `json:"installationId"`
	NodeID              string `json:"nodeId"`
	EnrollmentCode      string `json:"enrollmentCode"`
	PublicKey           string `json:"publicKey"`
	Endpoint            string `json:"endpoint"`
	NetworkNodeID       string `json:"networkNodeId"`
	Timestamp           int64  `json:"timestamp"`
	Nonce               string `json:"nonce"`
	DataTransport       string `json:"dataTransport,omitempty"`
	Channels            Plan   `json:"channels,omitzero"`
}
type BootstrapRequest struct {
	Action    string          `json:"action"`
	ClientID  string          `json:"clientId"`
	Proof     EnrollmentProof `json:"proof"`
	Signature string          `json:"signature"`
}
type ExchangeProof struct {
	CenterID       string `json:"centerId,omitempty"`
	InstallationID string `json:"installationId,omitempty"`
	ConsumerID     string `json:"consumerId,omitempty"`
	NodeID         string `json:"nodeId"`
	Scope          string `json:"scope"`
	ResourceID     string `json:"resourceId"`
	Timestamp      int64  `json:"timestamp"`
	Nonce          string `json:"nonce"`
}
type ExchangeRequest struct {
	Proof     ExchangeProof `json:"proof"`
	Signature string        `json:"signature"`
}

func (p EnrollmentProof) SigningBytes(action string) []byte {
	raw, _ := json.Marshal(p)
	return append([]byte("tier0-fleet-connection-v1/"+action+"\n"), raw...)
}
func (p ExchangeProof) SigningBytes() []byte {
	raw, _ := json.Marshal(p)
	return append([]byte("POST /api/node/v1/fleet/execution/tokens/exchange\n"), raw...)
}

func challengeInput(p EnrollmentProof, center string, plan Plan, at string) []byte {
	raw, _ := json.Marshal([]any{"tier0-fleet-management-v2", center, p.NodeID, p.InstallationID, p.PublicKey, plan, at})
	return raw
}
func SignChallenge(p EnrollmentProof, center string, plan Plan, key ed25519.PrivateKey) string {
	at := strconv.FormatInt(time.Now().UnixMilli(), 10)
	return at + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(key, challengeInput(p, center, plan, at)))
}
func CheckChallenge(p EnrollmentProof, center string, plan Plan, challenge string, key ed25519.PublicKey) bool {
	at, raw, ok := strings.Cut(challenge, ".")
	stamp, e := strconv.ParseInt(at, 10, 64)
	sig, err := base64.RawURLEncoding.DecodeString(raw)
	now := time.Now().UnixMilli()
	return ok && e == nil && err == nil && len(key) == ed25519.PublicKeySize && stamp >= now-60000 && stamp <= now+30000 && plan.Valid() && ed25519.Verify(key, challengeInput(p, center, plan, at), sig)
}
