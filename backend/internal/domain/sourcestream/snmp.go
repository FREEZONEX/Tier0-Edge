package sourcestream

import (
	"fmt"
	"net/url"
	"strings"

	"backend/internal/domain/common"
	"backend/internal/industrialread/snmp"
	"backend/internal/sourceresource"
)

const SNMP Protocol = "snmp"

type SNMPOptions = sourceresource.SNMPOptions
type SNMPPoint = sourceresource.SNMPPoint

func (d SourceDefinition) validateSNMP(endpoint *url.URL, collection bool) error {
	if d.SNMP == nil || d.MQTT != nil || d.OPCUA != nil || d.Modbus != nil || d.S7 != nil || d.KNX != nil || d.BACnet != nil {
		return invalid("snmp", "protocolConfigMismatch")
	}
	if endpoint.Scheme != "udp" || (endpoint.Path != "" && endpoint.Path != "/") {
		return invalid("endpoint", "invalidScheme")
	}
	o := d.SNMP
	if o.AuthProtocol != "sha256" && o.AuthProtocol != "sha1" {
		return invalid("snmp.authProtocol", "unsupported")
	}
	if o.PollIntervalMs != 0 && (o.PollIntervalMs < 100 || o.PollIntervalMs > 3600000) {
		return invalid("snmp.pollIntervalMs", "outOfRange")
	}
	if collection && len(o.Points) == 0 {
		return invalid("snmp.points", "required")
	}
	if len(o.Points) > sourceresource.MaxSNMPPoints {
		return invalid("snmp.points", "outOfRange")
	}
	seen := map[string]bool{}
	for i, point := range o.Points {
		field := fmt.Sprintf("snmp.points[%d]", i)
		if seen[point.ID] || strings.TrimSpace(point.ID) != point.ID || validateName(point.ID, "") != nil || strings.ContainsAny(point.ID, ":\x00\r\n") {
			return invalid(field+".id", "duplicateOrEmpty")
		}
		seen[point.ID] = true
		if _, ok := sourceresource.SNMPOID(point.OID); !ok {
			return invalid(field+".oid", "unsupported")
		}
		switch point.WriteType {
		case "", "integer", "gauge", "octet-string":
		default:
			return invalid(field+".writeType", "unsupported")
		}
		if len([]rune(point.Unit)) > common.NameMaxLen {
			return invalid(field+".unit", "outOfRange")
		}
	}
	return nil
}

// SNMPWireCredentials maps the Source-owned encrypted material to the shared
// driver without putting passphrases in Source documents or point options.
func SNMPWireCredentials(c Credential) snmp.Credentials {
	return snmp.Credentials{
		Username: c.Values["username"], AuthPassphrase: c.Values["authPassphrase"], PrivPassphrase: c.Values["privPassphrase"],
	}
}

func ValidSNMPCredential(c Credential) bool {
	if c.Kind != "custom" || len(c.Values) != 3 {
		return false
	}
	user, auth, privacy := c.Values["username"], c.Values["authPassphrase"], c.Values["privPassphrase"]
	return len(user) > 0 && len(user) <= 32 && !strings.ContainsAny(user, "\x00\r\n") &&
		len(auth) >= 8 && len(auth) <= 255 && len(privacy) >= 8 && len(privacy) <= 255
}
