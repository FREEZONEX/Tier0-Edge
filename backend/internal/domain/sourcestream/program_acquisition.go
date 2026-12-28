package sourcestream

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	domainmqtt "backend/internal/domain/mqtt"
	"backend/internal/industrialread"
	"backend/internal/industrialread/wire"
	"backend/internal/kafkaread"
	"backend/internal/repo"
	"backend/internal/streamexec"
)

const (
	minOPCUASamplingIntervalMS = 100
	maxOPCUASamplingIntervalMS = 60000
)

// 仅为当前 Stream 构造采集配置，原 Source 的连接、凭据和写权限保持不变。
func programAcquiredSource(source SourceDefinition, resources []string, acquisition map[string]json.RawMessage) (SourceDefinition, error) {
	result := source.Connection()
	if source.Protocol == CenterEdgeSource {
		return result, repo.ErrInvalidArgument
	}
	// 回写目标由连接固定，不能复用采集点表中的同名 ID。
	if source.Protocol == ADS && len(acquisition) == 0 && len(resources) > 0 {
		reader, err := source.industrialReader()
		if err != nil {
			return result, err
		}
		for _, ref := range resources {
			if !reader.CanWrite(ref) {
				return result, invalid("resources", "resourceMismatch")
			}
		}
		return result, nil
	}
	allowed := map[string]bool{"resourceRefs": true}
	switch source.Protocol {
	case ADS, EtherCAT, IOLink, KeyenceIV2, PROFINET, PROFIBUS:
		allowed["points"], allowed["pollIntervalMs"] = true, true
		allowed["method"] = source.Protocol == ADS
		result.WatchIndustrial = &industrialread.Acquisition{PollIntervalMs: 1000}
	case RTSP:
		if len(resources) != 1 || resources[0] != CameraEventsResource {
			return result, invalid("resources", "resourceMismatch")
		}
	case EdgeSQL:
		allowed["queries"] = source.connectionOnlySQL()
	case OPCDA:
		allowed["pollIntervalMs"] = true
	case ModbusTCP:
		allowed["ranges"], allowed["pollIntervalMs"] = true, true
	case S7, KNXnet, BACnet:
		allowed["points"], allowed["pollIntervalMs"] = true, true
	case SNMP:
		allowed["pollIntervalMs"] = true
	case MQTT:
		allowed["topicFilters"], allowed["qos"] = true, true
	case OPCUA:
		allowed["namespaceUris"], allowed["method"] = true, true
		allowed["nodeIds"], allowed["samplingIntervalMs"], allowed["discovery"], allowed["pointIdentity"], allowed["pointSchema"] = true, true, true, true, true
	}
	for field, raw := range acquisition {
		path := "acquisition." + field
		if !allowed[field] || string(raw) == "null" {
			return result, invalid(path, "unsupportedField")
		}
		switch field {
		case "pollIntervalMs", "samplingIntervalMs", "qos":
			var value int
			if json.Unmarshal(raw, &value) != nil {
				return result, invalid(path, "invalidInteger")
			}
			switch field {
			case "pollIntervalMs":
				if value < 100 || value > 3600000 {
					return result, invalid(path, "outOfRange")
				}
				switch {
				case result.OPCDA != nil:
					if value < 1000 {
						return result, invalid(path, "outOfRange")
					}
					result.OPCDA.PollIntervalMs = value
				case result.WatchIndustrial != nil:
					result.WatchIndustrial.PollIntervalMs = value
				case result.Modbus != nil:
					result.Modbus.PollIntervalMs = value
				case result.S7 != nil:
					result.S7.PollIntervalMs = value
				case result.KNX != nil:
					result.KNX.PollIntervalMs = value
				case result.BACnet != nil:
					result.BACnet.PollIntervalMs = value
				case result.SNMP != nil:
					result.SNMP.PollIntervalMs = value
				default:
					return result, invalid(path, "outOfRange")
				}
			case "samplingIntervalMs":
				if result.OPCUA == nil || value < minOPCUASamplingIntervalMS || value > maxOPCUASamplingIntervalMS {
					return result, invalid(path, "outOfRange")
				}
				result.OPCUA.SamplingIntervalMs = value
			case "qos":
				if result.MQTT == nil || value < 0 || value > 2 {
					return result, invalid(path, "outOfRange")
				}
				result.MQTT.QoS = value
			}
		case "pointIdentity", "pointSchema":
			target := &result.WatchPointIdentity
			if field == "pointSchema" {
				target = &result.WatchPointSchema
			}
			if result.OPCUA == nil || source.ConnectionRole() != ClientRole || json.Unmarshal(raw, target) != nil || !*target {
				return result, invalid(path, "unsupportedField")
			}
			scope := opcuaNodeScope(source.OPCUA)
			for _, ref := range resources {
				if !scopeAllowsOPCUARef(scope, ref) {
					return result, invalid(path, "resourceMismatch")
				}
			}
		case "method":
			if source.Protocol == ADS {
				if json.Unmarshal(raw, &result.WatchIndustrial.Method) != nil || result.WatchIndustrial.Method == "" {
					return result, invalid(path, "unsupportedField")
				}
				break
			}
			if source.ConnectionRole() != ClientRole || json.Unmarshal(raw, &result.WatchMethod) != nil || (result.WatchMethod != "poll" && result.WatchMethod != "subscribe") {
				return result, invalid(path, "unsupportedField")
			}
		case "namespaceUris":
			if json.Unmarshal(raw, &result.WatchNamespaceURIs) != nil || !validWatchNamespaces(result.WatchNamespaceURIs, resources) {
				return result, invalid(path, "resourceMismatch")
			}
			// Only connection-only Sources can relocate a node outside its original numeric namespace.
			result.WatchNamespacePinned = source.OPCUA != nil && len(source.OPCUA.NodeIDs) > 0
		case "discovery":
			var rule OPCUADiscoveryRule
			decoder := json.NewDecoder(strings.NewReader(string(raw)))
			decoder.DisallowUnknownFields()
			if decoder.Decode(&rule) != nil || !rule.valid(source, resources) {
				return result, invalid(path, "invalidDiscoveryRule")
			}
			result.WatchDiscovery = &rule
		case "resourceRefs", "topicFilters", "nodeIds":
			var selected []string
			if json.Unmarshal(raw, &selected) != nil || len(selected) == 0 || !distinctResourceRefs(selected) {
				return result, invalid(path, "invalidOrDuplicate")
			}
			prefix := ""
			if field == "topicFilters" {
				prefix = "mqtt:"
			}
			if field == "nodeIds" {
				prefix = "opcua:"
			}
			for i := range selected {
				selected[i] = prefix + selected[i]
			}
			if len(selected) != len(resources) {
				return result, invalid(path, "resourceMismatch")
			}
			if !streamexec.ValidResourceCount(selected) {
				return result, invalid(path, "invalidOrDuplicate")
			}
			selectedSet := make(map[string]bool, len(selected))
			for _, ref := range selected {
				selectedSet[ref] = true
			}
			for _, ref := range resources {
				if !selectedSet[ref] {
					return result, invalid(path, "resourceMismatch")
				}
			}
		case "queries":
			if json.Unmarshal(raw, &result.streamQueries) != nil || len(result.streamQueries) == 0 || len(result.streamQueries) != len(resources) {
				return result, invalid(path, "resourceMismatch")
			}
			if !validSQLQueries(result.streamQueries) || (source.IsODBC() && !validODBCQueries(result.streamQueries)) {
				return result, invalid(path, "invalid")
			}
			for _, ref := range resources {
				name, ok := strings.CutPrefix(ref, "sql:")
				if !ok || result.streamQueries[name] == "" {
					return result, invalid(path, "resourceMismatch")
				}
			}
		case "ranges":
			if result.Modbus == nil {
				return result, invalid(path, "invalidRanges")
			}
			if len(source.Modbus.Ranges) == 0 {
				var selected []ModbusRange
				decoder := json.NewDecoder(strings.NewReader(string(raw)))
				decoder.DisallowUnknownFields()
				if decoder.Decode(&selected) != nil || len(selected) == 0 || len(selected) > 1000 {
					return result, invalid(path, "invalidRanges")
				}
				seen := map[string]bool{}
				for _, item := range selected {
					if item.ID == "" || seen[item.ID] {
						return result, invalid(path, "invalidRanges")
					}
					seen[item.ID] = true
				}
				result.Modbus.Ranges = selected
				if result.validate(false) != nil {
					return result, invalid(path, "invalidRanges")
				}
				for _, ref := range resources {
					if !strings.HasPrefix(ref, "modbus:") || !seen[strings.TrimPrefix(ref, "modbus:")] {
						return result, invalid(path, "resourceMismatch")
					}
				}
				break
			}
			var selected []struct {
				ID       string `json:"id"`
				Table    string `json:"table"`
				Address  *int   `json:"address"`
				Quantity int    `json:"quantity"`
			}
			decoder := json.NewDecoder(strings.NewReader(string(raw)))
			decoder.DisallowUnknownFields()
			if decoder.Decode(&selected) != nil || len(selected) == 0 || len(selected) > 1000 {
				return result, invalid(path, "invalidRanges")
			}
			seen := map[string]bool{}
			for _, item := range selected {
				if seen[item.ID] || item.Address == nil {
					return result, invalid(path, "invalidRanges")
				}
				seen[item.ID] = true
				found := false
				for _, native := range result.Modbus.Ranges {
					if native.ID == item.ID && native.Table == item.Table && native.Address == *item.Address && native.Quantity == item.Quantity {
						found = true
						break
					}
				}
				if !found {
					return result, invalid(path, "undeclaredRange")
				}
			}
			for _, ref := range resources {
				if !strings.HasPrefix(ref, "modbus:") || !seen[strings.TrimPrefix(ref, "modbus:")] {
					return result, invalid(path, "resourceMismatch")
				}
			}
		case "points":
			switch source.Protocol {
			case ADS, EtherCAT, IOLink, KeyenceIV2, PROFINET, PROFIBUS:
				if wire.Decode(raw, &result.WatchIndustrial.Points) != nil {
					return result, invalid(path, "invalidPoints")
				}
			case S7:
				if result.S7 == nil {
					return result, invalid(path, "invalidPoints")
				}
				var selected []S7Point
				decoder := json.NewDecoder(strings.NewReader(string(raw)))
				decoder.DisallowUnknownFields()
				if decoder.Decode(&selected) != nil || len(selected) == 0 || len(selected) > 1000 {
					return result, invalid(path, "invalidPoints")
				}
				seen := map[string]bool{}
				for _, item := range selected {
					if item.ID == "" || seen[item.ID] {
						return result, invalid(path, "invalidPoints")
					}
					seen[item.ID] = true
					if len(source.S7.Points) > 0 {
						matched := false
						for _, native := range source.S7.Points {
							if native == item {
								matched = true
								break
							}
						}
						if !matched {
							return result, invalid(path, "undeclaredPoint")
						}
					}
				}
				if len(source.S7.Points) == 0 {
					result.S7.Points = selected
					if result.validate(false) != nil {
						return result, invalid(path, "invalidPoints")
					}
				}
				for _, ref := range resources {
					if !strings.HasPrefix(ref, "s7:") || !seen[strings.TrimPrefix(ref, "s7:")] {
						return result, invalid(path, "resourceMismatch")
					}
				}
			case KNXnet:
				if result.KNX == nil {
					return result, invalid(path, "invalidPoints")
				}
				var selected []KNXPoint
				decoder := json.NewDecoder(strings.NewReader(string(raw)))
				decoder.DisallowUnknownFields()
				if decoder.Decode(&selected) != nil || len(selected) == 0 || len(selected) > 1000 {
					return result, invalid(path, "invalidPoints")
				}
				seen := map[string]bool{}
				for _, item := range selected {
					if item.ID == "" || seen[item.ID] {
						return result, invalid(path, "invalidPoints")
					}
					seen[item.ID] = true
					if len(source.KNX.Points) > 0 {
						matched := false
						for _, native := range source.KNX.Points {
							if native == item {
								matched = true
								break
							}
						}
						if !matched {
							return result, invalid(path, "undeclaredPoint")
						}
					}
				}
				if len(source.KNX.Points) == 0 {
					result.KNX.Points = selected
					if result.validate(false) != nil {
						return result, invalid(path, "invalidPoints")
					}
				}
				for _, ref := range resources {
					if !strings.HasPrefix(ref, "knx:") || !seen[strings.TrimPrefix(ref, "knx:")] {
						return result, invalid(path, "resourceMismatch")
					}
				}
			case BACnet:
				if result.BACnet == nil {
					return result, invalid(path, "invalidPoints")
				}
				var selected []BACnetPoint
				decoder := json.NewDecoder(strings.NewReader(string(raw)))
				decoder.DisallowUnknownFields()
				if decoder.Decode(&selected) != nil || len(selected) == 0 || len(selected) > 1000 {
					return result, invalid(path, "invalidPoints")
				}
				seen := map[string]bool{}
				for _, item := range selected {
					if item.ID == "" || seen[item.ID] {
						return result, invalid(path, "invalidPoints")
					}
					seen[item.ID] = true
					if len(source.BACnet.Points) > 0 {
						matched := false
						for _, native := range source.BACnet.Points {
							if native == item {
								matched = true
								break
							}
						}
						if !matched {
							return result, invalid(path, "undeclaredPoint")
						}
					}
				}
				if len(source.BACnet.Points) == 0 {
					result.BACnet.Points = selected
					if result.validate(false) != nil {
						return result, invalid(path, "invalidPoints")
					}
				}
				for _, ref := range resources {
					if !strings.HasPrefix(ref, "bacnet:") || !seen[strings.TrimPrefix(ref, "bacnet:")] {
						return result, invalid(path, "resourceMismatch")
					}
				}
			default:
				return result, invalid(path, "unsupportedField")
			}
		}
	}
	if result.OPCDA != nil && len(resources) > 0 {
		allowedItems := make(map[string]bool, len(result.OPCDA.ItemIDs))
		for _, item := range result.OPCDA.ItemIDs {
			allowedItems[item] = true
		}
		allowedWritable := make(map[string]bool, len(result.OPCDA.WritableItemIDs))
		for _, item := range result.OPCDA.WritableItemIDs {
			allowedWritable[item] = true
		}
		result.OPCDA.ItemIDs = make([]string, 0, len(resources))
		result.OPCDA.WritableItemIDs = nil
		seen := make(map[string]bool, len(resources))
		for _, ref := range resources {
			item, ok := strings.CutPrefix(ref, "opcda:")
			if !ok || !allowedItems[item] || seen[item] {
				return result, invalid("resources", "resourceMismatch")
			}
			seen[item] = true
			result.OPCDA.ItemIDs = append(result.OPCDA.ItemIDs, item)
			if allowedWritable[item] {
				result.OPCDA.WritableItemIDs = append(result.OPCDA.WritableItemIDs, item)
			}
		}
	}
	if a := result.WatchIndustrial; a != nil {
		if a.Validate(string(source.Protocol)) != nil || len(resources) != len(a.Points) {
			return result, invalid("acquisition.points", "invalidPoints")
		}
		if source.Protocol.PassiveMonitor() {
			src, err := source.industrialReader()
			if err != nil || src.ValidateMonitorLayout(*a) != nil {
				return result, invalid("acquisition.points", "invalidPoints")
			}
		}
		refs := make(map[string]bool, len(resources))
		for _, ref := range resources {
			refs[ref] = true
		}
		for _, p := range a.Points {
			if !refs[string(source.Protocol)+":"+p.ID] {
				return result, invalid("acquisition.points", "resourceMismatch")
			}
		}
	}
	if result.SNMP != nil && len(resources) > 0 {
		points := make(map[string]SNMPPoint, len(result.SNMP.Points))
		for _, point := range result.SNMP.Points {
			points["snmp:"+point.ID] = point
		}
		result.SNMP.Points = make([]SNMPPoint, 0, len(resources))
		for _, ref := range resources {
			point, ok := points[ref]
			if !ok {
				return result, invalid("resources", "resourceMismatch")
			}
			result.SNMP.Points = append(result.SNMP.Points, point)
		}
	}
	if result.BACnet != nil && len(result.BACnet.Points) == 0 {
		for _, ref := range resources {
			point, ok := portableBACnetPoint(ref)
			if !ok {
				return result, invalid("resources", "resourceMismatch")
			}
			result.BACnet.Points = append(result.BACnet.Points, point)
		}
	}
	if result.WatchMethod != "" && result.WatchDiscovery == nil && (!result.WatchPointIdentity || result.WatchNamespaceURIs == nil) {
		return result, invalid("acquisition.method", "resourceMismatch")
	}
	if result.WatchNamespaceURIs != nil && (!result.WatchPointIdentity || result.WatchDiscovery != nil) {
		return result, invalid("acquisition.namespaceUris", "unsupportedField")
	}
	if result.WatchDiscovery != nil && result.WatchDiscovery.ValueType == "declared" && !result.WatchPointSchema {
		return result, invalid("acquisition.pointSchema", "required")
	}
	return result, nil
}

// A Cloud BACnet resource names an object; the shared read is Present_Value.
// The resulting point is read-only and belongs to this Stream's frozen scope.
func portableBACnetPoint(ref string) (BACnetPoint, bool) {
	id, ok := strings.CutPrefix(ref, "bacnet:")
	object, instance, found := strings.Cut(id, ":")
	objectType, objectErr := strconv.ParseUint(object, 10, 10)
	number, instanceErr := strconv.ParseUint(instance, 10, 22)
	if !ok || !found || objectErr != nil || instanceErr != nil || number > 4194302 ||
		strconv.FormatUint(objectType, 10) != object || strconv.FormatUint(number, 10) != instance {
		return BACnetPoint{}, false
	}
	switch objectType {
	case 0, 1, 2, 3, 4, 5, 13, 14, 19:
		return BACnetPoint{ID: id, ObjectType: uint16(objectType), Instance: uint32(number), Property: 85}, true
	default:
		return BACnetPoint{}, false
	}
}

// Resolve receives from the configured Source and the Stream's acquisition
// selection, using the same declarations as the Cloud-facing resource catalog.
func (s *Service) configuredProgramWatch(ctx context.Context, row repo.Source, def SourceDefinition, ref string, opcuaScope map[string]bool) (bool, error) {
	if def.Protocol == TCP {
		return ref == TCPFramesResource, nil
	}
	if def.ConnectionRole() != ClientRole {
		return false, nil
	}
	switch def.Protocol {
	case Kafka:
		if def.Kafka == nil || def.Kafka.Group == "" {
			return false, nil
		}
		reader, err := kafkaread.New(def.Endpoint, *def.Kafka)
		if err != nil {
			return false, err
		}
		_, ok := reader.Find(ref)
		return ok, nil
	case RTSP:
		return ref == CameraEventsResource, nil
	case USBHID:
		return ref == HIDTextResource, nil
	case OPCUA:
		return def.OPCUA != nil && scopeAllowsOPCUARef(opcuaScope, ref), nil
	case OPCDA:
		item, ok := strings.CutPrefix(ref, "opcda:")
		return ok && def.OPCDA != nil && slices.Contains(def.OPCDA.ItemIDs, item), nil
	case MQTT:
		topic, mqttRef := strings.CutPrefix(ref, "mqtt:")
		if row.Builtin == repo.LocalBrokerSource {
			return mqttRef && validMQTTTopic(topic, true) && domainmqtt.LocalBrokerTopic(topic), nil
		}
		resources := declaredDeviceResources(def, row.ConfigRevision)
		for _, resource := range resources {
			if resource.ResourceRef == ref || mqttRef && mqttFilterMatches(strings.TrimPrefix(resource.ResourceRef, "mqtt:"), topic) {
				return true, nil
			}
		}
		if len(resources) > 0 {
			return false, nil
		}
		if !mqttRef || !validMQTTTopic(topic, false) {
			return false, nil
		}
		if def.CredentialRef != "" || len(def.Extensions["tls"]) > 0 {
			_, credential, _, err := s.connection(ctx, row.ID, nil)
			// As in the Cloud subscription path, custom MQTT identities need
			// a topic declaration on the Source itself.
			return err == nil && credential.Kind != "custom", err
		}
		return true, nil
	}
	return false, nil
}

func allowsOPCUAPoint(def SourceDefinition, ref string) bool {
	node, ok := OPCUANodeIDFromRef(ref)
	return ok && def.OPCUA != nil && def.OPCUA.allowsNode(node)
}

// configuredProgramDirectResource allows direct read/write/publish calls on
// connection-only Sources whose targets are selected by the Stream rather than
// pre-pinned on the Source itself (browseable OPC UA client with empty nodeIds,
// or connection-only MQTT client without topic restrictions).
func (s *Service) configuredProgramDirectResource(ctx context.Context, row repo.Source, def SourceDefinition, ref string) (bool, error) {
	if ref == mqttPublishResource {
		return s.allowsDynamicMQTTPublish(ctx, row, def, "")
	}
	if row.Builtin == repo.LocalBrokerSource {
		topic, ok := strings.CutPrefix(ref, "mqtt:")
		return def.Protocol == MQTT && def.ConnectionRole() == ClientRole && ok && domainmqtt.LocalBrokerPublishTopic(topic), nil
	}
	if def.ConnectionRole() != ClientRole {
		return false, nil
	}
	switch def.Protocol {
	case OPCUA:
		if def.OPCUA == nil || len(def.OPCUA.NodeIDs) > 0 {
			return false, nil
		}
		return allowsOPCUAPoint(def, ref), nil
	case MQTT:
		topic, mqttRef := strings.CutPrefix(ref, "mqtt:")
		if !mqttRef || !validMQTTTopic(topic, false) {
			return false, nil
		}
		return s.mqttConnectionOnlyDirect(ctx, row, def)
	}
	return false, nil
}

func (s *Service) mqttConnectionOnlyDirect(ctx context.Context, row repo.Source, def SourceDefinition) (bool, error) {
	if len(declaredDeviceResources(def, row.ConfigRevision)) > 0 {
		return false, nil
	}
	if def.CredentialRef != "" || len(def.Extensions["tls"]) > 0 {
		_, credential, _, err := s.connection(ctx, row.ID, nil)
		return err == nil && credential.Kind != "custom", err
	}
	return true, nil
}

func synthesizedDirectResource(def SourceDefinition, ref string) *NativeResource {
	switch def.Protocol {
	case EdgeSQL:
		return sqlConfiguredResource(def, ref)
	case OPCUA:
		if def.ConnectionRole() == ClientRole && def.OPCUA != nil && len(def.OPCUA.NodeIDs) == 0 && allowsOPCUAPoint(def, ref) {
			return &NativeResource{
				ID:       ref,
				Name:     strings.TrimPrefix(ref, "opcua:"),
				Models:   []AccessModel{Publish, Subscribe},
				Metadata: map[string]any{"nodeClass": 2},
			}
		}
	case MQTT:
		if ref == mqttPublishResource && dynamicMQTTSource(def) {
			return &NativeResource{ID: ref, Name: ref, Models: []AccessModel{Subscribe}}
		}
		if topic, ok := strings.CutPrefix(ref, "mqtt:"); ok && def.ConnectionRole() == ClientRole && def.MQTT != nil && validMQTTTopic(topic, false) {
			return &NativeResource{
				ID:     ref,
				Name:   topic,
				Models: []AccessModel{Subscribe},
			}
		}
	}
	return nil
}

func (d StreamDefinition) programSourceBinding(id, alias string) ProgramSourceBinding {
	var match ProgramSourceBinding
	for _, binding := range d.programBindings() {
		if binding.SourceID != id || alias != "" && binding.Alias != alias {
			continue
		}
		if match.SourceID != "" {
			return ProgramSourceBinding{}
		}
		binding.SourceID = id
		match = binding
	}
	return match
}

func (p ExecutionPlan) programSourceBinding() ProgramSourceBinding {
	if p.Entry == nil {
		return ProgramSourceBinding{}
	}
	return p.Definition.programSourceBinding(p.Entry.SourceID, p.Entry.SourceAlias)
}

// PublishedOPCUAPollIntervalMS reads an explicit cadence from the deployed
// Stream document. A change subscription's sampling setting is not a cadence
// for emitted Sample values.
func PublishedOPCUAPollIntervalMS(document string, entry streamexec.ProgramEntry) int64 {
	if entry.Kind != "source-event" || entry.SourceID == "" || len(entry.ResourceRefs) == 0 ||
		slices.ContainsFunc(entry.ResourceRefs, func(ref string) bool { return ref == "opcua:" || !strings.HasPrefix(ref, "opcua:") }) {
		return 0
	}
	var definition StreamDefinition
	if decodeStoredProgram([]byte(document), &definition) != nil {
		return 0
	}
	binding := definition.programSourceBinding(entry.SourceID, entry.SourceAlias)
	if binding.Target != nil {
		return 0
	}
	var method string
	var interval int64
	if json.Unmarshal(binding.Acquisition["method"], &method) != nil || method != "poll" ||
		json.Unmarshal(binding.Acquisition["samplingIntervalMs"], &interval) != nil ||
		interval < minOPCUASamplingIntervalMS || interval > maxOPCUASamplingIntervalMS {
		return 0
	}
	return interval
}

// programAcquiredNativeResources converts Stream-owned point tables (when the
// Source itself is connection-only) into NativeResources for compilation,
// policy generation, and host dispatch.
func programAcquiredNativeResources(source, effective SourceDefinition) []NativeResource {
	switch source.Protocol {
	case ADS, EtherCAT, IOLink, KeyenceIV2, PROFINET, PROFIBUS:
		if effective.WatchIndustrial == nil {
			return nil
		}
		items := make([]NativeResource, 0, len(effective.WatchIndustrial.Points))
		for _, p := range effective.WatchIndustrial.Points {
			items = append(items, NativeResource{ID: string(source.Protocol) + ":" + p.ID, Name: p.ID, Models: []AccessModel{Publish}})
		}
		return items
	case EdgeSQL:
		items := make([]NativeResource, 0, len(effective.streamQueries))
		for name := range effective.streamQueries {
			items = append(items, NativeResource{ID: "sql:" + name, Name: name, Models: []AccessModel{Subscribe}})
		}
		return items
	case ModbusTCP:
		if source.Modbus != nil && len(source.Modbus.Ranges) == 0 && effective.Modbus != nil {
			items := make([]NativeResource, 0, len(effective.Modbus.Ranges))
			for _, r := range effective.Modbus.Ranges {
				items = append(items, r.NativeResource(effective.Modbus.UnitID))
			}
			return items
		}
	case S7:
		if source.S7 != nil && len(source.S7.Points) == 0 && effective.S7 != nil {
			items := make([]NativeResource, 0, len(effective.S7.Points))
			for _, p := range effective.S7.Points {
				items = append(items, p.NativeResource())
			}
			return items
		}
	case KNXnet:
		if source.KNX != nil && len(source.KNX.Points) == 0 && effective.KNX != nil {
			items := make([]NativeResource, 0, len(effective.KNX.Points))
			for _, p := range effective.KNX.Points {
				items = append(items, p.NativeResource())
			}
			return items
		}
	case BACnet:
		if source.BACnet != nil && len(source.BACnet.Points) == 0 && effective.BACnet != nil {
			items := make([]NativeResource, 0, len(effective.BACnet.Points))
			for _, p := range effective.BACnet.Points {
				items = append(items, p.NativeResource())
			}
			return items
		}
	}
	return nil
}

// 就绪和订阅复用均包含采集参数，防止另一条 Stream 的周期或点表被当成当前配置。
func (p ExecutionPlan) SourceAcquisitionKey() string {
	if p.Entry == nil || p.Entry.Kind != "source-event" {
		return ""
	}
	binding := p.programSourceBinding()
	parameters := map[string]json.RawMessage{}
	if binding.Target != nil {
		parameters["edgeTarget"], _ = json.Marshal(binding.Target)
	}
	for _, field := range []string{"qos", "pollIntervalMs", "samplingIntervalMs", "discovery", "pointIdentity", "pointSchema", "namespaceUris", "method", "ranges", "points"} {
		if value, ok := binding.Acquisition[field]; ok {
			parameters[field] = value
		}
	}
	if len(parameters) == 0 {
		return ""
	}
	raw, _ := json.Marshal(parameters)
	return string(raw)
}

func (p ExecutionPlan) ProgramWatchQuery() WatchQuery {
	refs, qos, _ := p.SourceEventScope()
	binding := p.programSourceBinding()
	if raw := binding.Acquisition["qos"]; len(raw) > 0 {
		_ = json.Unmarshal(raw, &qos)
	}
	return WatchQuery{SourceID: p.SourceID, ConfigRevision: p.SourceRevision, ResourceRefs: refs, QoS: qos, AcquisitionKey: p.SourceAcquisitionKey()}
}

func (p ExecutionPlan) programWatchSource(source SourceDefinition) (RuntimeSource, error) {
	binding := p.programSourceBinding()
	resources := binding.Resources
	if resources == nil && p.Manifest != nil && p.Entry != nil {
		for _, dependency := range p.Manifest.Sources {
			if dependency.Key() == p.Entry.SourceKey() {
				resources = dependency.Resources
			}
		}
	}
	effective, err := programAcquiredSource(source, resources, binding.Acquisition)
	if err != nil {
		return effective, err
	}
	query := p.ProgramWatchQuery()
	if source.Protocol == RTSP && query.QoS != 0 {
		return effective, invalid("qos", "unsupported")
	}
	if effective.WatchIndustrial != nil {
		if len(resources) != len(query.ResourceRefs) {
			return effective, invalid("acquisition.points", "resourceMismatch")
		}
		index := newSourceResourceIndex(query.ResourceRefs)
		for _, ref := range resources {
			if !index.matches(ref) {
				return effective, invalid("acquisition.points", "resourceMismatch")
			}
		}
		return effective, nil
	}
	if source.usesIndustrialDriver() {
		available, err := industrialResourceSet(source)
		if err != nil {
			return effective, err
		}
		if len(resources) == 0 || len(resources) != len(query.ResourceRefs) {
			return effective, invalid("acquisition.points", "resourceMismatch")
		}
		index := newSourceResourceIndex(query.ResourceRefs)
		seen := make(map[string]struct{}, len(resources))
		for _, ref := range resources {
			if !index.matches(ref) {
				return effective, invalid("acquisition.points", "resourceMismatch")
			}
			if _, duplicate := seen[ref]; duplicate {
				return effective, invalid("acquisition.points", "resourceMismatch")
			}
			seen[ref] = struct{}{}
			if _, ok := available[ref]; !ok {
				return effective, invalid("acquisition.points", "resourceMismatch")
			}
		}
		for _, ref := range query.ResourceRefs {
			if _, ok := available[ref]; !ok {
				return effective, invalid("acquisition.points", "resourceMismatch")
			}
		}
		effective, err = filterIndustrialWatchPoints(effective, query.ResourceRefs)
		if err != nil {
			return effective, invalid("acquisition.points", "resourceMismatch")
		}
		return effective, nil
	}
	if effective.WatchDiscovery != nil && !slices.Equal(resources, query.ResourceRefs) {
		return effective, invalid("acquisition.discovery", "resourceMismatch")
	}
	if effective.MQTT != nil {
		effective.MQTT.QoS = query.QoS
		effective.MQTT.TopicFilters = []string{}
		for _, ref := range query.ResourceRefs {
			effective.MQTT.TopicFilters = append(effective.MQTT.TopicFilters, strings.TrimPrefix(ref, "mqtt:"))
		}
	}
	runtime, err := (StreamDefinition{Model: Publish, NativeResourceRefs: query.ResourceRefs}).EffectiveSource(effective)
	if err != nil {
		return runtime, fmt.Errorf("program acquisition: %w", err)
	}
	return runtime, nil
}
