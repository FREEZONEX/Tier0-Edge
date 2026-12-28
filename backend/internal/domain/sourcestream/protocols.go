package sourcestream

import (
	"backend/internal/kafkaread"
	"os"
	"runtime"
)

const Kafka Protocol = "kafka"

// Protocols returns code-owned configuration and credential contracts for this site.
func (s *Service) Protocols() map[string]any {
	mqttRoles := []ConnectionRole{ClientRole}
	var mqttBroker string
	if s == nil || !s.mqttServerDisabled {
		mqttRoles = append(mqttRoles, ServerRole)
		mqttBroker = PublicMQTTSourceBroker()
	}
	list := []map[string]any{
		{"id": OpenProtocol, "name": "Atlas Copco Open Protocol", "runtime": "go", "location": "local", "roles": []ConnectionRole{ClientRole}, "models": []AccessModel{}, "credentialKinds": []string{}, "document": SourceDefinition{Protocol: OpenProtocol, RuntimeLocation: "local", OpenProtocol: &OpenProtocolOptions{}}},
		{"id": FileRead, "name": "File reader", "runtime": "go", "location": "local", "roles": []ConnectionRole{ClientRole}, "models": []AccessModel{}, "credentialKinds": []string{"basic", "bearer", "custom"}, "credentialSchemes": map[string][]string{"http": {}, "https": {"basic", "bearer"}, "smb": {"basic"}, "sftp": {"basic", "custom"}}, "document": SourceDefinition{Protocol: FileRead, RuntimeLocation: "local", File: &FileSourceOptions{Resources: []FileSelection{}}}},
		{"id": EdgeSQL, "name": "Read-only SQL queries", "runtime": "go", "location": "local", "roles": []ConnectionRole{ClientRole}, "models": []AccessModel{}, "credentialKinds": []string{"basic"}, "document": SourceDefinition{Protocol: EdgeSQL, RuntimeLocation: "local", SQL: &SQLConnection{}}},
		{"id": HTTP, "name": "HTTP API", "runtime": "go", "location": "local", "roles": []ConnectionRole{ClientRole, ServerRole}, "models": []AccessModel{}, "credentialKinds": []string{"basic", "bearer", "custom", "http"}, "document": SourceDefinition{Protocol: HTTP, RuntimeLocation: "local", HTTP: &HTTPConnection{Authentication: "none"}}},
		{"id": OAuth, "name": "OAuth 2.0", "runtime": "go", "location": "local", "models": []AccessModel{}, "credentialKinds": []string{"oauth2"}, "document": SourceDefinition{Protocol: OAuth, RuntimeLocation: "local", HTTP: &HTTPConnection{OAuth: &OAuthConfig{ClientAuthentication: "client_secret_basic"}}}},
		{"id": MQTT, "name": "MQTT", "runtime": "go", "location": "local", "roles": mqttRoles, "models": []AccessModel{Publish, Subscribe, RequestReply}, "requestReplyRequiresCorrelation": true, "credentialKinds": []string{"basic", "custom"},
			"mutualTLS": map[string]any{"role": ClientRole, "scheme": "mqtts", "credentialKind": "custom", "requiredValueKeys": []string{"clientCertificatePem", "clientPrivateKeyPem", "caCertificatePem"}},
			"document":  SourceDefinition{Protocol: MQTT, RuntimeLocation: "local", MQTT: &MQTTOptions{QoS: 1, TopicFilters: []string{}}}},
		{"id": OPCDA, "name": "OPC DA", "runtime": "go", "location": "local", "roles": []ConnectionRole{ClientRole}, "models": []AccessModel{Publish, RequestReply}, "credentialKinds": []string{"basic"}, "document": SourceDefinition{Protocol: OPCDA, RuntimeLocation: "local", OPCDA: &OPCDAOptions{PollIntervalMs: 1000, ItemIDs: []string{}}}},
		{"id": OPCUA, "name": "OPC UA", "runtime": "go", "location": "local", "roles": []ConnectionRole{ClientRole, ServerRole}, "models": []AccessModel{Publish, Subscribe, RequestReply}, "credentialKinds": []string{"basic"}, "serverSecurityModes": []string{"None", "SignAndEncrypt"}, "serverDataTypes": []string{"Double", "Int32", "Boolean", "String"}, "document": SourceDefinition{Protocol: OPCUA, RuntimeLocation: "local", OPCUA: &OPCUAOptions{SecurityMode: "None", SecurityPolicy: "None", SamplingIntervalMs: 1000, NodeIDs: []string{}}}},
		{"id": RTSP, "name": "RTSP Camera", "runtime": "go", "location": "local", "roles": []ConnectionRole{ClientRole}, "models": []AccessModel{Publish}, "credentialKinds": []string{"basic"},
			"document": SourceDefinition{Protocol: RTSP, Role: ClientRole, RuntimeLocation: "local", Camera: &CameraOptions{MaxFPS: 0.2, MaxWidth: 640, JPEGQuality: 80, Sampling: CameraSampling{Mode: "fixed"}}}},
		{"id": TCP, "name": "TCP", "runtime": "go", "location": "local", "roles": []ConnectionRole{ClientRole, ServerRole}, "models": []AccessModel{Publish}, "credentialKinds": []string{}, "document": SourceDefinition{Protocol: TCP, RuntimeLocation: "local", TCP: &TCPOptions{Framing: "chunk", MaxFrameBytes: 65536}}},
		{"id": ModbusTCP, "name": "Modbus TCP", "runtime": "go", "location": "local", "models": []AccessModel{Publish, Subscribe, RequestReply}, "credentialKinds": []string{}, "document": SourceDefinition{Protocol: ModbusTCP, RuntimeLocation: "local", Modbus: &ModbusOptions{UnitID: 1, PollIntervalMs: 1000, Ranges: []ModbusRange{}}}},
		{"id": S7, "name": "Siemens S7", "runtime": "go", "location": "local", "roles": []ConnectionRole{ClientRole}, "models": []AccessModel{Publish, Subscribe, RequestReply}, "credentialKinds": []string{}, "document": SourceDefinition{Protocol: S7, RuntimeLocation: "local", S7: &S7Options{Rack: 0, Slot: 1, PollIntervalMs: 1000, Points: []S7Point{}}}},
		{"id": KNXnet, "name": "KNXnet/IP", "runtime": "go", "location": "local", "roles": []ConnectionRole{ClientRole}, "models": []AccessModel{Publish, Subscribe, RequestReply}, "credentialKinds": []string{}, "document": SourceDefinition{Protocol: KNXnet, RuntimeLocation: "local", KNX: &KNXOptions{PollIntervalMs: 1000, Points: []KNXPoint{}}}},
		{"id": SNMP, "name": "SNMPv3", "runtime": "go", "location": "local", "roles": []ConnectionRole{ClientRole}, "models": []AccessModel{Publish, Subscribe, RequestReply}, "credentialKinds": []string{"custom"}, "document": SourceDefinition{Protocol: SNMP, RuntimeLocation: "local", SNMP: &SNMPOptions{AuthProtocol: "sha256", PollIntervalMs: 1000, Points: []SNMPPoint{}}}},
		{"id": BACnet, "name": "BACnet/IP", "runtime": "go", "location": "local", "roles": []ConnectionRole{ClientRole}, "models": []AccessModel{Publish, Subscribe, RequestReply}, "credentialKinds": []string{}, "document": SourceDefinition{Protocol: BACnet, RuntimeLocation: "local", BACnet: &BACnetOptions{PollIntervalMs: 1000, Points: []BACnetPoint{}}}},
	}
	if supportsHIDInput() {
		list = append(list, map[string]any{"id": USBHID, "name": "USB HID text input", "runtime": "native-hid", "location": "local", "roles": []ConnectionRole{ClientRole}, "models": []AccessModel{Publish}, "credentialKinds": []string{}, "document": SourceDefinition{Protocol: USBHID, RuntimeLocation: "local"}})
	}
	list = append(list, industrialReadCatalog()...)
	list = append(list, map[string]any{"id": Kafka, "name": "Apache Kafka", "roles": []ConnectionRole{ClientRole}, "runtime": "go", "location": "local", "models": []AccessModel{Publish, Subscribe}, "optionsSchema": kafkaread.Schema(), "credentialKinds": []string{}, "document": SourceDefinition{Protocol: Kafka, Role: ClientRole, RuntimeLocation: "local", Kafka: &kafkaread.Options{Partitions: []kafkaread.Partition{{Topic: "events", Partition: 0}}}}})
	return map[string]any{"ingress": map[string]any{"http": HTTPIngressSettings(), "mqttBroker": mqttBroker}, "list": list, "sourceTypes": VendorProfiles(), "schemaRevision": 3, "externalRuntimeSupported": false}
}

func supportsHIDInput() bool {
	if runtime.GOOS == "linux" {
		dir, err := os.Stat("/dev/input")
		return err == nil && dir.IsDir()
	}
	return runtime.GOOS == "windows" || runtime.GOOS == "darwin"
}
