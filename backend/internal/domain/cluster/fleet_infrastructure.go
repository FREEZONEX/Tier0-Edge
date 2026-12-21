package cluster

import (
	"context"
	"encoding/json"
	"strings"

	"backend/internal/domain/unsv2"
	"backend/internal/fleetprotocol"
)

// FleetInfrastructure exposes bounded host and runtime operations to the pinned
// Center identity. Each token is bound to one operation and resource. The local
// runtime adapter enforces ownership, redaction, and restart restrictions.
func (s *Service) FleetInfrastructure(ctx context.Context, scope, resource string, payload json.RawMessage) (any, error) {
	if strings.HasPrefix(scope, "infrastructure.runtime.") {
		var request fleetprotocol.RuntimeRequest
		if unsv2.Decode(payload, &request) != nil {
			return nil, ErrInvalid
		}
		bound := request.ResourceID
		switch request.Action {
		case "list":
			bound = "node"
		case "operation":
			bound = request.OperationID
		case "logs", "control":
		default:
			return nil, ErrInvalid
		}
		if bound == "" || resource != bound {
			return nil, ErrUnauthorized
		}
		if request.Action == "control" {
			access, err := s.FleetAccess()
			if err != nil {
				return nil, err
			}
			if !access.AllowControl {
				return nil, ErrFleetControlNotAllowed
			}
		}
		agent, ok := s.localAgent.(interface {
			Runtime(context.Context, fleetprotocol.RuntimeRequest) (json.RawMessage, error)
		})
		if !ok {
			return nil, ErrFleetAgentNotConfigured
		}
		return agent.Runtime(ctx, request)
	}
	var request fleetInfrastructureRequest
	if unsv2.Decode(payload, &request) != nil {
		return nil, ErrInvalid
	}
	operations := map[string]string{
		"infrastructure.snapshot": fleetInfrastructureOperationSnapshot,
		"infrastructure.detail":   fleetInfrastructureOperationDetail,
		"infrastructure.logs":     fleetInfrastructureOperationLogs,
		"infrastructure.restart":  fleetInfrastructureOperationRestart,
	}
	operation, ok := operations[scope]
	if !ok || request.Operation != operation {
		return nil, ErrUnauthorized
	}
	if operation == fleetInfrastructureOperationSnapshot {
		if resource != "node" || request.ContainerID != "" {
			return nil, ErrUnauthorized
		}
	} else if strings.TrimSpace(request.ContainerID) == "" || resource != request.ContainerID {
		return nil, ErrUnauthorized
	}
	return s.applyFleetInfrastructureRequest(ctx, request)
}
