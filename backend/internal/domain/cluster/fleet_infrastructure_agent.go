package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"backend/internal/fleetprotocol"
)

const (
	fleetInfrastructureOperationSnapshot = "snapshot"
	fleetInfrastructureOperationDetail   = "container.detail"
	fleetInfrastructureOperationLogs     = "container.logs"
	fleetInfrastructureOperationRestart  = "container.restart"
)

type fleetInfrastructureRequest struct {
	Operation   string                             `json:"operation"`
	ContainerID string                             `json:"containerID,omitempty"`
	OperationID string                             `json:"operationID,omitempty"`
	Logs        fleetprotocol.ContainerLogsRequest `json:"logs,omitempty"`
}

type fleetInfrastructureResponse struct {
	OK         bool            `json:"ok"`
	Payload    json.RawMessage `json:"payload,omitempty"`
	ErrorCode  string          `json:"errorCode,omitempty"`
	StatusCode int             `json:"statusCode,omitempty"`
}

type fleetInfrastructureSnapshotResult struct {
	Snapshot fleetprotocol.SnapshotPayload `json:"snapshot"`
	Agent    fleetprotocol.AgentStatus     `json:"agent"`
}

// applyFleetInfrastructureRequest dispatches fixed Fleet HTTPS operations to
// the local host Agent and container or workload provider.
func (s *Service) applyFleetInfrastructureRequest(ctx context.Context, request fleetInfrastructureRequest) (fleetInfrastructureResponse, error) {
	var result any
	var err error
	switch strings.TrimSpace(request.Operation) {
	case fleetInfrastructureOperationSnapshot:
		result, err = s.currentFleetInfrastructureSnapshot(ctx)
	case fleetInfrastructureOperationDetail:
		result, err = s.CurrentContainer(ctx, request.ContainerID)
	case fleetInfrastructureOperationLogs:
		result, err = s.CurrentContainerLogs(ctx, CurrentContainerLogsCommand{
			ContainerID: request.ContainerID,
			Tail:        request.Logs.Tail, Since: request.Logs.Since,
			Timestamps: request.Logs.Timestamps, LimitBytes: request.Logs.LimitBytes,
		})
	case fleetInfrastructureOperationRestart:
		result, err = s.RestartCurrentContainer(ctx, CurrentContainerRestartCommand{
			ContainerID: request.ContainerID,
			RequestID:   request.OperationID,
		})
	default:
		err = ErrInvalid
	}
	if err != nil {
		return fleetInfrastructureFailure(err), nil
	}
	payload, err := json.Marshal(result)
	if err != nil {
		return fleetInfrastructureResponse{}, err
	}
	return fleetInfrastructureResponse{OK: true, Payload: payload}, nil
}

func (s *Service) currentFleetInfrastructureSnapshot(ctx context.Context) (*fleetInfrastructureSnapshotResult, error) {
	if s.localAgent == nil {
		return nil, ErrFleetAgentNotConfigured
	}
	status := &fleetprotocol.AgentStatus{}
	if s.localAgent != nil {
		agent, err := s.localAgent.Status(ctx)
		if err != nil {
			return nil, err
		}
		if agent != nil {
			status = agent
		}
	}
	containers, err := s.CurrentContainers(ctx)
	if err != nil {
		return nil, err
	}
	observedAt := containers.ObservedAt
	if observedAt <= 0 {
		observedAt = time.Now().UTC().UnixMilli()
	}
	snapshotID := strings.TrimSpace(containers.SnapshotID)
	if snapshotID == "" {
		snapshotID = "fleet-https-" + time.Now().UTC().Format("20060102150405.000000000")
		containers.SnapshotID = snapshotID
	}
	snapshot := fleetprotocol.SnapshotPayload{
		ConnectionID: "fleet-https",
		SessionID:    "fleet-https",
		SnapshotID:   snapshotID,
		ObservedAt:   observedAt,
		Host:         status.Host,
		Containers:   *containers,
	}
	return &fleetInfrastructureSnapshotResult{Snapshot: snapshot, Agent: *status}, nil
}

func fleetInfrastructureFailure(err error) fleetInfrastructureResponse {
	statusCode := http.StatusBadGateway
	code := "FLEET_AGENT_COMMAND_FAILED"
	switch {
	case errors.Is(err, ErrInvalid):
		statusCode, code = http.StatusBadRequest, "INVALID_REQUEST"
	case errors.Is(err, ErrFleetAgentNotConfigured):
		statusCode, code = http.StatusServiceUnavailable, ErrFleetAgentNotConfigured.Error()
	case errors.Is(err, ErrFleetAgentUnavailable):
		statusCode, code = http.StatusServiceUnavailable, ErrFleetAgentUnavailable.Error()
	}
	var responseErr *FleetAgentResponseError
	if errors.As(err, &responseErr) {
		statusCode = responseErr.StatusCode
		code = strings.TrimSpace(responseErr.Code)
	}
	return fleetInfrastructureResponse{ErrorCode: code, StatusCode: statusCode}
}
