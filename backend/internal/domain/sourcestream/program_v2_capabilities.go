package sourcestream

import (
	"backend/internal/kafkaread"
	"encoding/json"
	"slices"
	"strings"

	"backend/internal/streamexec"
)

// Resolve the same discovered resource for both publication and dispatch.
// Connection defaults must not replace a resource's station or write boundary.
func programV2ResourceDefinition(def SourceDefinition, resource *NativeResource) (SourceDefinition, error) {
	if resource == nil {
		return def, streamexec.ErrSourceDenied
	}
	if def.usesIndustrialDriver() {
		src, err := def.industrialReader()
		if err != nil || !src.HasResource(resource.ID) {
			return def, streamexec.ErrSourceDenied
		}
		return def, nil
	}
	if def.Protocol == OPCUA {
		if def.ConnectionRole() == ClientRole && def.OPCUA != nil && len(def.OPCUA.NodeIDs) == 0 && strings.HasPrefix(resource.ID, "opcua:") {
			nodeID := strings.TrimSpace(strings.TrimPrefix(resource.ID, "opcua:"))
			if nodeID == "" {
				return def, streamexec.ErrSourceDenied
			}
			options := *def.OPCUA
			options.NodeIDs = []string{nodeID}
			def.OPCUA = &options
		}
		return def, nil
	}
	switch def.Protocol {
	case OPCDA:
		item, ok := strings.CutPrefix(resource.ID, "opcda:")
		if !ok || def.OPCDA == nil || !slices.Contains(def.OPCDA.ItemIDs, item) {
			return def, streamexec.ErrSourceDenied
		}
		return def, nil
	case ModbusTCP:
		if def.Modbus == nil || !strings.HasPrefix(resource.ID, "modbus:") {
			return def, streamexec.ErrSourceDenied
		}
		raw, err := json.Marshal(resource.Metadata)
		var native ModbusRange
		if err != nil || json.Unmarshal(raw, &native) != nil {
			return def, streamexec.ErrSourceDenied
		}
		native.ID = strings.TrimPrefix(resource.ID, "modbus:")
		options := *def.Modbus
		options.Ranges = []ModbusRange{native}
		def.Modbus = &options
		if def.Validate() != nil {
			return def, streamexec.ErrSourceDenied
		}
		return def, nil
	case S7:
		if def.S7 == nil || !strings.HasPrefix(resource.ID, "s7:") {
			return def, streamexec.ErrSourceDenied
		}
		if len(def.S7.Points) > 0 {
			return def, nil
		}
		raw, err := json.Marshal(resource.Metadata)
		var native S7Point
		if err != nil || json.Unmarshal(raw, &native) != nil {
			return def, streamexec.ErrSourceDenied
		}
		native.ID = strings.TrimPrefix(resource.ID, "s7:")
		options := *def.S7
		options.Points = []S7Point{native}
		def.S7 = &options
		if def.Validate() != nil {
			return def, streamexec.ErrSourceDenied
		}
		return def, nil
	case KNXnet:
		if def.KNX == nil || !strings.HasPrefix(resource.ID, "knx:") {
			return def, streamexec.ErrSourceDenied
		}
		if len(def.KNX.Points) > 0 {
			return def, nil
		}
		raw, err := json.Marshal(resource.Metadata)
		var native KNXPoint
		if err != nil || json.Unmarshal(raw, &native) != nil {
			return def, streamexec.ErrSourceDenied
		}
		native.ID = strings.TrimPrefix(resource.ID, "knx:")
		options := *def.KNX
		options.Points = []KNXPoint{native}
		def.KNX = &options
		if def.Validate() != nil {
			return def, streamexec.ErrSourceDenied
		}
		return def, nil
	case BACnet:
		if def.BACnet == nil || !strings.HasPrefix(resource.ID, "bacnet:") {
			return def, streamexec.ErrSourceDenied
		}
		if len(def.BACnet.Points) > 0 {
			return def, nil
		}
		raw, err := json.Marshal(resource.Metadata)
		var native BACnetPoint
		if err != nil || json.Unmarshal(raw, &native) != nil {
			return def, streamexec.ErrSourceDenied
		}
		native.ID = strings.TrimPrefix(resource.ID, "bacnet:")
		options := *def.BACnet
		options.Points = []BACnetPoint{native}
		def.BACnet = &options
		if def.Validate() != nil {
			return def, streamexec.ErrSourceDenied
		}
		return def, nil
	default:
		return def, nil
	}
}

// These are native host capabilities, independent of a particular payload.
// Publication uses the same rules as the host, which still validates arguments.
func programV2NativeActions(def SourceDefinition, resource *NativeResource) []string {
	if resource == nil {
		return nil
	}
	hasModel := func(model AccessModel) bool {
		for _, supported := range resource.Models {
			if supported == model {
				return true
			}
		}
		return false
	}
	actions := []string{}
	if def.SourceType != "" && (def.Protocol == HTTP || def.Protocol == OAuth) {
		parts := strings.SplitN(resource.ID, ":", 4)
		if len(parts) < 3 || parts[0] != "vendor" || parts[1] != def.SourceType || resource.Metadata["sourceType"] != def.SourceType {
			return nil
		}
		op, ok := vendorOperation(def.SourceType, parts[2])
		if !ok {
			return nil
		}
		if op.ReadOnly && (hasModel(Publish) || hasModel(RequestReply)) {
			return []string{"source.read"}
		}
		if !op.ReadOnly && hasModel(Subscribe) {
			return []string{"source.invoke"}
		}
		return nil
	}
	if def.Protocol == Kafka && def.Kafka != nil && hasModel(Publish) {
		r, e := kafkaread.New(def.Endpoint, *def.Kafka)
		if e == nil {
			if _, ok := r.Find(resource.ID); ok {
				actions = append(actions, "source.read")
				if hasModel(Subscribe) {
					actions = append(actions, "source.publish")
				}
				return actions
			}
		}
		return nil
	}
	if def.usesIndustrialDriver() && hasModel(Publish) {
		src, err := def.industrialReader()
		if err == nil && src.HasResource(resource.ID) {
			actions = append(actions, "source.read")
			if src.CanWrite(resource.ID) && hasModel(Subscribe) {
				actions = append(actions, "source.write")
			}
			return actions
		}
		return nil
	}
	switch def.Protocol {
	case EdgeSQL:
		if strings.HasPrefix(resource.ID, "sql:") && sqlConfiguredResource(def, resource.ID) != nil {
			return []string{"source.read"}
		}
		if _, ok := def.odbcTarget(resource.ID); ok && hasModel(Subscribe) {
			return []string{"source.write"}
		}
		if def.SQL != nil && strings.HasPrefix(resource.ID, "sql-insert:") && hasModel(Subscribe) {
			if _, ok := def.SQL.InsertTargets[strings.TrimPrefix(resource.ID, "sql-insert:")]; ok {
				return []string{"source.write"}
			}
		}
	case MQTT:
		if def.MQTT == nil {
			return nil
		}
		if resource.ID == mqttPublishResource && dynamicMQTTSource(def) && hasModel(Subscribe) {
			return []string{"source.publish"}
		}
		if hasModel(Subscribe) && (def.MQTT.PayloadFormat != "sparkplug-b" || slices.Contains(def.MQTT.PublishTopics, strings.TrimPrefix(resource.ID, "mqtt:"))) && strings.HasPrefix(resource.ID, "mqtt:") && validMQTTTopic(strings.TrimPrefix(resource.ID, "mqtt:"), false) {
			actions = append(actions, "source.publish")
		}
		if hasModel(RequestReply) && resource.ID == "mqtt-request-reply" && def.MQTT.RequestTopic != "" && def.MQTT.ReplyTopic != "" && def.MQTT.CorrelationField != "" {
			actions = append(actions, "source.invoke")
		}
	case OPCDA:
		item, ok := strings.CutPrefix(resource.ID, "opcda:")
		if ok && def.OPCDA != nil && slices.Contains(def.OPCDA.ItemIDs, item) && hasModel(Publish) {
			actions = append(actions, "source.read")
			if hasModel(Subscribe) && slices.Contains(def.OPCDA.WritableItemIDs, item) {
				actions = append(actions, "source.write")
			}
			return actions
		}
	case OPCUA:
		class, _ := json.Marshal(resource.Metadata["nodeClass"])
		if string(class) == "2" {
			if hasModel(Publish) {
				actions = append(actions, "source.read")
			}
			if hasModel(Subscribe) {
				actions = append(actions, "source.write")
			}
		}
		if string(class) == "4" && hasModel(RequestReply) && def.ConnectionRole() == ClientRole {
			actions = append(actions, "source.invoke")
		}
	case ModbusTCP:
		if def.Modbus == nil {
			return nil
		}
		for _, selected := range def.Modbus.Ranges {
			if resource.ID != "modbus:"+selected.ID {
				continue
			}
			if hasModel(Publish) {
				actions = append(actions, "source.read")
			}
			if hasModel(Subscribe) && selected.CanWrite() {
				actions = append(actions, "source.write")
			}
		}
	case SNMP:
		if def.SNMP != nil && hasModel(Publish) {
			for _, point := range def.SNMP.Points {
				if resource.ID == "snmp:"+point.ID {
					if point.WriteType != "" && hasModel(Subscribe) {
						return []string{"source.read", "source.write"}
					}
					return []string{"source.read"}
				}
			}
		}
	case S7:
		if def.S7 == nil {
			return nil
		}
		for _, point := range def.S7.Points {
			if resource.ID != "s7:"+point.ID {
				continue
			}
			if hasModel(Publish) {
				actions = append(actions, "source.read")
			}
			if hasModel(Subscribe) && point.Writable {
				actions = append(actions, "source.write")
			}
		}
	case KNXnet:
		if def.KNX == nil {
			return nil
		}
		for _, point := range def.KNX.Points {
			if resource.ID != "knx:"+point.ID {
				continue
			}
			if hasModel(Publish) {
				actions = append(actions, "source.read")
			}
			if hasModel(Subscribe) && point.Writable {
				actions = append(actions, "source.write")
			}
		}
	case BACnet:
		if def.BACnet == nil {
			return nil
		}
		for _, point := range def.BACnet.Points {
			if resource.ID != "bacnet:"+point.ID {
				continue
			}
			if hasModel(Publish) {
				actions = append(actions, "source.read")
			}
			if hasModel(Subscribe) && point.Writable {
				actions = append(actions, "source.write")
			}
		}
	}
	return actions
}
