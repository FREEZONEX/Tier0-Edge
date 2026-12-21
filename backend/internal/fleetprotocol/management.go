package fleetprotocol

import "encoding/json"

const (
	DefaultNetworkManagementPort = 9444
	ManagementGetPath            = "/api/node/v1/fleet/management/get"
	ManagementGetScope           = "management.get"
	ManagementRuntimePath        = "/api/node/v1/fleet/management/runtime"
	ManagementRuntimeListScope   = "management.runtime.list"
	ManagementRuntimeLogsScope   = "management.runtime.logs"
	ManagementHostDiskPath       = "/api/node/v1/fleet/management/host/disk"
	ManagementHostDiskScope      = "management.host.disk"
)

const MaxDiskSpaceBytes uint64 = 1<<53 - 1

// HostDiskSpace reports only the configured Agent data volume, without exposing
// its host path. Bytes stay within the exact integer range of JSON/JS clients.
type HostDiskSpace struct {
	TotalBytes     uint64 `json:"totalBytes"`
	AvailableBytes uint64 `json:"availableBytes"`
	CheckedAt      int64  `json:"checkedAt"`
}

type ManagementRequest struct {
	ResourceID string          `json:"resourceId"`
	Payload    json.RawMessage `json:"payload"`
}

// ManagementStatus contains only installation and management-plane diagnostics.
// A successful response proves Agent reachability, not business readiness.
type ManagementStatus struct {
	Edition         string                `json:"edition"`
	Deployment      string                `json:"deployment"`
	Platform        string                `json:"platform"`
	ProductVersion  string                `json:"productVersion"`
	ProductRevision uint32                `json:"productRevision"`
	CodeVersion     string                `json:"codeVersion"`
	AgentVersion    string                `json:"agentVersion"`
	Access          ManagementAccess      `json:"access"`
	Agent           ManagementAgentStatus `json:"agent"`
	Diagnostics     ManagementDiagnostics `json:"diagnostics"`
	CheckedAt       int64                 `json:"checkedAt"`
}

type ManagementAccess struct {
	AllowSSH bool `json:"allowSSH"`
}

type ManagementAgentStatus struct {
	State           string `json:"state"`
	ProtocolVersion string `json:"protocolVersion"`
}

type ManagementDiagnostics struct {
	SSHConsentState string `json:"sshConsentState"`
}
