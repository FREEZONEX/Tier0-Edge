package sourcestream

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	domainmqtt "backend/internal/domain/mqtt"
	"backend/internal/repo"
	"backend/internal/streamexec"
)

const mqttPublishResource = "mqtt-publish"

func dynamicMQTTSource(def SourceDefinition) bool {
	return def.Protocol == MQTT && def.ConnectionRole() == ClientRole && def.SourceType == "" && def.MQTT != nil &&
		(def.MQTT.PayloadFormat == "" || def.MQTT.PayloadFormat == "json")
}

// An empty topic checks whether the Source can grant this capability at publication.
// Runtime resolves and validates a nonempty topic before asking for the actual grant.
func (s *Service) allowsDynamicMQTTPublish(ctx context.Context, row repo.Source, def SourceDefinition, topic string) (bool, error) {
	if !dynamicMQTTSource(def) {
		return false, nil
	}
	if row.Builtin == repo.LocalBrokerSource {
		return topic == "" || domainmqtt.LocalBrokerPublishTopic(topic), nil
	}
	if allowed := def.MQTT.PublishTopics; len(allowed) > 0 {
		return topic == "" || slices.Contains(allowed, topic), nil
	}
	if def.MQTT.DeviceIdentity {
		return false, nil
	}
	return s.mqttConnectionOnlyDirect(ctx, row, def)
}

func (s *Service) resolveMQTTPublish(ctx context.Context, row repo.Source, def SourceDefinition, call streamexec.ProgramCall) (streamexec.ProgramCall, error) {
	var envelope map[string]json.RawMessage
	var topic string
	if call.Kind != "source.publish" || json.Unmarshal(call.Input, &envelope) != nil || len(envelope) != 2 ||
		len(envelope["payload"]) == 0 || json.Unmarshal(envelope["topic"], &topic) != nil ||
		strings.TrimSpace(topic) == "" || len("mqtt:")+len(topic) > streamexec.MaxProgramResourceRefBytes || !validMQTTTopic(topic, false) {
		return call, streamexec.ErrSourceDenied
	}
	allowed, err := s.allowsDynamicMQTTPublish(ctx, row, def, topic)
	if err != nil {
		return call, err
	}
	if !allowed {
		return call, streamexec.ErrSourceDenied
	}
	call.ResourceRef = "mqtt:" + topic
	call.Input = envelope["payload"]
	return call, nil
}
