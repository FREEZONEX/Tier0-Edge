package unsv2

import (
	"encoding/json"
	"fmt"
	"strings"

	"backend/internal/domain/sourcestream"
)

const legacyIndustrialExtension = "enterpriseIndustrialLegacy"

type legacyIndustrial struct {
	Options  json.RawMessage `json:"options"`
	Endpoint string          `json:"endpoint"`
}

func legacyIndustrialField(protocol string) string {
	switch protocol {
	case "s7", "snmp":
		return protocol
	case "knxnet-ip":
		return "knx"
	case "bacnet-ip":
		return "bacnet"
	}
	return ""
}

func normalizeLegacyBACnetDocument(raw json.RawMessage) json.RawMessage {
	var doc map[string]json.RawMessage
	if json.Unmarshal(raw, &doc) == nil && resourceString(doc, "protocol") == "bacnet-ip" {
		return portableIndustrialDocument(raw)
	}
	return raw
}

// Retain typed point encodings and existing resource identities in an explicit
// compatibility extension. The runtime uses the original options on round trips.
func portableIndustrialDocument(raw json.RawMessage) json.RawMessage {
	var doc map[string]json.RawMessage
	if json.Unmarshal(raw, &doc) != nil {
		return raw
	}
	protocol := resourceString(doc, "protocol")
	field := legacyIndustrialField(protocol)
	if field == "" || len(doc[field]) == 0 || len(doc["industrial"]) > 0 {
		return raw
	}
	var def sourcestream.SourceDefinition
	if json.Unmarshal(raw, &def) != nil {
		return raw
	}
	var extensions map[string]json.RawMessage
	_ = json.Unmarshal(doc["extensions"], &extensions)
	if _, exists := extensions[legacyIndustrialExtension]; exists {
		return raw
	}

	var options any
	wireField, scheme := "industrial", "udp"
	switch {
	case def.S7 != nil:
		scheme = "tcp"
		points := make([]map[string]any, 0, len(def.S7.Points))
		areas := map[string]string{"input": "I", "output": "Q", "merker": "M"}
		for _, p := range def.S7.Points {
			area := areas[p.Area]
			if p.Area == "db" {
				area = fmt.Sprintf("DB%d", p.DBNumber)
			}
			points = append(points, map[string]any{"id": p.ID, "address": fmt.Sprintf("%s:%d", area, p.Start), "count": p.Size, "writable": p.Writable})
		}
		options = map[string]any{"rack": def.S7.Rack, "slot": def.S7.Slot, "points": points}
	case def.KNX != nil:
		points := make([]map[string]any, 0, len(def.KNX.Points))
		for _, p := range def.KNX.Points {
			points = append(points, map[string]any{"id": p.ID, "address": p.GroupAddress, "writable": p.Writable})
		}
		options = map[string]any{"points": points}
	case def.SNMP != nil:
		points := make([]map[string]any, 0, len(def.SNMP.Points))
		for _, p := range def.SNMP.Points {
			point := map[string]any{"id": p.ID, "address": p.OID, "count": 1}
			if p.WriteType != "" {
				point["writable"], point["writeType"] = true, p.WriteType
			}
			points = append(points, point)
		}
		// The username stays in the Enterprise credentials. It cannot be
		// inferred from the connection document.
		options = map[string]any{"securityLevel": "authPriv", "points": points}
	case def.BACnet != nil:
		wireField = "bacnet"
		options = map[string]any{"deviceInstance": def.BACnet.DeviceInstance}
		if len(def.BACnet.Points) == 0 && def.BACnet.PollIntervalMs == 0 {
			if _, endpoint, ok := strings.Cut(def.Endpoint, "://"); ok {
				doc["endpoint"], _ = json.Marshal(scheme + "://" + endpoint)
			}
			doc[wireField], _ = json.Marshal(options)
			out, _ := json.Marshal(doc)
			return out
		}
	default:
		return raw
	}

	if extensions == nil {
		extensions = map[string]json.RawMessage{}
	}
	extensions[legacyIndustrialExtension], _ = json.Marshal(legacyIndustrial{Options: doc[field], Endpoint: def.Endpoint})
	doc["extensions"], _ = json.Marshal(extensions)
	delete(doc, field)
	doc[wireField], _ = json.Marshal(options)
	if _, endpoint, ok := strings.Cut(def.Endpoint, "://"); ok {
		doc["endpoint"], _ = json.Marshal(scheme + "://" + endpoint)
	}
	out, _ := json.Marshal(doc)
	return out
}

func nativeIndustrialDocument(raw json.RawMessage) (json.RawMessage, error) {
	var doc, extensions map[string]json.RawMessage
	if json.Unmarshal(raw, &doc) != nil || json.Unmarshal(doc["extensions"], &extensions) != nil {
		return raw, nil
	}
	compatibility, exists := extensions[legacyIndustrialExtension]
	if !exists {
		return raw, nil
	}
	path := "document.extensions." + legacyIndustrialExtension
	var legacy legacyIndustrial
	field := legacyIndustrialField(resourceString(doc, "protocol"))
	if field == "" || Decode(compatibility, &legacy) != nil || len(legacy.Options) == 0 || legacy.Endpoint == "" {
		return nil, invalid(path, "invalid Enterprise industrial compatibility options")
	}

	wireField := "industrial"
	if field == "bacnet" {
		wireField = field
	} else if _, exists := doc[field]; exists {
		return nil, invalid(path, "legacy protocol options and compatibility extension are mutually exclusive")
	}
	wireOptions, wireEndpoint := doc[wireField], doc["endpoint"]
	delete(doc, wireField)
	doc[field] = legacy.Options
	doc["endpoint"], _ = json.Marshal(legacy.Endpoint)
	delete(extensions, legacyIndustrialExtension)
	if len(extensions) == 0 {
		delete(doc, "extensions")
	} else {
		doc["extensions"], _ = json.Marshal(extensions)
	}
	native, _ := json.Marshal(doc)
	var projected map[string]json.RawMessage
	_ = json.Unmarshal(portableIndustrialDocument(native), &projected)
	matches := func(a, b json.RawMessage) bool {
		var x, y any
		return decodeNumberJSON(a, &x) == nil && decodeNumberJSON(b, &y) == nil && equalJSONValue(x, y)
	}
	if !matches(wireOptions, projected[wireField]) || !matches(wireEndpoint, projected["endpoint"]) {
		return nil, invalid(path, "connection and point options must match the compatibility document; update the complete document together")
	}
	return native, nil
}
