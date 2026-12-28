package sourcestream

import (
	"sort"
	"strings"
)

// CollectionDefinition is required and owned exclusively by Stream.
type CollectionDefinition struct {
	MQTT   *MQTTCollection   `json:"mqtt,omitempty"`
	OPCUA  *OPCUACollection  `json:"opcua,omitempty"`
	Modbus *ModbusCollection `json:"modbus,omitempty"`
	S7     *S7Collection     `json:"s7,omitempty"`
	KNX    *KNXCollection    `json:"knx,omitempty"`
	BACnet *BACnetCollection `json:"bacnet,omitempty"`
}
type MQTTCollection struct {
	QoS              int    `json:"qos"`
	RequestTopic     string `json:"requestTopic,omitempty"`
	ReplyTopic       string `json:"replyTopic,omitempty"`
	ReplyTopicField  string `json:"replyTopicField,omitempty"`
	CorrelationField string `json:"correlationField,omitempty"`
}
type OPCUACollection struct {
	SamplingIntervalMs int `json:"samplingIntervalMs"`
}
type ModbusCollection struct {
	PollIntervalMs int           `json:"pollIntervalMs"`
	Ranges         []ModbusRange `json:"ranges"`
}
type S7Collection struct {
	PollIntervalMs int       `json:"pollIntervalMs"`
	Points         []S7Point `json:"points"`
}
type KNXCollection struct {
	PollIntervalMs int        `json:"pollIntervalMs"`
	Points         []KNXPoint `json:"points"`
}
type BACnetCollection struct {
	PollIntervalMs int           `json:"pollIntervalMs"`
	Points         []BACnetPoint `json:"points"`
}

// 原生资源选择只有一份，MQTT topic/OPC UA node 来自 nativeResourceRefs。
func (d StreamDefinition) EffectiveSource(source SourceDefinition) (RuntimeSource, error) {
	if source.SNMP != nil || (source.Protocol == OPCDA && source.OPCDA != nil) {
		result := source.Connection()
		if d.Model != Publish || d.Collection != nil && *d.Collection != (CollectionDefinition{}) {
			return result, invalid("collection", "protocolConfigMismatch")
		}
		result, err := programAcquiredSource(result, d.ResourceRefs(), nil)
		if err != nil {
			return result, err
		}
		return result, result.validate(true)
	}
	if d.Collection == nil {
		// Legacy Source-backed documents carry acquisition options in Source.
		// Resolve once into runtime-only collection; new documents keep it in Stream.
		d.Collection = &CollectionDefinition{}
		switch source.Protocol {
		case USBHID, TCP, RTSP:
			// These inputs have no Stream-specific acquisition parameters.
		case MQTT:
			if source.MQTT == nil || source.MQTT.TopicFilters == nil {
				return RuntimeSource{}, invalid("collection", "required")
			}
			d.Collection.MQTT = &MQTTCollection{QoS: source.MQTT.QoS, RequestTopic: source.MQTT.RequestTopic, ReplyTopic: source.MQTT.ReplyTopic, ReplyTopicField: source.MQTT.ReplyTopicField, CorrelationField: source.MQTT.CorrelationField}
		case OPCUA:
			if source.OPCUA == nil || source.OPCUA.SamplingIntervalMs == 0 {
				return RuntimeSource{}, invalid("collection", "required")
			}
			d.Collection.OPCUA = &OPCUACollection{SamplingIntervalMs: source.OPCUA.SamplingIntervalMs}
		case ModbusTCP:
			if source.Modbus == nil {
				return RuntimeSource{}, invalid("collection", "required")
			}
			interval := source.Modbus.PollIntervalMs
			if interval == 0 {
				if len(source.Modbus.Ranges) == 0 {
					return RuntimeSource{}, invalid("collection", "required")
				}
				interval = 1000
			}
			d.Collection.Modbus = &ModbusCollection{PollIntervalMs: interval, Ranges: source.Modbus.Ranges}
		case S7:
			if source.S7 == nil || len(source.S7.Points) == 0 {
				return RuntimeSource{}, invalid("collection", "required")
			}
			interval := source.S7.PollIntervalMs
			if interval == 0 {
				interval = 1000
			}
			d.Collection.S7 = &S7Collection{PollIntervalMs: interval, Points: source.S7.Points}
		case KNXnet:
			if source.KNX == nil || len(source.KNX.Points) == 0 {
				return RuntimeSource{}, invalid("collection", "required")
			}
			interval := source.KNX.PollIntervalMs
			if interval == 0 {
				interval = 1000
			}
			d.Collection.KNX = &KNXCollection{PollIntervalMs: interval, Points: source.KNX.Points}
		case BACnet:
			if source.BACnet == nil || len(source.BACnet.Points) == 0 {
				return RuntimeSource{}, invalid("collection", "required")
			}
			interval := source.BACnet.PollIntervalMs
			if interval == 0 {
				interval = 1000
			}
			d.Collection.BACnet = &BACnetCollection{PollIntervalMs: interval, Points: source.BACnet.Points}
		default:
			return RuntimeSource{}, invalid("collection", "required")
		}
	}
	result := source.Connection()
	c := d.Collection
	switch source.Protocol {
	case RTSP:
		refs := d.ResourceRefs()
		if d.Model != Publish || len(refs) != 1 || refs[0] != CameraEventsResource || *c != (CollectionDefinition{}) {
			return result, invalid("nativeResourceRef", "missingOrUnsupported")
		}
	case USBHID:
		refs := d.ResourceRefs()
		if d.Model != Publish || len(refs) != 1 || refs[0] != HIDTextResource || *c != (CollectionDefinition{}) {
			return result, invalid("nativeResourceRef", "missingOrUnsupported")
		}
	case TCP:
		refs := d.ResourceRefs()
		if d.Model != Publish || len(refs) != 1 || refs[0] != TCPFramesResource || *c != (CollectionDefinition{}) {
			return result, invalid("nativeResourceRef", "missingOrUnsupported")
		}
	case MQTT:
		if c.MQTT == nil || c.OPCUA != nil || c.Modbus != nil || result.MQTT == nil {
			return result, invalid("collection", "protocolConfigMismatch")
		}
		result.MQTT.QoS = c.MQTT.QoS
		result.MQTT.Subscriptions = make(map[string]byte)
		result.MQTT.RequestTopic, result.MQTT.ReplyTopic, result.MQTT.ReplyTopicField, result.MQTT.CorrelationField = c.MQTT.RequestTopic, c.MQTT.ReplyTopic, c.MQTT.ReplyTopicField, c.MQTT.CorrelationField
		for _, ref := range d.ResourceRefs() {
			if d.Model == RequestReply {
				if ref != "mqtt-request-reply" {
					return result, invalid("nativeResourceRef", "missingOrUnsupported")
				}
				continue
			}
			if !strings.HasPrefix(ref, "mqtt:") || !validMQTTTopic(strings.TrimPrefix(ref, "mqtt:"), d.Model == Publish) {
				return result, invalid("nativeResourceRef", "missingOrUnsupported")
			}
			topic := strings.TrimPrefix(ref, "mqtt:")
			result.MQTT.Subscriptions[topic] = byte(c.MQTT.QoS)
		}
		result.MQTT.TopicFilters = nil
		for filter := range result.MQTT.Subscriptions {
			result.MQTT.TopicFilters = append(result.MQTT.TopicFilters, filter)
		}
		sort.Strings(result.MQTT.TopicFilters)
	case OPCUA:
		if c.OPCUA == nil || c.MQTT != nil || c.Modbus != nil || result.OPCUA == nil {
			return result, invalid("collection", "protocolConfigMismatch")
		}
		result.OPCUA.SamplingIntervalMs = c.OPCUA.SamplingIntervalMs
		result.OPCUA.NodeIDs = nil
		for _, ref := range d.ResourceRefs() {
			if !strings.HasPrefix(ref, "opcua:") || strings.TrimPrefix(ref, "opcua:") == "" {
				return result, invalid("nativeResourceRef", "missingOrUnsupported")
			}
			result.OPCUA.NodeIDs = append(result.OPCUA.NodeIDs, strings.TrimPrefix(ref, "opcua:"))
		}
	case ModbusTCP:
		if c.Modbus == nil || c.MQTT != nil || c.OPCUA != nil || result.Modbus == nil {
			return result, invalid("collection", "protocolConfigMismatch")
		}
		result.Modbus.PollIntervalMs, result.Modbus.Ranges = c.Modbus.PollIntervalMs, c.Modbus.Ranges
		// Validate the entire definition before limiting execution to selected inputs.
		if err := result.validate(true); err != nil {
			return result, err
		}
		result.Modbus.Ranges = nil
		for _, ref := range d.ResourceRefs() {
			found := false
			for _, r := range c.Modbus.Ranges {
				if ref == "modbus:"+r.ID {
					found = true
					result.Modbus.Ranges = append(result.Modbus.Ranges, r)
					if d.Model == Subscribe && ((r.Writable != nil && !*r.Writable) || !((r.Table == "holding-register" && r.Quantity <= 123) || (r.Table == "coil" && r.Quantity <= 1968))) {
						return result, invalid("nativeResourceRef", "missingOrUnsupported")
					}
				}
			}
			if !found {
				return result, invalid("nativeResourceRef", "missingOrUnsupported")
			}
		}
	case S7:
		if c.S7 == nil || c.MQTT != nil || c.OPCUA != nil || c.Modbus != nil || c.KNX != nil || c.BACnet != nil || result.S7 == nil {
			return result, invalid("collection", "protocolConfigMismatch")
		}
		result.S7.PollIntervalMs, result.S7.Points = c.S7.PollIntervalMs, c.S7.Points
		if err := result.validate(true); err != nil {
			return result, err
		}
		result.S7.Points = nil
		for _, ref := range d.ResourceRefs() {
			found := false
			for _, p := range c.S7.Points {
				if ref == "s7:"+p.ID {
					found = true
					result.S7.Points = append(result.S7.Points, p)
					if d.Model == Subscribe && !p.Writable {
						return result, invalid("nativeResourceRef", "missingOrUnsupported")
					}
				}
			}
			if !found {
				return result, invalid("nativeResourceRef", "missingOrUnsupported")
			}
		}
	case KNXnet:
		if c.KNX == nil || c.MQTT != nil || c.OPCUA != nil || c.Modbus != nil || c.S7 != nil || c.BACnet != nil || result.KNX == nil {
			return result, invalid("collection", "protocolConfigMismatch")
		}
		result.KNX.PollIntervalMs, result.KNX.Points = c.KNX.PollIntervalMs, c.KNX.Points
		if err := result.validate(true); err != nil {
			return result, err
		}
		result.KNX.Points = nil
		for _, ref := range d.ResourceRefs() {
			found := false
			for _, p := range c.KNX.Points {
				if ref == "knx:"+p.ID {
					found = true
					result.KNX.Points = append(result.KNX.Points, p)
					if d.Model == Subscribe && !p.Writable {
						return result, invalid("nativeResourceRef", "missingOrUnsupported")
					}
				}
			}
			if !found {
				return result, invalid("nativeResourceRef", "missingOrUnsupported")
			}
		}
	case BACnet:
		if c.BACnet == nil || c.MQTT != nil || c.OPCUA != nil || c.Modbus != nil || c.S7 != nil || c.KNX != nil || result.BACnet == nil {
			return result, invalid("collection", "protocolConfigMismatch")
		}
		result.BACnet.PollIntervalMs, result.BACnet.Points = c.BACnet.PollIntervalMs, c.BACnet.Points
		if err := result.validate(true); err != nil {
			return result, err
		}
		result.BACnet.Points = nil
		for _, ref := range d.ResourceRefs() {
			found := false
			for _, p := range c.BACnet.Points {
				if ref == "bacnet:"+p.ID {
					found = true
					result.BACnet.Points = append(result.BACnet.Points, p)
					if d.Model == Subscribe && !p.Writable {
						return result, invalid("nativeResourceRef", "missingOrUnsupported")
					}
				}
			}
			if !found {
				return result, invalid("nativeResourceRef", "missingOrUnsupported")
			}
		}
	default:
		return result, invalid("collection", "protocolConfigMismatch")
	}
	return result, result.validate(true)
}
