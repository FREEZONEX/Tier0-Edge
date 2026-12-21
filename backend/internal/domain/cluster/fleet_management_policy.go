package cluster

import (
	"crypto/ed25519"

	"backend/internal/config"
	"backend/internal/fleetlink"
	"backend/internal/repo"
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

func (s *Service) negotiateManagement(action string, p FleetEnrollmentProof, node repo.FleetCollaborationNode, r *fleetCenterRegistration, key ed25519.PrivateKey) error {
	mode := s.managementPreference()
	switch mode {
	case "auto":
		mode = fleetlink.WSS
	case fleetlink.HTTPS:
		mode = ""
	default:
		if !fleetlink.Outbound(mode) {
			return ErrInvalid
		}
	}
	if node.RegistrationStatus == "registered" {
		// Only an explicit outbound policy plus authenticated re-registration
		// may upgrade a legacy registration. Never change an outbound binding.
		if node.ManagementTransport != "" || s.managementPreference() == "auto" {
			mode = node.ManagementTransport
		}
	}
	if !s.acceptsManagement(mode) {
		return ErrUnauthorized
	}
	r.ManagementTransport = mode
	r.Channels = fleetlink.Plan{}
	if action == "network" {
		return nil
	}
	if mode == "" && !fleetlink.LegacyDataPreference(p.DataTransport) {
		return ErrInvalid
	}
	if mode != "" {
		var err error
		r.Channels, err = s.channelPlan(mode, p.DataTransport)
		if err != nil {
			return ErrInvalid
		}
	}
	if action == "prepare" {
		if p.ManagementTransport != "auto" && p.ManagementTransport != mode && !(mode == "" && p.ManagementTransport == fleetlink.HTTPS) {
			return ErrUnauthorized
		}
		r.Challenge = ""
		if mode != "" {
			r.Challenge = fleetlink.SignChallenge(p, r.CenterID, r.Channels, key)
		}
		return nil
	}
	if p.ManagementTransport != mode || p.Channels != r.Channels || mode != "" && p.CenterID != r.CenterID {
		return ErrUnauthorized
	}
	if action == "verify" && node.ManagementTransport != mode {
		return ErrUnauthorized
	}
	if action == "register" && mode != "" && !fleetlink.CheckChallenge(p, r.CenterID, r.Channels, p.Challenge, key.Public().(ed25519.PublicKey)) {
		return ErrUnauthorized
	}
	return nil
}
