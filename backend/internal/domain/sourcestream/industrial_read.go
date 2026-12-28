package sourcestream

import (
	"backend/internal/industrialread"
	"backend/internal/runtimeenv"
	"encoding/json"
	"errors"
	"strings"
)

const (
	IEC104     Protocol = "iec104"
	Heidenhain Protocol = "heidenhain-lsv2"
	Fanuc      Protocol = "fanuc-focas"
	PROFINET   Protocol = "profinet-io"
	PROFIBUS   Protocol = "profibus-dp"
	IOLink     Protocol = "io-link"
	KeyenceIV2 Protocol = "keyence-iv2"
	EtherCAT   Protocol = "ethercat"
	EtherNetIP Protocol = "ethernet-ip"
	MCSLMP     Protocol = "mc-slmp"
	FINS       Protocol = "fins"
	ADS        Protocol = "ads"
	ModbusRTU  Protocol = "modbus-rtu"
	MTScale    Protocol = "mt-sics"
	SerialLine Protocol = "serial-line"
)

func (p Protocol) PassiveMonitor() bool { return p == PROFINET || p == PROFIBUS }

func (p Protocol) UsesIndustrialAcquisition() bool {
	return p == ADS || p == EtherCAT || p == IOLink || p == KeyenceIV2 || p.PassiveMonitor()
}

func IndustrialReadProtocols() []Protocol {
	names := industrialread.Protocols()
	list := make([]Protocol, len(names))
	for i, name := range names {
		list[i] = Protocol(name)
	}
	return list
}
func (d SourceDefinition) usesIndustrialDriver() bool {
	return industrialread.Supports(string(d.Protocol)) && d.SNMP == nil && d.S7 == nil && d.KNX == nil
}

func industrialResourceSet(source SourceDefinition) (map[string]struct{}, error) {
	reader, err := source.industrialReader()
	if err != nil {
		return nil, err
	}
	available := make(map[string]struct{}, len(reader.Points()))
	for _, point := range reader.Points() {
		available[string(source.Protocol)+":"+point.ID] = struct{}{}
	}
	return available, nil
}

// filterIndustrialWatchPoints narrows a Source-owned industrial point table to
// the resources requested by one watch, preserving connection options.
func filterIndustrialWatchPoints(source SourceDefinition, refs []string) (SourceDefinition, error) {
	available, err := industrialResourceSet(source)
	if err != nil {
		return source, err
	}
	wanted := make(map[string]bool, len(refs))
	for _, ref := range refs {
		if _, ok := available[ref]; !ok || wanted[ref] {
			return source, errors.New("undeclared or duplicate industrial resource")
		}
		wanted[ref] = true
	}
	var options map[string]json.RawMessage
	if err := json.Unmarshal(source.Industrial, &options); err != nil || options == nil {
		return source, errors.New("invalid industrial options")
	}
	rawPoints, ok := options["points"]
	if !ok {
		return source, errors.New("industrial points are missing")
	}
	var points []json.RawMessage
	if err := json.Unmarshal(rawPoints, &points); err != nil {
		return source, errors.New("invalid industrial points")
	}
	selected := make([]json.RawMessage, 0, len(refs))
	seen := make(map[string]bool, len(refs))
	for _, raw := range points {
		var header struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(raw, &header) != nil || header.ID == "" {
			return source, errors.New("invalid industrial point")
		}
		ref := string(source.Protocol) + ":" + header.ID
		if !wanted[ref] || seen[ref] {
			continue
		}
		seen[ref] = true
		selected = append(selected, raw)
	}
	if len(selected) != len(refs) {
		return source, errors.New("industrial resource mismatch")
	}
	encodedPoints, err := json.Marshal(selected)
	if err != nil {
		return source, err
	}
	options["points"] = encodedPoints
	encodedOptions, err := json.Marshal(options)
	if err != nil {
		return source, err
	}
	source.Industrial = encodedOptions
	return source, nil
}

func (d SourceDefinition) industrialReader() (industrialread.Source, error) {
	if runtimeenv.IsK3s() && strings.HasPrefix(d.Endpoint, "serial:") {
		return industrialread.Source{}, errors.New("container-only K3s requires a TCP serial gateway")
	}
	return industrialread.New(string(d.Protocol), d.Endpoint, d.Industrial)
}

func industrialReadCatalog() []map[string]any {
	specs := industrialread.Specs()
	list := make([]map[string]any, 0, len(specs))
	for _, s := range specs {
		if s.Protocol == string(SNMP) || s.Protocol == string(S7) || s.Protocol == string(KNXnet) {
			continue
		} // The protocol already has a native catalog entry.
		schemes := []string{s.Network}
		if !runtimeenv.IsK3s() && (s.Protocol == "serial-line" || s.Protocol == "mt-sics" || s.Protocol == "modbus-rtu") {
			schemes = append(schemes, "serial")
		}
		document := SourceDefinition{Protocol: Protocol(s.Protocol), Role: ClientRole, RuntimeLocation: "local", Industrial: s.ExampleOptions}
		models := []AccessModel{Publish, Subscribe}
		if document.Protocol == IOLink {
			schemes = append(schemes, "https")
		}
		if document.Protocol.UsesIndustrialAcquisition() && document.Protocol != ADS {
			models = []AccessModel{Publish}
		}
		if document.Protocol == PROFINET {
			document.Endpoint = "profinet-io://local/eth1"
		}
		if document.Protocol == PROFIBUS {
			document.Endpoint = "profibus-dp://local/dp0"
		}
		if document.Protocol == EtherCAT {
			document.Endpoint = "ethercat://local/0"
		}
		list = append(list, map[string]any{"id": Protocol(s.Protocol), "name": s.Name, "description": s.Description, "runtime": "go", "location": "local", "roles": []ConnectionRole{ClientRole}, "models": models, "credentialKinds": []string{}, "optionsSchema": s.Schema, "defaultPort": s.DefaultPort, "endpointSchemes": schemes, "document": document})
	}
	return list
}
