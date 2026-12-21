package cluster

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"os"

	"backend/internal/config"
	"backend/internal/domain/license"
	"backend/internal/fleetlink"
)

func mqttProvider() fleetProvider {
	return fleetProvider{
		name: fleetlink.MQTT,
		dial: (*Service).dialManagementMQTT,
		broker: func(c config.ClusterConf) (string, bool) {
			return c.ManagementMQTTURL, c.ManagementMQTTFile != ""
		},
		validate: validateFleetMQTT,
	}
}

func validateFleetMQTT(c config.ClusterConf) error {
	if url := c.ManagementMQTTURL; (url != "" || c.ManagementMQTTFile != "") && !fleetlink.ValidBrokerURL(url) {
		return errors.New("Fleet MQTT requires a secure mqtts or wss URL without credentials")
	}
	if c.ManagementMQTTFile != "" && c.ManagementTransport == fleetlink.HTTPS {
		return errors.New("external Fleet MQTT requires outbound management")
	}
	if upstream := c.ManagedReportUpstream; upstream != "" && (c.ManagementMQTTURL == "" || c.ManagementMQTTFile != "" || !fleetlink.Providers().ValidBrokerUpstream(fleetlink.MQTT, upstream)) {
		return errors.New("invalid Fleet MQTT report upstream")
	}
	return nil
}

func (s *Service) AuthenticateFleetMQTT(user, password, client string) bool {
	return s.CollaborationEnabled() && license.Default().IsHost() && s.cfg.ManagementMQTTFile == "" && s.management.hub.Authenticate(user, password, client)
}
func (s *Service) AuthorizeFleetMQTT(user, client, target, action string) bool {
	if !s.CollaborationEnabled() || !license.Default().IsHost() || s.cfg.ManagementMQTTFile != "" {
		return false
	}
	center, err := s.installationID()
	return err == nil && s.management.hub.Authorize(center, user, client, target, action)
}

// External brokers supply separate local service credentials. Never send
// those credentials to the endpoint advertised by a connection token.
func (s *Service) dialManagementMQTT(ctx context.Context, channel fleetlink.Channel, target sessionTarget) (fleetlink.Transport, error) {
	b, center, node := target.broker, target.center, target.node
	if file := s.cfg.ManagementMQTTFile; file != "" {
		raw, err := os.ReadFile(file)
		if err != nil || len(raw) > 16384 || b != nil {
			return nil, ErrInvalid
		}
		var local fleetlink.Broker
		if json.Unmarshal(raw, &local) != nil {
			return nil, ErrInvalid
		}
		local.URL = s.cfg.ManagementMQTTURL
		b = &local
	} else if node == "" {
		login, err := fleetlink.Providers().SubscriberLogin(&s.management.hub, fleetlink.BrokerConfig{Provider: fleetlink.MQTT, URL: s.cfg.ManagementMQTTURL}, channel)
		if err != nil {
			return nil, err
		}
		b = &login
	}
	if b == nil || !b.Valid() {
		return nil, ErrInvalid
	}
	roots, err := x509.SystemCertPool()
	if err != nil {
		return nil, err
	}
	if s.cfg.TLSCAFile != "" {
		ca, err := os.ReadFile(s.cfg.TLSCAFile)
		if err != nil || !roots.AppendCertsFromPEM(ca) {
			return nil, ErrInvalid
		}
	}
	conf := &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	var upstream string
	if channel == fleetlink.ReportChannel && node == "" && s.cfg.ManagementMQTTFile == "" {
		upstream = s.cfg.ManagedReportUpstream
	}
	return fleetlink.Providers().DialBroker(ctx, fleetlink.MQTT, channel, *b, conf, center, node, upstream)
}
