package sourceresource

import (
	"strconv"
	"strings"
)

const MaxSNMPPoints = 256

type SNMPPoint struct {
	ID        string `json:"id"`
	OID       string `json:"oid"`
	Unit      string `json:"unit,omitempty"`
	WriteType string `json:"writeType,omitempty"`
}

type SNMPOptions struct {
	AuthProtocol   string      `json:"authProtocol"`
	PollIntervalMs int         `json:"pollIntervalMs,omitempty"`
	Points         []SNMPPoint `json:"points,omitempty"`
}

func (p SNMPPoint) NativeResource() NativeResource {
	models := []AccessModel{Publish, RequestReply}
	if p.WriteType != "" {
		models = append(models, Subscribe)
	}
	metadata := map[string]any{"oid": p.OID, "writable": p.WriteType != ""}
	if p.WriteType != "" {
		metadata["writeType"] = p.WriteType
	}
	if p.Unit != "" {
		metadata["unit"] = p.Unit
	}
	return NativeResource{ID: "snmp:" + p.ID, Name: p.ID, Models: models, Metadata: metadata}
}

func SNMPOID(oid string) (string, bool) {
	if len(oid) > 1408 {
		return "", false
	}
	parts := strings.Split(strings.TrimPrefix(oid, "."), ".")
	if len(parts) < 2 || len(parts) > 128 {
		return "", false
	}
	var root uint64
	for i, part := range parts {
		value, err := strconv.ParseUint(part, 10, 32)
		if err != nil || (i == 0 && value > 2) || (i == 1 && (root < 2 && value > 39 || value > 0xffffffff-80)) {
			return "", false
		}
		if i == 0 {
			root = value
		}
		parts[i] = strconv.FormatUint(value, 10)
	}
	return "." + strings.Join(parts, "."), true
}
