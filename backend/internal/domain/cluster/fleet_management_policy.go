package cluster

import (
	"backend/internal/config"
	"backend/internal/fleetlink"
)

// The empty database value denotes a pre-v2 HTTPS callback. It is never a
// recovery transport for a node enrolled with an outbound mode.
func (s *Service) managementPreference() string {
	if s.cfg.ManagementTransport == "" {
		return "auto"
	}
	return s.cfg.ManagementTransport
}
func (s *Service) legacyEnrollmentAllowed() bool { return s.managementPreference() == fleetlink.HTTPS }

// SaaS hosts the management socket and owns the broker. Local credentials
// are never negotiated on a cloud enrollment.
func cloudOutboundAllowed(mode string, external bool) bool {
	return mode == fleetlink.WSS && !external
}

func (s *Service) legacyCallbackAllowed() bool {
	return s.managementPreference() == "auto" || s.legacyEnrollmentAllowed()
}
func (s *Service) acceptsManagement(mode string) bool {
	switch s.managementPreference() {
	case "auto":
		return mode == "" || fleetlink.Outbound(mode)
	case fleetlink.HTTPS:
		return mode == ""
	default:
		return fleetlink.Outbound(mode) && mode == s.managementPreference()
	}
}

// The Center supplies the defaults. An operator may explicitly use HTTPS
// for data without changing the authenticated management transport.
func (s *Service) channelPlan(mode, requestedData string) (fleetlink.Plan, error) {
	return enterpriseFleet.plan(s.cfg, mode, requestedData)
}

func (r fleetProviders) plan(cfg config.ClusterConf, mode, requestedData string) (fleetlink.Plan, error) {
	broker, err := r.broker(cfg)
	if err != nil {
		return fleetlink.Plan{}, err
	}
	if requestedData == "" || requestedData == "auto" {
		requestedData = cfg.DataTransport
	}
	return r.registry.Select(mode, requestedData, broker)
}
