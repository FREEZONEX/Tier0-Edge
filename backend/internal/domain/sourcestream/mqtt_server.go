package sourcestream

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"

	"backend/internal/domain/mqtt"
	"backend/internal/repo"
	"gorm.io/gorm"
)

// ConfigureLocalBroker is called at startup before health checks and Stream watches.
func (s *Service) ConfigureLocalBroker(ctx context.Context, endpoint string) error {
	def := SourceDefinition{Name: "Local Broker", Protocol: MQTT, Role: ClientRole, RuntimeLocation: "local", Endpoint: "mqtt://managed", MQTT: &MQTTOptions{ClientID: "local-broker", QoS: 1}}
	document, err := json.Marshal(def)
	if err != nil {
		return err
	}
	if err = repo.NewSourceStreamRepo(ctx).ReconcileLocalBroker(ctx, string(document), endpoint != ""); err != nil {
		return err
	}
	s.localBrokerEndpoint = endpoint
	s.mqttServerDisabled = endpoint == ""
	return nil
}

func (s *Service) checkMQTTServer(def SourceDefinition) error {
	if s.mqttServerDisabled && def.Protocol == MQTT && def.ConnectionRole() == ServerRole {
		return mqtt.ErrManagedDisabled
	}
	return nil
}

// Use the device-facing listener declared by the deployment, even when viewed through another Fleet node.
func PublicMQTTSourceBroker() string {
	raw := strings.TrimSpace(os.Getenv("EMQX_EXTERNAL_BROKER_HOST"))
	if raw == "" {
		host := strings.Trim(strings.TrimSpace(os.Getenv("ENTRANCE_DOMAIN")), "[]")
		if host == "" || strings.ContainsAny(host, "/?#@") || (strings.Contains(host, ":") && net.ParseIP(host) == nil) {
			return ""
		}
		port := os.Getenv("OS_MQTT_TCP_PORT")
		if port == "" {
			port = "1883"
		}
		raw = "tcp://" + net.JoinHostPort(host, port)
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Hostname() == "" || u.RawQuery != "" || u.Fragment != "" || u.Path != "" && u.Path != "/" {
		return ""
	}
	switch u.Scheme {
	case "tcp", "mqtt":
		u.Scheme = "mqtt"
	case "ssl", "tls", "mqtts":
		u.Scheme = "mqtts"
	default:
		return ""
	}
	return u.String()
}

// The dollar-prefixed namespace is not matched by unrelated MQTT #/+ filters.
// Credential rotation also changes the wire namespace, isolating cached sessions.
func MQTTServerPrefix(sourceID int64, credentialRef string) string {
	return fmt.Sprintf("$tier0/source/%d/%s/", sourceID, credentialRef)
}

func MQTTServerClientPrefix(sourceID int64, credentialRef string) string {
	return fmt.Sprintf("source-device-%d-%s-", sourceID, credentialRef)
}

func mqttSourceIdentity(username, clientID string) (int64, string, string, bool) {
	parts := strings.SplitN(username, ":", 4)
	if len(parts) != 4 || parts[0] != "source" {
		return 0, "", "", false
	}
	id, err := strconv.ParseInt(parts[1], 10, 64)
	prefix := MQTTServerClientPrefix(id, parts[2])
	valid := err == nil && id > 0 && parts[1] == strconv.FormatInt(id, 10) && parts[2] != "" && parts[3] != "" &&
		len(clientID) <= 256 && strings.HasPrefix(clientID, prefix) && len(clientID) > len(prefix)
	return id, parts[2], parts[3], valid
}

func (s *Service) mqttSourceAccess(ctx context.Context, username, clientID string) (SourceDefinition, Credential, int64, bool, error) {
	id, ref, user, ok := mqttSourceIdentity(username, clientID)
	if !ok {
		return SourceDefinition{}, Credential{}, 0, false, nil
	}
	r := repo.NewSourceStreamRepo(ctx)
	source, stored, err := r.SourceCredentialSnapshot(ctx, id, ref)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return SourceDefinition{}, Credential{}, 0, false, nil
	}
	if err != nil {
		return SourceDefinition{}, Credential{}, 0, false, err
	}
	var def SourceDefinition
	if source.DesiredState == "disabled" || json.Unmarshal([]byte(source.Document), &def) != nil ||
		def.Protocol != MQTT || def.ConnectionRole() != ServerRole || def.CredentialRef != ref || def.Validate() != nil {
		return SourceDefinition{}, Credential{}, 0, false, nil
	}
	credential, err := s.cipher.Open(id, stored.Ciphertext)
	if err != nil {
		return SourceDefinition{}, Credential{}, 0, false, nil
	}
	def, credential, err = s.resolveSourceTLS(ctx, id, def, credential)
	if err != nil || credential.Kind != "basic" || credential.Username != user {
		return SourceDefinition{}, Credential{}, 0, false, nil
	}
	current, err := r.SourceConfigurationCurrent(ctx, id, source.ConfigRevision)
	if err != nil {
		return SourceDefinition{}, Credential{}, 0, false, err
	}
	return def, credential, id, current, nil
}

// Source credentials are scoped device identities, never Broker superusers.
func (s *Service) AuthenticateMQTTSource(ctx context.Context, username, password, clientID string) (bool, error) {
	_, credential, _, allowed, err := s.mqttSourceAccess(ctx, username, clientID)
	if !allowed || err != nil {
		return false, err
	}
	a, b := sha256.Sum256([]byte(password)), sha256.Sum256([]byte(credential.Secret))
	return subtle.ConstantTimeCompare(a[:], b[:]) == 1, nil
}

func (s *Service) AuthorizeMQTTSource(ctx context.Context, username, clientID, topic, action string) (bool, error) {
	def, _, id, allowed, err := s.mqttSourceAccess(ctx, username, clientID)
	if !allowed || err != nil {
		return false, err
	}
	prefix := MQTTServerPrefix(id, def.CredentialRef)
	if !strings.HasPrefix(topic, prefix) {
		return false, nil
	}
	local := strings.TrimPrefix(topic, prefix)
	filters := []string{}
	switch action {
	case "publish":
		filters = append(filters, def.MQTT.TopicFilters...)
		if def.MQTT.ReplyTopic != "" {
			filters = append(filters, strings.ReplaceAll(def.MQTT.ReplyTopic, "{correlationId}", "+"))
		}
		if !validMQTTTopic(local, false) {
			return false, nil
		}
	case "subscribe":
		filters = append(filters, def.MQTT.ServerSubscribeTopics...)
		if def.MQTT.RequestTopic != "" {
			filters = append(filters, def.MQTT.RequestTopic)
		}
	default:
		return false, nil
	}
	for _, filter := range filters {
		if local == filter || (!strings.ContainsAny(local, "+#") && mqttFilterMatches(filter, local)) {
			return true, nil
		}
	}
	return false, nil
}
