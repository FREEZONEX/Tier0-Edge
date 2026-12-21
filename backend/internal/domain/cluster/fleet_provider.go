package cluster

import (
	"context"
	"errors"

	"backend/internal/config"
	"backend/internal/fleetlink"
)

// Wire capabilities live in fleetlink. Only this binding layer sees the
// installation configuration, certificate pinning and storage receipt APIs.
type fleetProvider struct {
	name     string
	dial     func(*Service, context.Context, fleetlink.Channel, sessionTarget) (fleetlink.Transport, error)
	broker   func(config.ClusterConf) (url string, external bool)
	validate func(config.ClusterConf) error
	data     storageTransport
}

type sessionTarget struct {
	origin, center, node, session string
	broker                        *fleetlink.Broker
}

type fleetProviders struct {
	registry fleetlink.Registry
	adapters map[string]fleetProvider
}

// Construct once. A missing or conflicting implementation is a startup
// defect, never a reason to silently reroute an authenticated channel.
var enterpriseFleet = func() fleetProviders {
	r, err := bindFleetProviders(fleetlink.Providers(), wssProvider(), mqttProvider(), httpsProvider())
	if err != nil {
		panic(err)
	}
	return r
}()

func bindFleetProviders(registry fleetlink.Registry, adapters ...fleetProvider) (fleetProviders, error) {
	entries := registry.Entries()
	if len(entries) == 0 || len(entries) != len(adapters) {
		return fleetProviders{}, ErrInvalid
	}
	r := fleetProviders{registry: registry, adapters: make(map[string]fleetProvider, len(entries))}
	for _, a := range adapters {
		if _, exists := r.adapters[a.name]; exists {
			return fleetProviders{}, ErrInvalid
		}
		a.data.name = a.name
		r.adapters[a.name] = a
	}
	for _, p := range entries {
		a, ok := r.adapters[p.Name]
		if !ok || p.Brokered() != (a.broker != nil) ||
			(p.Channels&(fleetlink.ManagementChannel|fleetlink.ReportChannel) != 0) != (a.dial != nil) ||
			(p.Channels&fleetlink.DataChannel != 0) != (a.data.send != nil) ||
			a.data.send != nil && a.data.receipt != receiptInline && a.data.receipt != receiptByPolling {
			return fleetProviders{}, ErrInvalid
		}
	}
	return r, nil
}

func ValidateFleetTransports(cfg config.ClusterConf) error {
	r := enterpriseFleet
	if mode := cfg.DataTransport; mode != "" && mode != "auto" && !r.registry.Supports(mode, fleetlink.DataChannel) {
		return errors.New("invalid FLEET_DATA_TRANSPORT")
	}
	if mode := cfg.ManagementTransport; mode != "" && mode != "auto" && mode != fleetlink.HTTPS && !r.registry.Supports(mode, fleetlink.ManagementChannel) {
		return errors.New("invalid FLEET_MANAGEMENT_TRANSPORT")
	}
	for _, a := range r.adapters {
		if a.validate != nil {
			if err := a.validate(cfg); err != nil {
				return err
			}
		}
	}
	_, err := r.broker(cfg)
	return err
}

// A plan carries exactly one optional report broker. Refuse competing
// configurations instead of letting registration order decide the route.
func (r fleetProviders) broker(cfg config.ClusterConf) (fleetlink.BrokerConfig, error) {
	var out fleetlink.BrokerConfig
	for name, a := range r.adapters {
		if a.broker == nil {
			continue
		}
		url, external := a.broker(cfg)
		if url == "" && !external {
			continue
		}
		p, _ := r.registry.Lookup(name, fleetlink.ReportChannel)
		if out.Provider != "" || !p.ValidBrokerURL(url) {
			return fleetlink.BrokerConfig{}, ErrInvalid
		}
		out = fleetlink.BrokerConfig{Provider: name, URL: url, External: external}
	}
	return out, nil
}

func (r fleetProviders) acceptsPlan(cfg config.ClusterConf, plan fleetlink.Plan) bool {
	if !r.registry.Valid(plan) {
		return false
	}
	a := r.adapters[plan.Report]
	if a.broker == nil {
		return true
	}
	url, external := a.broker(cfg)
	p, _ := r.registry.Lookup(plan.Report, fleetlink.ReportChannel)
	return external == plan.External && (!external || p.ValidBrokerURL(url))
}

func (s *Service) reportCarrier(p fleetlink.Plan) string {
	var endpoint string
	if broker := enterpriseFleet.adapters[p.Report].broker; p.External && broker != nil {
		endpoint, _ = broker(s.cfg)
	}
	return enterpriseFleet.registry.ReportCarrier(p, endpoint)
}

func (r fleetProviders) subscribe(ctx context.Context, s *Service, center string) (fleetlink.Transport, error) {
	b, err := r.broker(s.cfg)
	if err != nil || b.Provider == "" {
		return nil, ErrInvalid
	}
	channel := fleetlink.ReportChannel
	if s.managementPreference() == b.Provider {
		channel = fleetlink.ManagementChannel
	}
	if !r.registry.Supports(b.Provider, channel) {
		return nil, ErrInvalid
	}
	return r.adapters[b.Provider].dial(s, ctx, channel, sessionTarget{center: center})
}

func (r fleetProviders) openEdge(ctx context.Context, s *Service, c storageConnection, t fleetlink.Ticket) (*fleetlink.Edge, error) {
	if t.Mode != c.ManagementTransport || c.Channels != (fleetlink.Plan{}) &&
		(!r.acceptsPlan(s.cfg, c.Channels) || !r.registry.Matches(t, c.Channels)) {
		return nil, ErrUnauthorized
	}
	return r.registry.OpenEdge(ctx, t, func(ctx context.Context, name string, channel fleetlink.Channel, login *fleetlink.Broker) (fleetlink.Transport, error) {
		target := sessionTarget{origin: c.endpoint(), center: c.CenterID, node: c.NodeID, session: t.ID, broker: login}
		return r.adapters[name].dial(s, ctx, channel, target)
	})
}

func (r fleetProviders) stopData(s *Service) {
	for _, a := range r.adapters {
		if a.data.stop != nil {
			a.data.stop(s)
		}
	}
}
func (r fleetProviders) closeIdleData(s *Service) {
	for _, a := range r.adapters {
		if a.data.closeIdle != nil {
			a.data.closeIdle(s)
		}
	}
}
