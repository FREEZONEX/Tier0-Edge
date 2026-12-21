package opcuaruntime

import (
	"encoding/json"

	"backend/internal/domain/sourcestream"
)

// Request is the body Backend sends for one operation. It mirrors the OPC UA
// request of sourceprotocol; the JSON field names are the contract.
type Request struct {
	watch                *watchLease                      // Local only. Populated from the optional discovery watch header.
	PollOnce             bool                             `json:"pollOnce,omitempty"`
	IncludeReadBatches   bool                             `json:"includeReadBatches,omitempty"`
	NamespaceURIs        map[string]string                `json:"namespaceUris,omitempty"`
	NamespaceIndexPinned bool                             `json:"namespaceIndexPinned,omitempty"`
	Method               string                           `json:"method,omitempty"`
	PointSchema          bool                             `json:"pointSchema,omitempty"`
	SelectionOnly        bool                             `json:"selectionOnly,omitempty"`
	ResourceRefs         []string                         `json:"resourceRefs,omitempty"`
	PointIdentity        bool                             `json:"pointIdentity,omitempty"`
	FreshSession         bool                             `json:"freshSession,omitempty"`
	Discovery            *sourcestream.OPCUADiscoveryRule `json:"discovery,omitempty"`
	SourceID             int64                            `json:"sourceId"`
	ConfigRevision       int64                            `json:"configRevision,omitempty"`
	Definition           sourcestream.SourceDefinition    `json:"definition"`
	Credential           sourcestream.Credential          `json:"credential"`
	Parent               string                           `json:"parent,omitempty"`
	ResourceRef          string                           `json:"resourceRef,omitempty"`
	Input                any                              `json:"input,omitempty"`
}

// watchEvent is one line of a watch stream. Data is assembled per acquisition
// mode, so it is already encoded JSON.
type watchEvent struct {
	ResourceRef string          `json:"resourceRef"`
	Data        json.RawMessage `json:"data"`
	ReceivedAt  int64           `json:"receivedAt"`
	EventID     string          `json:"eventId,omitempty"`
}
