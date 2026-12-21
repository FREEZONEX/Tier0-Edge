package sourcestream

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"backend/internal/sourceresource"
)

// Industrial fieldbus protocols served by the unified protocol runtime. Each
// one is a client: the runtime opens the device connection and exposes the
// declared points as native resources.
const (
	S7     Protocol = "s7"
	KNXnet Protocol = "knxnet-ip"
	BACnet Protocol = "bacnet-ip"
)

// S7Point names one memory area slice of a Siemens S7 controller.
type S7Point = sourceresource.S7Point

// S7Options is the connection and point set of an S7 controller.
type S7Options = sourceresource.S7Options

// KNXPoint names one KNX group address.
type KNXPoint = sourceresource.KNXPoint

// KNXOptions is the tunnel and point set of a KNXnet/IP gateway.
type KNXOptions = sourceresource.KNXOptions

// BACnetPoint names one BACnet object property.
type BACnetPoint = sourceresource.BACnetPoint

// BACnetOptions is the device and point set of a BACnet/IP controller.
type BACnetOptions = sourceresource.BACnetOptions

var knxGroupAddress = regexp.MustCompile(`^([0-9]{1,2})/([0-9]{1,2})/([0-9]{1,3})$`)
var knxDpt = regexp.MustCompile(`^[0-9]{1,3}\.[0-9]{3}$`)

// s7DataTypes are the point encodings the runtime can decode.
var s7DataTypes = map[string]int{
	"bool": 1, "byte": 1, "int16": 2, "uint16": 2, "int32": 4,
	"uint32": 4, "float32": 4, "float64": 8, "string": 1,
}

var s7Areas = map[string]bool{"db": true, "merker": true, "input": true, "output": true}

// validateIndustrial checks the three fieldbus protocols. collection is true
// when the caller needs the declared point set, as discovery always does.
func (d SourceDefinition) validateIndustrial(u *url.URL, schemes map[string]bool, collection bool) error {
	switch d.Protocol {
	case S7:
		if d.S7 == nil || d.MQTT != nil || d.OPCUA != nil || d.Modbus != nil || d.KNX != nil || d.BACnet != nil {
			return invalid("s7", "protocolConfigMismatch")
		}
		if !schemes[u.Scheme] {
			return invalid("endpoint", "invalidScheme")
		}
		o := d.S7
		if o.Rack < 0 || o.Rack > 7 || o.Slot < 0 || o.Slot > 31 {
			return invalid("s7.rackSlot", "outOfRange")
		}
		seen := map[string]bool{}
		for i, p := range o.Points {
			field := fmt.Sprintf("s7.points[%d]", i)
			if p.ID == "" || seen[p.ID] {
				return invalid(field+".id", "duplicateOrEmpty")
			}
			seen[p.ID] = true
			if !s7Areas[p.Area] {
				return invalid(field+".area", "unsupported")
			}
			if p.Area == "db" && (p.DBNumber < 1 || p.DBNumber > 65535) {
				return invalid(field+".dbNumber", "outOfRange")
			}
			if p.Area != "db" && p.DBNumber != 0 {
				return invalid(field+".dbNumber", "unsupported")
			}
			width, ok := s7DataTypes[p.DataType]
			if !ok {
				return invalid(field+".dataType", "unsupported")
			}
			if p.Start < 0 || p.Start > 65535 || p.Size < 1 || p.Size > 2048 || p.Start+p.Size > 65536 {
				return invalid(field, "outOfRange")
			}
			if p.DataType == "string" {
				if p.Size > 256 {
					return invalid(field+".size", "outOfRange")
				}
			} else if p.Size < width || p.Size%width != 0 {
				return invalid(field+".size", "outOfRange")
			}
		}
		if collection && len(o.Points) == 0 {
			return invalid("s7.points", "required")
		}
		return nil
	case KNXnet:
		if d.KNX == nil || d.MQTT != nil || d.OPCUA != nil || d.Modbus != nil || d.S7 != nil || d.BACnet != nil {
			return invalid("knx", "protocolConfigMismatch")
		}
		if !schemes[u.Scheme] {
			return invalid("endpoint", "invalidScheme")
		}
		o := d.KNX
		if o.IndividualAddress != "" && len(o.IndividualAddress) > 15 {
			return invalid("knx.individualAddress", "outOfRange")
		}
		seen := map[string]bool{}
		for i, p := range o.Points {
			field := fmt.Sprintf("knx.points[%d]", i)
			if p.ID == "" || seen[p.ID] {
				return invalid(field+".id", "duplicateOrEmpty")
			}
			seen[p.ID] = true
			match := knxGroupAddress.FindStringSubmatch(p.GroupAddress)
			if match == nil {
				return invalid(field+".groupAddress", "unsupported")
			}
			if !knxDpt.MatchString(p.DPT) {
				return invalid(field+".dpt", "unsupported")
			}
		}
		if collection && len(o.Points) == 0 {
			return invalid("knx.points", "required")
		}
		return nil
	case BACnet:
		if d.BACnet == nil || d.MQTT != nil || d.OPCUA != nil || d.Modbus != nil || d.S7 != nil || d.KNX != nil {
			return invalid("bacnet", "protocolConfigMismatch")
		}
		if !schemes[u.Scheme] {
			return invalid("endpoint", "invalidScheme")
		}
		o := d.BACnet
		if o.DeviceInstance > 4194303 {
			return invalid("bacnet.deviceInstance", "outOfRange")
		}
		seen := map[string]bool{}
		for i, p := range o.Points {
			field := fmt.Sprintf("bacnet.points[%d]", i)
			if p.ID == "" || seen[p.ID] {
				return invalid(field+".id", "duplicateOrEmpty")
			}
			seen[p.ID] = true
			if p.ObjectType > 1023 {
				return invalid(field+".objectType", "outOfRange")
			}
			if p.Instance > 4194302 {
				return invalid(field+".instance", "outOfRange")
			}
			if p.Property == 0 {
				return invalid(field+".property", "outOfRange")
			}
		}
		if collection && len(o.Points) == 0 {
			return invalid("bacnet.points", "required")
		}
		return nil
	}
	return invalid("protocol", "unsupported")
}

// industrialEndpointURL parses the endpoint of a fieldbus Source, requiring a
// host and rejecting embedded credentials.
func industrialEndpointURL(endpoint string) (*url.URL, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, invalid("endpoint", "invalidScheme")
	}
	if u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, invalid("endpoint", "invalidScheme")
	}
	return u, nil
}

// trimEndpointScheme keeps the wire contract readable: the runtime receives the
// endpoint including its scheme so it can check the transport it expects.
func trimEndpointScheme(endpoint, scheme string) string {
	return strings.TrimPrefix(endpoint, scheme+"://")
}
