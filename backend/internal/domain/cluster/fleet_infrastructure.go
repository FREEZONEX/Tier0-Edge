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
		if s.k3sRuntime != nil {
			result, err := fleetprotocol.ExecuteRuntime(ctx, s.k3sRuntime, request)
			return result, k3sRuntimeError(err)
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

func (s *Service) hasFleetInfrastructure(ctx context.Context, nodeID string) bool {
	if !s.CollaborationEnabled() {
		return false
	}
	node, err := s.fleetRepo.CollaborationNode(ctx, nodeID)
	return err == nil && node.RegistrationStatus == "registered"
}

func (s *Service) callFleetInfrastructure(ctx context.Context, nodeID string, request fleetInfrastructureRequest, result any) error {
	scopes := map[string]string{
		fleetInfrastructureOperationSnapshot: "infrastructure.snapshot",
		fleetInfrastructureOperationDetail:   "infrastructure.detail",
		fleetInfrastructureOperationLogs:     "infrastructure.logs",
		fleetInfrastructureOperationRestart:  "infrastructure.restart",
	}
	scope, ok := scopes[request.Operation]
	if !ok {
		return ErrInvalid
	}
	resource := request.ContainerID
	if request.Operation == fleetInfrastructureOperationSnapshot {
		resource = "node"
	}
	raw, err := s.CallFleetNode(ctx, nodeID, scope, resource, request)
	if err != nil {
		return err
	}
	var response fleetInfrastructureResponse
	if json.Unmarshal(raw, &response) != nil {
		return ErrInvalid
	}
	if !response.OK {
		return &FleetAgentResponseError{StatusCode: response.StatusCode, Code: response.ErrorCode}
	}
	return json.Unmarshal(response.Payload, result)
}

func (s *Service) fleetInfrastructureSnapshot(ctx context.Context, nodeID string) (*fleetInfrastructureSnapshotResult, error) {
	var result fleetInfrastructureSnapshotResult
	if err := s.callFleetInfrastructure(ctx, nodeID, fleetInfrastructureRequest{Operation: fleetInfrastructureOperationSnapshot}, &result); err != nil {
		return nil, err
	}
	// Cache the observed snapshot for explicit stale reads, without pretending that
	// the legacy MQTT Agent session was joined or that a probe is a heartbeat.
	if !result.Snapshot.Containers.Partial || result.Snapshot.Containers.RuntimeMode != "k3s" {
		if err := s.storeFleetInfrastructureSnapshot(ctx, nodeID, result.Snapshot); err != nil {
			return nil, err
		}
	}
	return &result, nil
}
