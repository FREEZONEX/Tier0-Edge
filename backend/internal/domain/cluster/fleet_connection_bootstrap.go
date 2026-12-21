package cluster

import (
	"backend/internal/fleetlink"
)

// This is a node protocol, not public CRUD. Both token possession and the
// installation's signed proof are required; neither becomes an IAM subject.
type FleetConnectionBootstrapRequest = fleetlink.BootstrapRequest
type fleetCenterRegistration struct {
	Channels             fleetlink.Plan `json:"channels,omitzero"`
	ManagementTransport  string         `json:"managementTransport,omitempty"`
	Challenge            string         `json:"challenge,omitempty"`
	CenterType           string         `json:"centerType,omitempty"`
	NetworkMode          string         `json:"networkMode,omitempty"`
	CenterID             string         `json:"centerId"`
	CenterPublicKey      string         `json:"centerPublicKey"`
	CenterURL            string         `json:"centerUrl,omitempty"`
	BusinessEndpoint     string         `json:"businessEndpoint,omitempty"`
	CenterTLSFingerprint string         `json:"centerTlsFingerprint,omitempty"`
	LocalEnrollmentPin   string         `json:"localEnrollmentPin,omitempty"`
	NodeID               string         `json:"nodeId"`
	KeyID                string         `json:"keyId"`
	RegisteredAt         int64          `json:"registeredAt"`
	LoginServer          string         `json:"loginServer,omitempty"`
	NetworkAuthKey       string         `json:"networkAuthKey,omitempty"`
}
