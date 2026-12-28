// Package sourcestream defines protocol connections and independent UNS mappings.
// It does not reuse Node-RED flows or expose a separate driver registry.
package sourcestream

import (
	"backend/internal/camera"
	"backend/internal/industrialread"
	"backend/internal/infra/sparkplug"
	"backend/internal/kafkaread"
	"backend/internal/readprofiles"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"backend/internal/domain/common"
	"backend/internal/domain/notify"
	"backend/internal/domain/unsmeta"
	"backend/internal/sourceresource"
	"backend/internal/streamexec"
)

type Protocol string
type AccessModel = sourceresource.AccessModel
type ConnectionRole string

const (
	ClientRole ConnectionRole = "client"
	ServerRole ConnectionRole = "server"
)

const (
	HTTP               Protocol    = "http-api"
	OAuth              Protocol    = "oauth2"
	MQTT               Protocol    = "mqtt"
	OPCUA              Protocol    = "opcua"
	OPCDA              Protocol    = "opcda"
	ModbusTCP          Protocol    = "modbus-tcp"
	USBHID             Protocol    = "usb-hid"
	TCP                Protocol    = "tcp"
	RTSP               Protocol    = "rtsp"
	TCPFramesResource              = "tcp:frames"
	HIDTextResource                = "usb-hid:text"
	Publish            AccessModel = sourceresource.Publish
	Subscribe          AccessModel = sourceresource.Subscribe
	RequestReply       AccessModel = sourceresource.RequestReply
	ProgramAccess      AccessModel = "program"
	MaxScriptBytes                 = 128 * 1024
	MaxScriptTimeoutMs             = 30000
)

// ValidationError uses stable field/code values; HTTP and localization belong
// to the API boundary. Never include connection values or credentials in errors.
type ValidationError struct {
	Field       string `json:"field"`
	Code        string `json:"code"`
	SourceID    string `json:"sourceId,omitempty"`
	ResourceRef string `json:"resourceRef,omitempty"`
}

func (e *ValidationError) Error() string { return e.Field + ": " + e.Code }

func invalid(field, code string) error { return &ValidationError{Field: field, Code: code} }

type MQTTOptions struct {
	KeepAliveSeconds      *uint16         `json:"keepAliveSeconds,omitempty"`
	DeviceIdentity        bool            `json:"deviceIdentity,omitempty"`
	PayloadFormat         string          `json:"payloadFormat,omitempty"`
	CACertificate         string          `json:"caCertificate,omitempty"`
	PacketEnvelope        bool            `json:"packetEnvelope,omitempty"`
	AsyncPublish          bool            `json:"asyncPublish,omitempty"`
	Ephemeral             bool            `json:"-"`
	ClientID              string          `json:"clientId"`
	QoS                   int             `json:"qos,omitempty"`
	Subscriptions         map[string]byte `json:"subscriptions,omitempty"`
	PublishTopics         []string        `json:"publishTopics,omitempty"`
	TopicFilters          []string        `json:"topicFilters,omitempty"`
	RequestTopic          string          `json:"requestTopic,omitempty"`
	ReplyTopic            string          `json:"replyTopic,omitempty"`
	ReplyTopicField       string          `json:"replyTopicField,omitempty"`
	CorrelationField      string          `json:"correlationField,omitempty"`
	ServerSubscribeTopics []string        `json:"serverSubscribeTopics,omitempty"`
}

// OPCDAOptions describes a server, its declared item IDs and the explicit
// subset allowed for writeback. Undeclared or non-writable items stay read-only.
type OPCDAOptions struct {
	CLSID           string   `json:"clsid"`
	ItemIDs         []string `json:"itemIds,omitempty"`
	WritableItemIDs []string `json:"writableItemIds,omitempty"`
	PollIntervalMs  int      `json:"pollIntervalMs,omitempty"`
}

type OPCUAOptions struct {
	SessionTimeoutMs   int               `json:"sessionTimeoutMs,omitempty"`
	RequestTimeoutMs   int               `json:"requestTimeoutMs,omitempty"`
	ReadBatchSize      int               `json:"readBatchSize,omitempty"`
	ServerCertificate  string            `json:"serverCertificate,omitempty"`
	SecurityMode       string            `json:"securityMode"`
	SecurityPolicy     string            `json:"securityPolicy"`
	NodeIDs            []string          `json:"nodeIds,omitempty"`
	SamplingIntervalMs int               `json:"samplingIntervalMs,omitempty"`
	ServerNodes        []OPCUAServerNode `json:"serverNodes,omitempty"`
}

// Client tuning accepts whole milliseconds and node counts. Zero selects the default.
func (o *OPCUAOptions) ValidateClientTuning() error {
	if o.SessionTimeoutMs < 0 || int64(o.SessionTimeoutMs) > math.MaxUint32 {
		return invalid("opcua.sessionTimeoutMs", "outOfRange")
	}
	if o.RequestTimeoutMs < 0 || int64(o.RequestTimeoutMs) > math.MaxUint32 {
		return invalid("opcua.requestTimeoutMs", "outOfRange")
	}
	if o.ReadBatchSize < 0 || int64(o.ReadBatchSize) > math.MaxUint32 {
		return invalid("opcua.readBatchSize", "outOfRange")
	}
	return nil
}

type OPCUAServerNode struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	NodeClass string `json:"nodeClass"`
	DataType  string `json:"dataType"`
	Direction string `json:"direction"`
}
type ModbusRange = sourceresource.ModbusRange
type ModbusOptions = sourceresource.ModbusOptions

const CameraEventsResource = "camera:events"

type CameraOptions struct {
	MaxFPS      float64        `json:"maxFps"`
	MaxWidth    int            `json:"maxWidth"`
	JPEGQuality int            `json:"jpegQuality"`
	Sampling    CameraSampling `json:"sampling"`
}

type CameraSampling struct {
	Mode string `json:"mode"`
}

type TCPOptions struct {
	Framing          string `json:"framing"`
	DelimiterHex     string `json:"delimiterHex,omitempty"`
	IncludeDelimiter bool   `json:"includeDelimiter,omitempty"`
	FixedSize        int    `json:"fixedSize,omitempty"`
	MaxFrameBytes    int    `json:"maxFrameBytes"`
	IdleTimeoutMs    int    `json:"idleTimeoutMs,omitempty"`
}

// SourceDefinition is the user-owned connection document. Authentication uses
// an opaque reference; secret material is never part of exported configuration.
type SourceDefinition struct {
	// Exact business topic granted internally for this Local Broker publish call.
	LocalBrokerPublishTopic string `json:"-"`

	LocalBroker          bool                        `json:"-"` // Set only after loading the node-owned Source.
	odbcArguments        json.RawMessage             // Bound parameters for one read only.
	streamQueries        map[string]string           // Bound to the executing Stream version only.
	DiscoverResourceRefs []string                    `json:"-"`
	DiscoverSelection    bool                        `json:"-"`
	WatchNamespaceURIs   map[string]string           `json:"-"`
	WatchIndustrial      *industrialread.Acquisition `json:"-"`
	WatchOnce            bool                        `json:"-"`
	WatchMethod          string                      `json:"-"`
	WatchNamespacePinned bool                        `json:"-"`
	WatchPointSchema     bool                        `json:"-"`
	WatchPointIdentity   bool                        `json:"-"`
	WatchDiscovery       *OPCUADiscoveryRule         `json:"-"`
	tlsConfig            *tls.Config
	Name                 string                     `json:"name"`
	Description          string                     `json:"description"`
	Protocol             Protocol                   `json:"protocol"`
	SourceType           string                     `json:"sourceType,omitempty"`
	Role                 ConnectionRole             `json:"role,omitempty"`
	Endpoint             string                     `json:"endpoint"`
	SQL                  *SQLConnection             `json:"sql,omitempty"`
	CredentialRef        string                     `json:"credentialRef,omitempty"`
	RuntimeLocation      string                     `json:"runtimeLocation"`
	HTTP                 *HTTPConnection            `json:"http,omitempty"`
	MQTT                 *MQTTConnection            `json:"mqtt,omitempty"`
	OPCUA                *OPCUAConnection           `json:"opcua,omitempty"`
	OPCDA                *OPCDAOptions              `json:"opcda,omitempty"`
	Modbus               *ModbusConnection          `json:"modbus,omitempty"`
	Kafka                *kafkaread.Options         `json:"kafka,omitempty"`
	TCP                  *TCPOptions                `json:"tcp,omitempty"`
	Camera               *CameraOptions             `json:"camera,omitempty"`
	Industrial           json.RawMessage            `json:"industrial,omitempty"`
	S7                   *S7Options                 `json:"s7,omitempty"`
	KNX                  *KNXOptions                `json:"knx,omitempty"`
	BACnet               *BACnetOptions             `json:"bacnet,omitempty"`
	SNMP                 *SNMPOptions               `json:"snmp,omitempty"`
	Extensions           map[string]json.RawMessage `json:"extensions,omitempty"`
	File                 *FileSourceOptions         `json:"file,omitempty"`
	OpenProtocol         *OpenProtocolOptions       `json:"openProtocol,omitempty"`

	FieldbusTimeoutMs        int `json:"fieldbusTimeoutMs,omitempty"`
	ConnectionCheckTimeoutMs int `json:"connectionCheckTimeoutMs,omitempty"`
}

func (d *SourceDefinition) UnmarshalJSON(raw []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return invalid("document", "objectRequired")
	}
	for _, field := range []string{"sdkVersion", "configVersion", "supportedVersions"} {
		if _, exists := fields[field]; exists {
			return invalid(field, "unsupported")
		}
	}
	type connection SourceDefinition
	var value connection
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&value); err != nil {
		return err
	}
	*d = SourceDefinition(value)
	normalizeOPCDAItemLists(d.OPCDA)
	return nil
}

// normalizeOPCDAItemLists repairs the legacy mixed representation emitted by
// the old browse picker. A prefixed item is normalized only when the same
// document also contains raw item IDs; an item whose real OPC DA identity
// genuinely starts with "opcda:" remains untouched.
func normalizeOPCDAItemLists(options *OPCDAOptions) {
	if options == nil {
		return
	}
	mixed := false
	for _, item := range options.ItemIDs {
		if strings.HasPrefix(item, "opcda:") {
			for _, other := range options.ItemIDs {
				if other == strings.TrimPrefix(item, "opcda:") {
					mixed = true
					break
				}
			}
		}
		if mixed {
			break
		}
	}
	if !mixed {
		return
	}
	normalize := func(items []string) []string {
		seen := make(map[string]struct{}, len(items))
		result := make([]string, 0, len(items))
		for _, item := range items {
			if strings.HasPrefix(item, "opcda:") {
				item = strings.TrimPrefix(item, "opcda:")
			}
			if item == "" {
				continue
			}
			if _, exists := seen[item]; exists {
				continue
			}
			seen[item] = struct{}{}
			result = append(result, item)
		}
		return result
	}
	options.ItemIDs = normalize(options.ItemIDs)
	options.WritableItemIDs = normalize(options.WritableItemIDs)
	allowed := make(map[string]struct{}, len(options.ItemIDs))
	for _, item := range options.ItemIDs {
		allowed[item] = struct{}{}
	}
	writable := options.WritableItemIDs[:0]
	for _, item := range options.WritableItemIDs {
		if _, ok := allowed[item]; ok {
			writable = append(writable, item)
		}
	}
	options.WritableItemIDs = writable
}

// Optional collection fields preserve existing Source documents. New mappings
// own their collection configuration and override these values at execution.
type MQTTConnection = MQTTOptions
type OPCUAConnection = OPCUAOptions
type ModbusConnection = ModbusOptions

// RuntimeSource is assembled for a driver operation, never persisted as a Source.
type RuntimeSource = SourceDefinition

// Connection contains only endpoint and authentication/session settings.
func (d SourceDefinition) Connection() RuntimeSource {
	r := d
	if d.Camera != nil {
		value := *d.Camera
		r.Camera = &value
	}
	if d.MQTT != nil {
		value := *d.MQTT
		r.MQTT = &value
	}
	if d.OPCUA != nil {
		value := *d.OPCUA
		r.OPCUA = &value
	}
	if d.OPCDA != nil {
		value := *d.OPCDA
		value.ItemIDs = append([]string(nil), d.OPCDA.ItemIDs...)
		value.WritableItemIDs = append([]string(nil), d.OPCDA.WritableItemIDs...)
		r.OPCDA = &value
	}
	if d.Modbus != nil {
		value := *d.Modbus
		r.Modbus = &value
	}
	if d.S7 != nil {
		value := *d.S7
		r.S7 = &value
	}
	if d.KNX != nil {
		value := *d.KNX
		r.KNX = &value
	}
	if d.BACnet != nil {
		value := *d.BACnet
		r.BACnet = &value
	}
	if d.SNMP != nil {
		value := *d.SNMP
		r.SNMP = &value
	}
	return r
}

func (d SourceDefinition) Validate() error {
	if d.Protocol != RTSP && d.Camera != nil {
		return invalid("camera", "protocolConfigMismatch")
	}
	if d.Protocol == CenterEdgeSource {
		return invalid("protocol", "unsupportedCapability")
	}
	if _, err := d.tlsReferences(); err != nil {
		return err
	}
	for _, field := range []string{"ingress"} {
		if len(d.Extensions[field]) > 0 {
			return invalid("extensions."+field, "unsupportedCapability")
		}
	}
	return d.Connection().validate(false)
}
func (d SourceDefinition) ConnectionRole() ConnectionRole {
	if d.Role == "" {
		return ClientRole
	}
	return d.Role
}

// FieldbusTimeout bounds the device operation while preserving each driver's default.
func (d SourceDefinition) FieldbusTimeout(fallback time.Duration) time.Duration {
	if d.FieldbusTimeoutMs > 0 {
		return time.Duration(d.FieldbusTimeoutMs) * time.Millisecond
	}
	return fallback
}

func (d SourceDefinition) validate(collection bool) error {
	if d.FieldbusTimeoutMs != 0 && (d.FieldbusTimeoutMs < 1 || d.FieldbusTimeoutMs > 10000 || (d.Modbus == nil && d.S7 == nil && d.BACnet == nil && d.KNX == nil && d.SNMP == nil && d.OPCDA == nil)) {
		return invalid("fieldbusTimeoutMs", "invalid")
	}

	if d.ConnectionCheckTimeoutMs != 0 && (d.ConnectionCheckTimeoutMs < 100 || d.ConnectionCheckTimeoutMs > 10000) {
		return invalid("connectionCheckTimeoutMs", "outOfRange")
	}
	if d.MQTT != nil && d.MQTT.KeepAliveSeconds != nil && d.ConnectionRole() == ServerRole {
		return invalid("mqtt.keepAliveSeconds", "clientOnly")
	}
	if d.HTTP != nil && d.HTTP.ResponseHeaderTimeoutMs != 0 && (d.ConnectionRole() == ServerRole || d.HTTP.ResponseHeaderTimeoutMs < 1 || d.HTTP.ResponseHeaderTimeoutMs > streamexec.MaxProgramSourceTimeoutMs) {
		return invalid("http.responseHeaderTimeoutMs", "invalid")
	}

	if d.OPCDA != nil && d.Protocol != OPCDA {
		return invalid("opcda", "protocolConfigMismatch")
	}
	if d.SNMP != nil && d.Protocol != SNMP {
		return invalid("snmp", "protocolConfigMismatch")
	}
	if d.OpenProtocol != nil && d.Protocol != OpenProtocol {
		return invalid("openProtocol", "protocolConfigMismatch")
	}
	if d.File != nil && d.Protocol != FileRead {
		return invalid("file", "protocolConfigMismatch")
	}
	if err := validateName(d.Name, d.Description); err != nil {
		return err
	}
	if d.RuntimeLocation != "local" {
		return invalid("runtimeLocation", "unsupported")
	}
	if d.ConnectionRole() != ClientRole && d.ConnectionRole() != ServerRole {
		return invalid("role", "unsupported")
	}
	if d.SourceType != "" {
		allowed := map[string]bool{"plant0-simctl": true, "pi-web-api": true, "plex-mes": true, "wms-rest": true, "sap-odata": true, "yonyou-yonbip": true, "kingdee-jdy": true, "ngp": true, "kingdee-k3cloud": true, "salesforce": true, "teamcenter": true, "hikvision-isapi": true}
		_, readProfile := readprofiles.Lookup(d.SourceType)
		if (!allowed[d.SourceType] && !readProfile) || (d.Protocol != HTTP && d.Protocol != OAuth) || d.ConnectionRole() != ClientRole {
			return invalid("sourceType", "unsupported")
		}
		if d.SourceType == "plant0-simctl" && (d.Protocol != HTTP || d.CredentialRef != "" || d.HTTP == nil || d.HTTP.Authentication != "none" || len(d.HTTP.Headers) != 0) {
			return invalid("http.authentication", "publicReadOnlySource")
		}
	}
	if d.Protocol != TCP && d.TCP != nil {
		return invalid("tcp", "protocolConfigMismatch")
	}
	if d.ConnectionRole() == ServerRole && d.Protocol != MQTT && d.Protocol != OPCUA && d.Protocol != HTTP && d.Protocol != TCP {
		return invalid("role", "sourceUnsupported")
	}
	u, err := url.Parse(d.Endpoint)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return invalid("endpoint", "invalid")
	}
	if u.Port() != "" {
		port, err := strconv.Atoi(u.Port())
		if err != nil || port < 1 || port > 65535 {
			return invalid("endpoint", "invalidPort")
		}
	}
	if d.Protocol != EdgeSQL && d.SQL != nil {
		return invalid("sql", "protocolConfigMismatch")
	}
	if d.Protocol != HTTP && d.Protocol != OAuth && d.HTTP != nil {
		return invalid("http", "protocolConfigMismatch")
	}
	// A Server Source selects a platform listener, never an arbitrary bind address.
	if d.ConnectionRole() == ServerRole && ((d.Protocol == MQTT && d.Endpoint != "mqtt://managed") || (d.Protocol == OPCUA && d.Endpoint != "opc.tcp://managed") || (d.Protocol == HTTP && d.Endpoint != "http://managed")) {
		return invalid("endpoint", "managedServerRequired")
	}
	if d.Protocol == RTSP {
		if d.Camera == nil {
			return invalid("camera", "required")
		}
		if d.MQTT != nil || d.OPCUA != nil || d.Modbus != nil || d.Kafka != nil || d.S7 != nil || d.KNX != nil || d.BACnet != nil || len(d.Industrial) != 0 {
			return invalid("camera", "protocolConfigMismatch")
		}
		if !strings.HasPrefix(d.Endpoint, "rtsp://") || camera.ValidateEndpoint(d.Endpoint) != nil || IsReservedPlatformHost(u.Hostname()) {
			return invalid("endpoint", "invalid")
		}
		if d.CredentialRef != "" && !unsmeta.ValidID(d.CredentialRef) {
			return invalid("credentialRef", "invalid")
		}
		if math.IsNaN(d.Camera.MaxFPS) || d.Camera.MaxFPS < 0.01 || d.Camera.MaxFPS > 5 {
			return invalid("camera.maxFps", "outOfRange")
		}
		if d.Camera.MaxWidth < 64 || d.Camera.MaxWidth > 4096 {
			return invalid("camera.maxWidth", "outOfRange")
		}
		if d.Camera.JPEGQuality < 1 || d.Camera.JPEGQuality > 100 {
			return invalid("camera.jpegQuality", "outOfRange")
		}
		if d.Camera.Sampling.Mode != "fixed" {
			return invalid("camera.sampling.mode", "unsupported")
		}
		return nil
	}
	if d.Protocol == TCP {
		if d.TCP == nil || d.CredentialRef != "" || d.MQTT != nil || d.OPCUA != nil || d.Modbus != nil || d.Kafka != nil || d.S7 != nil || d.KNX != nil || d.BACnet != nil || d.SNMP != nil || len(d.Industrial) != 0 || d.File != nil || d.OpenProtocol != nil || u.Scheme != "tcp" || u.Port() == "" || (u.Path != "" && u.Path != "/") {
			return invalid("tcp", "invalid")
		}
		if d.ConnectionRole() == ServerRole && u.Hostname() != "managed" {
			return invalid("endpoint", "managedServerRequired")
		}
		if d.TCP.MaxFrameBytes < 1 || d.TCP.MaxFrameBytes > 64*1024 {
			return invalid("tcp.maxFrameBytes", "outOfRange")
		}
		if d.TCP.IdleTimeoutMs != 0 && (d.TCP.IdleTimeoutMs < 1000 || d.TCP.IdleTimeoutMs > 3600000) {
			return invalid("tcp.idleTimeoutMs", "outOfRange")
		}
		switch d.TCP.Framing {
		case "chunk":
			if d.TCP.DelimiterHex != "" || d.TCP.FixedSize != 0 || d.TCP.IncludeDelimiter {
				return invalid("tcp", "invalid")
			}
		case "delimiter":
			delimiter, err := hex.DecodeString(d.TCP.DelimiterHex)
			if err != nil || len(delimiter) == 0 || len(delimiter) > 64 || d.TCP.FixedSize != 0 {
				return invalid("tcp.delimiterHex", "invalid")
			}
		case "fixed":
			if d.TCP.FixedSize < 1 || d.TCP.FixedSize > d.TCP.MaxFrameBytes || d.TCP.DelimiterHex != "" || d.TCP.IncludeDelimiter {
				return invalid("tcp.fixedSize", "invalid")
			}
		default:
			return invalid("tcp.framing", "invalid")
		}
		return nil
	}
	if d.Protocol == Kafka {
		if d.ConnectionRole() != ClientRole || d.CredentialRef != "" || d.Kafka == nil || d.MQTT != nil || d.OPCUA != nil || d.Modbus != nil || d.S7 != nil || d.KNX != nil || d.BACnet != nil || len(d.Industrial) > 0 {
			return invalid("kafka", "protocolConfigMismatch")
		}
		if _, err := kafkaread.New(d.Endpoint, *d.Kafka); err != nil {
			return invalid("kafka", "invalid")
		}
		return nil
	}
	if d.Kafka != nil {
		return invalid("kafka", "protocolConfigMismatch")
	}
	if d.usesIndustrialDriver() {
		if d.ConnectionRole() != ClientRole || d.S7 != nil || d.KNX != nil || d.BACnet != nil || d.MQTT != nil || d.OPCUA != nil || d.Modbus != nil {
			return invalid("industrial", "protocolConfigMismatch")
		}
		reader, err := d.industrialReader()
		if err != nil {
			return invalid("industrial", "invalid")
		}
		if d.CredentialRef != "" && !reader.RequiresSNMPCredentials() {
			return invalid("credentialRef", "protocolConfigMismatch")
		}
		return nil
	}
	if len(d.Industrial) != 0 {
		return invalid("industrial", "protocolConfigMismatch")
	}
	if d.Protocol == S7 || d.Protocol == KNXnet || d.Protocol == BACnet {
		schemes := map[string]bool{"s7": d.Protocol == S7, "knxnet-ip": d.Protocol == KNXnet, "bacnet-ip": d.Protocol == BACnet, "udp": d.Protocol == BACnet}
		return d.validateIndustrial(u, schemes, collection)
	}
	switch d.Protocol {
	case SNMP:
		return d.validateSNMP(u, collection)
	case OpenProtocol:
		return validateOpenProtocol(d)
	case EdgeSQL:
		return validateSQLConnection(d, u)
	case FileRead:
		return d.validateFileSource(u)
	case USBHID:
		_, legacyErr := d.HIDDevice()
		if (!IsHIDDeviceKey(d.Endpoint) && legacyErr != nil) || d.CredentialRef != "" || d.MQTT != nil || d.OPCUA != nil || d.Modbus != nil {
			return invalid("endpoint", "invalid")
		}
	case HTTP, OAuth:
		if d.HTTP == nil || d.MQTT != nil || d.OPCUA != nil || d.Modbus != nil || !validHTTPBase(d.Endpoint) {
			return invalid("http", "invalid")
		}
		if err := ValidateSourceHTTPHeaders(d.HTTP.Headers); err != nil {
			return err
		}
		if d.SourceType == "pi-web-api" {
			if err := validatePIBinding(d); err != nil {
				return err
			}
		}
		if d.SourceType == "teamcenter" {
			if err := validateTeamcenterFiles(d); err != nil {
				return err
			}
		}
		if d.SourceType == "salesforce" {
			if _, err := salesforceQueries(d); err != nil {
				return err
			}
		}
		if d.ConnectionRole() == ServerRole && len(d.HTTP.Headers) > 0 {
			return invalid("http.headers", "clientOnly")
		}
		parameters, err := json.Marshal(d.HTTP.Parameters)
		if err != nil || len(parameters) > 64*1024 || len(d.HTTP.Parameters) > 128 {
			return invalid("http.parameters", "invalid")
		}
		for key := range d.HTTP.Parameters {
			if strings.TrimSpace(key) == "" || len(key) > 128 || strings.ContainsAny(key, "\x00\r\n") {
				return invalid("http.parameters", "invalid")
			}
		}
		if d.HTTP.Port < 0 || d.HTTP.Port > 65535 || d.ConnectionRole() != ServerRole && (d.HTTP.Port != 0 || d.HTTP.Anonymous) {
			return invalid("http.port", "serverOnly")
		}
		if d.ConnectionRole() == ServerRole {
			if d.HTTP.OAuth != nil || d.HTTP.CACertificate != "" || (d.HTTP.Anonymous && d.HTTP.Authentication != "" && d.HTTP.Authentication != "none") || (!d.HTTP.Anonymous && d.HTTP.Authentication != "" && d.HTTP.Authentication != "bearer") {
				return invalid("http.authentication", "invalidServerAuthentication")
			}
			return nil
		}
		if _, err := publicCertificates(d.HTTP.CACertificate, true); err != nil {
			return invalid("http.caCertificate", "invalid")
		}
		if d.Protocol == OAuth {
			if d.HTTP.OAuth == nil || d.HTTP.Authentication != "" {
				return invalid("http.oauth", "invalid")
			}
			return d.HTTP.OAuth.validate()
		}
		if d.HTTP.OAuth != nil {
			return invalid("http.oauth", "unsupported")
		}
		switch d.HTTP.Authentication {
		case "none", "basic", "bearer", "custom", "http":
			return nil
		}
		return invalid("http.authentication", "unsupported")
	case MQTT:
		if d.MQTT == nil || d.OPCUA != nil || d.Modbus != nil {
			return invalid("mqtt", "protocolConfigMismatch")
		}
		if (u.Scheme != "mqtt" && u.Scheme != "mqtts") || (u.Path != "" && u.Path != "/") {
			return invalid("endpoint", "invalidScheme")
		}
		m := d.MQTT
		if m.AsyncPublish && (d.ConnectionRole() != ClientRole || m.QoS != 0 || m.DeviceIdentity || m.PayloadFormat == "sparkplug-b") {
			return invalid("mqtt.asyncPublish", "unsupported")
		}
		if m.DeviceIdentity && (d.ConnectionRole() != ClientRole || u.Scheme != "mqtts" || m.RequestTopic != "" || m.ReplyTopic != "") {
			return invalid("mqtt.deviceIdentity", "unsupported")
		}
		if m.PayloadFormat != "" && ((m.PayloadFormat != "sparkplug-b" && m.PayloadFormat != "json") || d.ConnectionRole() != ClientRole) {
			return invalid("mqtt.payloadFormat", "unsupported")
		}
		if m.CACertificate != "" {
			if _, err := publicCertificates(m.CACertificate, true); err != nil || u.Scheme != "mqtts" {
				return invalid("mqtt.caCertificate", "invalid")
			}
		}
		if strings.TrimSpace(m.ClientID) == "" || m.QoS < 0 || m.QoS > 2 {
			return invalid("mqtt", "invalid")
		}
		for filter, qos := range m.Subscriptions {
			if !validMQTTTopic(filter, true) || qos > 2 {
				return invalid("mqtt.subscriptions", "invalid")
			}
		}
		if len(m.PublishTopics) > 64 || d.ConnectionRole() == ServerRole && len(m.PublishTopics) > 0 {
			return invalid("mqtt.publishTopics", "outOfRange")
		}
		seenTopics := map[string]bool{}
		for _, topic := range m.PublishTopics {
			if seenTopics[topic] || !validMQTTTopic(topic, false) || m.PayloadFormat == "sparkplug-b" && !sparkplug.CommandTopic(topic) {
				return invalid("mqtt.publishTopics", "invalid")
			}
			seenTopics[topic] = true
		}
		for _, filter := range m.TopicFilters {
			if !validMQTTTopic(filter, true) {
				return invalid("mqtt.topicFilters", "invalid")
			}
		}
		if d.ConnectionRole() == ServerRole {
			if len(m.TopicFilters)+len(m.ServerSubscribeTopics) > 1000 {
				return invalid("mqtt", "tooManyResources")
			}
			for _, topic := range append(append([]string{}, m.TopicFilters...), m.ServerSubscribeTopics...) {
				if !validMQTTTopic(topic, true) || strings.HasPrefix(topic, "$") || strings.HasPrefix(topic, "/") {
					return invalid("mqtt", "invalidServerTopic")
				}
			}
			allTopics := len(m.ServerSubscribeTopics) == 1 && m.ServerSubscribeTopics[0] == "#"
			for _, topic := range m.ServerSubscribeTopics {
				if strings.ContainsAny(topic, "+#") && !(allTopics && topic == "#") {
					return invalid("mqtt.serverSubscribeTopics", "concreteTopicRequired")
				}
			}
		} else if len(m.ServerSubscribeTopics) > 0 {
			return invalid("mqtt.serverSubscribeTopics", "serverOnly")
		}
		if m.RequestTopic != "" || m.ReplyTopic != "" || m.ReplyTopicField != "" || m.CorrelationField != "" {
			if !validMQTTTopic(m.RequestTopic, false) || !validMQTTTopic(m.ReplyTopic, false) || !safeField(m.CorrelationField) {
				return invalid("mqtt", "incompleteRequestReply")
			}
			hasReplyTemplate := strings.Count(m.ReplyTopic, "{correlationId}") == 1
			if strings.Contains(m.ReplyTopic, "{") || strings.Contains(m.ReplyTopic, "}") {
				if !hasReplyTemplate || strings.ReplaceAll(m.ReplyTopic, "{correlationId}", "") == "" {
					return invalid("mqtt.replyTopic", "invalidTemplate")
				}
			}
			if hasReplyTemplate != (m.ReplyTopicField != "") || m.ReplyTopicField != "" && !safeField(m.ReplyTopicField) {
				return invalid("mqtt.replyTopicField", "templateRequired")
			}
			if m.RequestTopic == m.ReplyTopic {
				return invalid("mqtt.replyTopic", "requestReplyLoop")
			}
			if d.ConnectionRole() == ServerRole && (strings.HasPrefix(m.RequestTopic, "$") || strings.HasPrefix(m.ReplyTopic, "$") || strings.HasPrefix(m.RequestTopic, "/") || strings.HasPrefix(m.ReplyTopic, "/")) {
				return invalid("mqtt", "invalidServerTopic")
			}
		}
	case OPCDA:
		if d.OPCDA == nil || d.MQTT != nil || d.OPCUA != nil || d.Modbus != nil || d.S7 != nil || d.KNX != nil || d.BACnet != nil || d.SNMP != nil || d.HTTP != nil || d.SQL != nil || d.Kafka != nil || d.TCP != nil || d.File != nil || d.OpenProtocol != nil || len(d.Industrial) != 0 {
			return invalid("opcda", "protocolConfigMismatch")
		}
		if u.Scheme != "opcda" || u.Port() != "" || (u.Path != "" && u.Path != "/") {
			return invalid("endpoint", "invalidScheme")
		}
		if _, err := uuid.Parse(d.OPCDA.CLSID); err != nil {
			return invalid("opcda.clsid", "invalid")
		}
		if d.OPCDA.PollIntervalMs != 0 && (d.OPCDA.PollIntervalMs < 1000 || d.OPCDA.PollIntervalMs > 3600000) {
			return invalid("opcda.pollIntervalMs", "outOfRange")
		}
		if len(d.OPCDA.ItemIDs) > 1024 {
			return invalid("opcda.itemIds", "outOfRange")
		}
		seen := make(map[string]bool, len(d.OPCDA.ItemIDs))
		for _, id := range d.OPCDA.ItemIDs {
			if strings.TrimSpace(id) == "" || len(id) > 1024 || seen[id] {
				return invalid("opcda.itemIds", "invalid")
			}
			seen[id] = true
		}
		writable := make(map[string]bool, len(d.OPCDA.WritableItemIDs))
		for _, id := range d.OPCDA.WritableItemIDs {
			if strings.TrimSpace(id) == "" || len(id) > 1024 || writable[id] || !seen[id] {
				return invalid("opcda.writableItemIds", "invalid")
			}
			writable[id] = true
		}
	case OPCUA:
		if d.OPCUA == nil || d.MQTT != nil || d.Modbus != nil {
			return invalid("opcua", "protocolConfigMismatch")
		}
		if u.Scheme != "opc.tcp" {
			return invalid("endpoint", "invalidScheme")
		}
		o := d.OPCUA
		if err := o.ValidateClientTuning(); err != nil {
			return err
		}
		if d.ConnectionRole() == ServerRole && (o.ReadBatchSize != 0 || o.RequestTimeoutMs != 0 || o.SessionTimeoutMs != 0) {
			return invalid("opcua", "clientOnly")
		}
		if certificates, err := publicCertificates(o.ServerCertificate, false); err != nil || len(certificates) > 1 {
			return invalid("opcua.serverCertificate", "invalid")
		}
		if collection && (o.SamplingIntervalMs < 100 || o.SamplingIntervalMs > 3600000) {
			return invalid("opcua.samplingIntervalMs", "outOfRange")
		}
		if (o.SecurityMode == "None" && o.SecurityPolicy != "None") ||
			(o.SecurityMode != "None" && o.SecurityMode != "Sign" && o.SecurityMode != "SignAndEncrypt") ||
			(o.SecurityMode != "None" && o.SecurityPolicy != "Basic256Sha256" && o.SecurityPolicy != "Aes128_Sha256_RsaOaep" && o.SecurityPolicy != "Aes256_Sha256_RsaPss") {
			return invalid("opcua.securityPolicy", "invalid")
		}
		for _, node := range o.NodeIDs {
			if strings.TrimSpace(node) == "" {
				return invalid("opcua.nodeIds", "invalid")
			}
		}
		if d.ConnectionRole() == ServerRole {
			if len(o.ServerNodes) == 0 || len(o.ServerNodes) > 1000 || len(o.NodeIDs) > 1000 {
				return invalid("opcua.serverNodes", "outOfRange")
			}
			if !((o.SecurityMode == "None" && o.SecurityPolicy == "None") || (o.SecurityMode == "SignAndEncrypt" && o.SecurityPolicy == "Basic256Sha256")) {
				return invalid("opcua.securityPolicy", "unsupportedServerSecurity")
			}
			seen := map[string]bool{}
			for _, node := range o.ServerNodes {
				if node.ID == "" || len(node.ID) > common.NameMaxLen || seen[node.ID] {
					return invalid("opcua.serverNodes.id", "duplicateOrEmpty")
				}
				for i, ch := range node.ID {
					letter := ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z'
					if !letter && (i == 0 || !(ch >= '0' && ch <= '9' || ch == '_' || ch == '-')) {
						return invalid("opcua.serverNodes.id", "invalid")
					}
				}
				seen[node.ID] = true
				if strings.TrimSpace(node.Name) == "" || common.ExceedNameLimit(node.Name) {
					return invalid("opcua.serverNodes.name", "invalid")
				}
				if node.NodeClass != "Variable" && node.NodeClass != "Method" ||
					(node.DataType != "Double" && node.DataType != "Int32" && node.DataType != "Boolean" && node.DataType != "String") ||
					(node.Direction != "ingress" && node.Direction != "egress" && node.Direction != "bidirectional") ||
					(node.NodeClass == "Method" && (node.DataType != "String" || node.Direction != "ingress")) {
					return invalid("opcua.serverNodes", "invalid")
				}
			}
			for _, id := range o.NodeIDs {
				if !seen[id] {
					return invalid("opcua.nodeIds", "outsideDeclaredNodes")
				}
			}
		} else if len(o.ServerNodes) > 0 {
			return invalid("opcua.serverNodes", "serverOnly")
		}
	case ModbusTCP:
		if d.Modbus == nil || d.MQTT != nil || d.OPCUA != nil {
			return invalid("modbus", "protocolConfigMismatch")
		}
		if u.Scheme != "tcp" || (u.Path != "" && u.Path != "/") {
			return invalid("endpoint", "invalidScheme")
		}
		m := d.Modbus
		if len(m.RegistrationPacket) > 128 || strings.IndexFunc(m.RegistrationPacket, func(r rune) bool { return r < ' ' || r > '~' }) >= 0 {
			return invalid("modbus.registrationPacket", "invalid")
		}
		if m.UnitID < 1 || m.UnitID > 247 {
			return invalid("modbus.unitId", "outOfRange")
		}
		if collection && (m.PollIntervalMs < 100 || m.PollIntervalMs > 3600000) {
			return invalid("modbus.pollIntervalMs", "outOfRange")
		}
		seen := map[string]bool{}
		for i, r := range m.Ranges {
			field := fmt.Sprintf("modbus.ranges[%d]", i)
			if r.UnitID != nil && (*r.UnitID < 1 || *r.UnitID > 247) {
				return invalid(field+".unitId", "outOfRange")
			}
			if r.Writable != nil && *r.Writable && r.Table != "holding-register" && r.Table != "coil" {
				return invalid(field+".writable", "readOnlyTable")
			}
			if r.ID == "" || seen[r.ID] {
				return invalid(field+".id", "duplicateOrEmpty")
			}
			seen[r.ID] = true
			maxQuantity := 125
			switch r.Table {
			case "holding-register", "input-register":
			case "coil", "discrete-input":
				maxQuantity = 2000
			default:
				return invalid(field+".table", "unsupported")
			}
			if r.Address < 0 || r.Address > 65535 || r.Quantity < 1 || r.Quantity > maxQuantity || r.Address+r.Quantity > 65536 {
				return invalid(field, "outOfRange")
			}
		}
	default:
		return invalid("protocol", "unsupported")
	}
	return nil
}

// The configured origin is the authority; scripts can only supply paths under
// its prefix. Address validation is repeated at dial time by the HTTP client.
func validHTTPBase(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" || strings.Contains(u.Path, "\\") {
		return false
	}
	for _, part := range strings.Split(u.Path, "/") {
		if part == "." || part == ".." {
			return false
		}
	}
	return true
}

func (d SourceDefinition) HTTPAuthentication() string {
	if d.HTTP == nil {
		return ""
	}
	if d.ConnectionRole() == ServerRole {
		if d.HTTP.Anonymous {
			return "none"
		}
		if d.HTTP.Authentication == "" {
			return "bearer"
		}
	}
	return d.HTTP.Authentication
}

// Protocol-level eligibility is not device capability discovery. Deployment
// must also validate each selected native resource and operation with the driver.
func (d SourceDefinition) Supports(model AccessModel) bool {
	if d.Protocol == Kafka {
		return model == Publish || model == Subscribe
	}
	if d.usesIndustrialDriver() {
		if model == Subscribe {
			r, err := d.industrialReader()
			if err != nil {
				return false
			}
			for _, p := range r.Points() {
				if p.Writable {
					return true
				}
			}
		}
		return model == Publish
	}
	if d.Validate() != nil {
		return false
	}
	if d.Protocol == USBHID || d.Protocol == TCP || d.Protocol == RTSP {
		return model == Publish
	}
	if d.Protocol == SNMP {
		return model == Publish || model == RequestReply
	}
	switch model {
	case Publish, Subscribe:
		return true
	case RequestReply:
		return d.Protocol != MQTT || d.MQTT.RequestTopic != ""
	default:
		return false
	}
}

type ScriptDefinition struct {
	Code      string `json:"code"`
	TimeoutMs int    `json:"timeoutMs"`
}

type SourceBinding struct {
	Alias          string `json:"alias"`
	SourceID       int64  `json:"sourceId"`
	ConfigRevision int64  `json:"configRevision"`
}

const ScriptMode AccessModel = "script"

const MaxScriptSources = 16

type StreamDefinition struct {
	opcuaPointOptions     *opcuaPointOptions
	pointOutput           *pointOutputConfig
	legacyProgram         bool
	ProgramSources        []ProgramSourceBinding     `json:"-"`
	ProgramSourceBindings []ProgramSourceBinding     `json:"-"`
	Sources               []SourceBinding            `json:"sources,omitempty"`
	Collection            *CollectionDefinition      `json:"collection"`
	Name                  string                     `json:"name"`
	Description           string                     `json:"description"`
	SourceID              int64                      `json:"sourceId"`
	Model                 AccessModel                `json:"model"`
	NativeResourceRef     string                     `json:"nativeResourceRef"`
	NativeResourceRefs    []string                   `json:"nativeResourceRefs,omitempty"`
	TopicIDs              []int64                    `json:"topicIds"`
	MetadataTarget        *unsmeta.Mapping           `json:"metadataTarget,omitempty"`
	Script                ScriptDefinition           `json:"script"`
	ResponseScript        *ScriptDefinition          `json:"responseScript,omitempty"`
	Program               *ProgramDefinition         `json:"program,omitempty"`
	Extensions            map[string]json.RawMessage `json:"extensions,omitempty"`
}

// IsCompleteProgram checks the current in-memory representation, never a model version.
func (d StreamDefinition) IsCompleteProgram() bool {
	return (d.Model == "" || d.Model == ProgramAccess) && d.SourceID == 0 && d.Program == nil && d.ResponseScript == nil &&
		d.NativeResourceRef == "" && d.NativeResourceRefs == nil && d.TopicIDs == nil && d.Sources == nil && d.Collection == nil && d.MetadataTarget == nil
}

// Public program documents share one script object and binding contract.
// Persisted historical flat releases use decodeStoredProgram, never this entry.
func (d *StreamDefinition) UnmarshalJSON(raw []byte) error {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil || object == nil {
		return invalid("document", "objectRequired")
	}
	for _, field := range []string{"sdkVersion", "configVersion", "supportedVersions", "model", "sourceId", "collection", "metadataTarget", "program", "responseScript", "topicIds", "nativeResourceRef", "nativeResourceRefs", "timeoutMs"} {
		if _, exists := object[field]; exists {
			return invalid(field, "unsupported")
		}
	}
	for _, field := range []string{"script", "sources", "sourceBindings"} {
		if value, exists := object[field]; exists && strings.TrimSpace(string(value)) == "null" {
			return invalid(field, "invalid")
		}
	}
	var flat struct {
		Name           string                     `json:"name"`
		Description    string                     `json:"description"`
		Script         ScriptDefinition           `json:"script"`
		Sources        []ProgramSourceBinding     `json:"sources,omitempty"`
		SourceBindings []ProgramSourceBinding     `json:"sourceBindings,omitempty"`
		Extensions     map[string]json.RawMessage `json:"extensions,omitempty"`
	}
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&flat); err != nil {
		return err
	}
	*d = StreamDefinition{Name: flat.Name, Description: flat.Description, Model: ProgramAccess,
		Script: flat.Script, ProgramSources: flat.Sources, ProgramSourceBindings: flat.SourceBindings, Extensions: flat.Extensions}
	if err := d.validateProgramBindings(); err != nil {
		return err
	}
	if err := d.indexPointOutput(); err != nil {
		return err
	}
	return d.indexOPCUAPointOptions()
}

func (d StreamDefinition) MarshalJSON() ([]byte, error) {
	if err := d.validateCompleteProgram(false); err != nil {
		return nil, err
	}
	return json.Marshal(struct {
		Name           string                     `json:"name"`
		Description    string                     `json:"description"`
		Script         ScriptDefinition           `json:"script"`
		Sources        []ProgramSourceBinding     `json:"sources,omitempty"`
		SourceBindings []ProgramSourceBinding     `json:"sourceBindings,omitempty"`
		Extensions     map[string]json.RawMessage `json:"extensions,omitempty"`
	}{d.Name, d.Description, d.Script, d.ProgramSources, d.ProgramSourceBindings, d.Extensions})
}

func (d StreamDefinition) validateCompleteProgram(required bool) error {
	if err := d.validateProgramBindings(); err != nil {
		return err
	}
	if d.SourceID != 0 || d.Model != "" && d.Model != ProgramAccess || d.Program != nil || d.ResponseScript != nil ||
		d.NativeResourceRef != "" || d.NativeResourceRefs != nil || d.TopicIDs != nil || d.Sources != nil || d.Collection != nil || d.MetadataTarget != nil {
		return invalid("document", "completeProgramOnly")
	}
	maximum := MaxScriptTimeoutMs
	if d.legacyProgram {
		maximum = streamexec.MaxProgramTimeoutMs
	}
	if d.Script.TimeoutMs > maximum {
		return invalid("timeoutMs", "outOfRange")
	}
	return validateScriptWithTimeout(d.Script, "script", required, maximum)
}

// ResourceRefs is the single source of input selection. Request/reply and
// subscription operations remain singular; publication may select many inputs.
func (d StreamDefinition) ResourceRefs() []string {
	if len(d.NativeResourceRefs) > 0 {
		return d.NativeResourceRefs
	}
	if d.NativeResourceRef != "" {
		return []string{d.NativeResourceRef}
	}
	return nil
}

func (d StreamDefinition) MatchesResource(ref string) bool {
	for _, selected := range d.ResourceRefs() {
		if selected == ref {
			return true
		}
		if d.Model == Publish && strings.HasPrefix(selected, "mqtt:") && strings.HasPrefix(ref, "mqtt:") &&
			mqttFilterMatches(strings.TrimPrefix(selected, "mqtt:"), strings.TrimPrefix(ref, "mqtt:")) {
			return true
		}
	}
	return false
}

// MQTT filters select inputs; the event and script context retain the actual
// Topic name. Wildcards never apply to OPC UA/Modbus IDs or downlink operations.
func mqttFilterMatches(filter, topic string) bool {
	if !validMQTTTopic(filter, true) || !validMQTTTopic(topic, false) {
		return false
	}
	if strings.HasPrefix(topic, "$") && (filter[0] == '+' || filter[0] == '#') {
		return false
	}
	levels, names := strings.Split(filter, "/"), strings.Split(topic, "/")
	for i, level := range levels {
		if level == "#" {
			return true
		}
		if i >= len(names) || (level != "+" && level != names[i]) {
			return false
		}
	}
	return len(levels) == len(names)
}

// ValidateDraft checks the document shape, not connectivity or deployment.
// Drafts may omit references so users can save unfinished work.
func (d StreamDefinition) ValidateDraft() error {
	if err := validateName(d.Name, d.Description); err != nil {
		return err
	}
	return d.validateCompleteProgram(false)
}

// ValidateDeployment is a pure first gate. The service must additionally check
// source revision/health, native operation capabilities, Topic ACL/schema and
// script compilation. Passing this function alone never means "running".
func (d StreamDefinition) ValidateDeployment(sourceID int64, source SourceDefinition) error {
	if err := d.ValidateDraft(); err != nil {
		return err
	}
	if raw := d.Extensions["structureNotifications"]; len(raw) > 0 {
		var mapping structureMapping
		if json.Unmarshal(raw, &mapping) != nil || mapping.SourceID == "" || mapping.EntryID == "" || len(mapping.UserIDs)+len(mapping.GroupIDs) == 0 || notify.ValidateRecipients(mapping.UserIDs, mapping.GroupIDs) != nil {
			return invalid("extensions.structureNotifications", "invalidRecipients")
		}
	}
	return d.validateCompleteProgram(true)
}

func validateName(name, description string) error {
	if strings.TrimSpace(name) == "" || common.ExceedNameLimit(name) {
		return invalid("name", "invalidLength")
	}
	if common.ExceedDescLimit(description) {
		return invalid("description", "invalidLength")
	}
	return nil
}

func validateScript(script ScriptDefinition, field string, required bool) error {
	return validateScriptWithTimeout(script, field, required, MaxScriptTimeoutMs)
}

func validateScriptWithTimeout(script ScriptDefinition, field string, required bool, maxTimeoutMs int) error {
	if required && strings.TrimSpace(script.Code) == "" {
		return invalid(field+".code", "required")
	}
	if len(script.Code) > MaxScriptBytes {
		return invalid(field+".code", "tooLarge")
	}
	if script.TimeoutMs < 1 || script.TimeoutMs > maxTimeoutMs {
		return invalid(field+".timeoutMs", "outOfRange")
	}
	return nil
}

func safeField(field string) bool {
	for _, part := range strings.Split(field, ".") {
		if part == "" || part == "__proto__" || part == "prototype" || part == "constructor" {
			return false
		}
		for _, r := range part {
			if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_') {
				return false
			}
		}
	}
	return true
}

func validMQTTTopic(topic string, filter bool) bool {
	if topic == "" || len(topic) > 65535 || !utf8.ValidString(topic) || strings.ContainsRune(topic, '\x00') {
		return false
	}
	levels := strings.Split(topic, "/")
	for i, level := range levels {
		if strings.ContainsAny(level, "+#") && (!filter || (level != "+" && !(level == "#" && i == len(levels)-1))) {
			return false
		}
	}
	return true
}
