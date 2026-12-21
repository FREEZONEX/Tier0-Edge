package fleetlink

import (
	"context"
	"crypto/tls"
	"regexp"
	"slices"
)

// A protocol can serve several logical channels. A management transport is
// never inferred from a data transport, even if they share the same carrier.
type Channel uint8

const (
	ManagementChannel Channel = 1 << iota
	ReportChannel
	DataChannel
	allChannels = ManagementChannel | ReportChannel | DataChannel
)

// BrokerConfig is local policy. A signed Plan never includes the external
// broker endpoint, gateway upstream or credentials.
type BrokerConfig struct {
	Provider string
	URL      string
	External bool
}

type BrokerDial func(ctx context.Context, channel Channel, login Broker, conf *tls.Config, center, node, upstream string) (Transport, error)

// Provider describes the wire capabilities shared by the two products.
// A broker multiplexes authenticated sessions. It owns endpoint validation,
// credentials, ticket issuance and dialing. A private upstream is optional.
type Provider struct {
	Name             string
	Channels         Channel
	ValidBrokerURL   func(string) bool
	BrokerCarrier    func(string) string
	ValidCredentials func(Broker) bool
	ValidUpstream    func(string) bool
	IssueBroker      func(endpoint, node, session string) *Broker
	IssueSubscriber  func(h *Hub, endpoint string, channel Channel) Broker
	DialBroker       BrokerDial
}

func (p Provider) Brokered() bool { return p.DialBroker != nil }

func (p Provider) valid() bool {
	if !providerName.MatchString(p.Name) || p.Name == "auto" || p.Channels == 0 || p.Channels & ^allChannels != 0 {
		return false
	}
	// "https" in a management preference is reserved for legacy callbacks.
	if p.Name == HTTPS && p.Channels != DataChannel {
		return false
	}
	if p.Brokered() {
		return p.Channels&ReportChannel != 0 && p.ValidBrokerURL != nil && p.ValidCredentials != nil && p.IssueBroker != nil && p.IssueSubscriber != nil
	}
	// Dedicated transports can publish reports on their management session.
	return p.ValidBrokerURL == nil && p.BrokerCarrier == nil && p.ValidCredentials == nil && p.ValidUpstream == nil && p.IssueBroker == nil && p.IssueSubscriber == nil &&
		(p.Channels&ReportChannel == 0 || p.Channels&ManagementChannel != 0)
}

// Registry is a snapshot. Construction copies its input and lookups return
// values, so an existing signed plan cannot be reinterpreted by registration.
type Registry struct{ entries []Provider }

var providerName = regexp.MustCompile("^[a-z][a-z0-9._-]{0,31}$")

func NewRegistry(entries ...Provider) (Registry, error) {
	if len(entries) == 0 {
		return Registry{}, ErrInvalid
	}
	r := Registry{entries: slices.Clone(entries)}
	for i, p := range r.entries {
		if !p.valid() {
			return Registry{}, ErrInvalid
		}
		for _, prev := range r.entries[:i] {
			if prev.Name == p.Name {
				return Registry{}, ErrInvalid
			}
		}
	}
	return r, nil
}

var builtins = func() Registry {
	r, err := NewRegistry(
		Provider{Name: WSS, Channels: ManagementChannel | ReportChannel | DataChannel},
		mqttProvider(),
		Provider{Name: HTTPS, Channels: DataChannel},
	)
	if err != nil {
		panic(err)
	}
	return r
}()

func Providers() Registry { return builtins }

// Entries is a copy for binding deployment-specific factories at startup.
func (r Registry) Entries() []Provider { return slices.Clone(r.entries) }

func (r Registry) Lookup(protocol string, channel Channel) (Provider, bool) {
	for _, p := range r.entries {
		if p.Name == protocol && channel != 0 && p.Channels&channel == channel {
			return p, true
		}
	}
	return Provider{}, false
}

func (r Registry) Supports(protocol string, channel Channel) bool {
	_, ok := r.Lookup(protocol, channel)
	return ok
}

// ReportCarrier describes the Edge-facing carrier, never the private
// subscriber upstream. A pinned external endpoint is local to the operator.
func (r Registry) ReportCarrier(plan Plan, externalURL string) string {
	p, ok := r.Lookup(plan.Report, ReportChannel)
	if !ok || p.BrokerCarrier == nil || !r.Valid(plan) {
		return ""
	}
	endpoint := plan.BrokerURL
	if plan.External {
		endpoint = externalURL
	}
	if !p.ValidBrokerURL(endpoint) {
		return ""
	}
	return p.BrokerCarrier(endpoint)
}

// A deployment-owned upstream is never taken from a registration or ticket.
func (r Registry) ValidBrokerUpstream(protocol, raw string) bool {
	p, ok := r.Lookup(protocol, ReportChannel)
	return ok && p.ValidUpstream != nil && p.ValidUpstream(raw)
}

// SubscriberLogin creates a local Center identity for a managed broker.
// An external broker always uses credentials provided by the operator.
func (r Registry) SubscriberLogin(h *Hub, cfg BrokerConfig, channel Channel) (Broker, error) {
	p, ok := r.Lookup(cfg.Provider, channel)
	if h == nil || cfg.External || !ok || !p.Brokered() || (channel != ManagementChannel && channel != ReportChannel) || !p.ValidBrokerURL(cfg.URL) {
		return Broker{}, ErrInvalid
	}
	login := p.IssueSubscriber(h, cfg.URL, channel)
	if login.URL != cfg.URL || !p.validLogin(login) {
		return Broker{}, ErrInvalid
	}
	return login, nil
}

func (r Registry) DialBroker(ctx context.Context, protocol string, channel Channel, login Broker, conf *tls.Config, center, node, upstream string) (Transport, error) {
	p, ok := r.Lookup(protocol, channel)
	if !ok || !p.Brokered() || channel != ManagementChannel && channel != ReportChannel ||
		upstream != "" && (node != "" || channel != ReportChannel || !r.ValidBrokerUpstream(protocol, upstream)) || !p.validLogin(login) {
		return nil, ErrInvalid
	}
	return p.DialBroker(ctx, channel, login, conf, center, node, upstream)
}

func (p Provider) validLogin(b Broker) bool {
	return p.Brokered() && p.ValidBrokerURL(b.URL) && p.ValidCredentials(b)
}

func (r Registry) sessionChannels(management, report string) bool {
	m, ok := r.Lookup(management, ManagementChannel)
	e, reports := r.Lookup(report, ReportChannel)
	// One plan contains at most one broker binding. Separate event traffic
	// can only use a broker alongside a dedicated management connection.
	return ok && reports && (management == report || !m.Brokered() && e.Brokered())
}

// Legacy registrations have no signed plan. Only a default preference or
// explicit HTTPS can be satisfied by their original data endpoint.
func LegacyDataPreference(name string) bool {
	return name == "" || name == "auto" || name == HTTPS
}
