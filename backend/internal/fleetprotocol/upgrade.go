package fleetprotocol

const ManagementUpgradePrefix = "/api/node/v1/fleet/management/upgrade/"

type UpgradeVersion struct {
	Version  string `json:"version"`
	Revision uint32 `json:"revision"`
	Digest   string `json:"digest,omitempty"`
}

type UpgradeCheck struct {
	Current         UpgradeVersion    `json:"current"`
	Target          *UpgradeVersion   `json:"target,omitempty"`
	Eligible        bool              `json:"eligible"`
	Reason          string            `json:"reason,omitempty"`
	ActiveOperation *UpgradeOperation `json:"activeOperation,omitempty"`
}

type UpgradeStartRequest struct {
	OperationID    string `json:"operationId"`
	TargetVersion  string `json:"targetVersion"`
	TargetRevision uint32 `json:"targetRevision"`
	TargetDigest   string `json:"targetDigest"`
}

type UpgradeStatusRequest struct {
	OperationID string `json:"operationId"`
}

type UpgradeDownloadProgress struct {
	BytesDownloaded int64  `json:"bytesDownloaded"`
	TotalBytes      int64  `json:"totalBytes"`
	BytesPerSecond  *int64 `json:"bytesPerSecond,omitempty"`
}

type UpgradeOperation struct {
	OperationID     string                   `json:"operationId"`
	State           string                   `json:"state"`
	Phase           string                   `json:"phase,omitempty"`
	ErrorCode       string                   `json:"errorCode,omitempty"`
	Current         *UpgradeVersion          `json:"current,omitempty"`
	Target          *UpgradeVersion          `json:"target,omitempty"`
	ObservedVersion *UpgradeVersion          `json:"observedVersion,omitempty"`
	Download        *UpgradeDownloadProgress `json:"download,omitempty"`
	UpdatedAt       int64                    `json:"updatedAt"`
}

// LocalUpgrade binds a supervisor result to the enrollment that authorized
// the request. Only the operation is sent on that enrollment's secure link.
type LocalUpgrade struct {
	CenterID       string           `json:"centerId"`
	NodeID         string           `json:"nodeId"`
	InstallationID string           `json:"installationId"`
	RegisteredAt   int64            `json:"registeredAt"`
	Operation      UpgradeOperation `json:"operation"`
}
