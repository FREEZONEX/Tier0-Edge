package cluster

import (
	"context"
	"encoding/json"

	"backend/internal/contextx"
	"backend/internal/domain/license"
	"backend/internal/domain/unsv2"
	"backend/internal/mcpaccess"
)

// CenterSourceCall only transports the existing bounded native read contracts.
// FleetRuntimeTarget signs the exact actor, permissions, operation and body.
func (s *Service) CenterSourceCall(ctx context.Context, nodeID, operation string, body any) (json.RawMessage, error) {
	if !license.Default().IsHost() || !s.CollaborationEnabled() {
		return nil, ErrUnauthorized
	}
	subject, ok := contextx.SubjectFrom(ctx)
	if !ok || !contextx.HasResource(subject, "cluster.edge.manage") || subject.MCPRestricted && !mcpaccess.Has(subject, "fleet.manage") {
		return nil, ErrUnauthorized
	}
	switch operation {
	case "sourceResourceCatalog", "sourceResourceRead", "sourceSubscriptionExchange":
	default:
		return nil, ErrInvalid
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, ErrInvalid
	}
	packet, err := unsv2.PrepareFleetRuntime(ctx, unsv2.FleetRuntimeRequest{NodeID: nodeID, Operation: operation, Data: raw})
	if err != nil {
		return nil, err
	}
	packet.ReadOnly = true
	return s.CallFleetNode(ctx, nodeID, "runtime.execute", unsv2.FleetRuntimeTarget(packet), packet)
}
