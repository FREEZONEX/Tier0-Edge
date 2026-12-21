package cluster

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"backend/internal/fleetprotocol"
	"backend/internal/infra/k3sruntime"
)

// BindK3sRuntime connects the in-cluster provider before the Backend serves Fleet requests.
func (s *Service) BindK3sRuntime(provider *k3sruntime.Provider) {
	s.k3sRuntime = provider
}

func (s *Service) ManagedRuntimeAvailable() bool {
	return s.k3sRuntime == nil || s.k3sRuntime.Configured()
}

func (s *Service) currentK3sContainers(ctx context.Context) *fleetprotocol.ContainerSnapshot {
	snapshot, err := s.k3sRuntime.Containers(ctx)
	if err == nil {
		return &snapshot
	}
	code := fleetprotocol.ErrorCodeK3sRuntimeUnavailable
	if errors.Is(err, k3sruntime.ErrUnsupported) {
		code = fleetprotocol.ErrorCodeK3sRuntimeUnsupported
	}
	return &fleetprotocol.ContainerSnapshot{
		RuntimeMode: "k3s", ObservedAt: time.Now().UnixMilli(), Partial: true,
		Containers: []fleetprotocol.Summary{},
		Errors:     []fleetprotocol.CollectionError{{Code: code}},
	}
}

func (s *Service) currentK3sContainerLogs(ctx context.Context, cmd CurrentContainerLogsCommand) (*fleetprotocol.ContainerLogsResult, error) {
	logs, err := s.k3sRuntime.Logs(ctx, fleetprotocol.RuntimeRequest{
		Action: "logs", ResourceID: strings.TrimSpace(cmd.ContainerID),
		Tail: cmd.Tail, Since: cmd.Since, Timestamps: cmd.Timestamps, LimitBytes: cmd.LimitBytes,
	})
	if err != nil {
		return nil, k3sRuntimeError(err)
	}
	lineCount := strings.Count(logs.Text, "\n")
	if logs.Text != "" && !strings.HasSuffix(logs.Text, "\n") {
		lineCount++
	}
	return &fleetprotocol.ContainerLogsResult{
		ContainerID: logs.ResourceID, Logs: logs.Text, Bytes: len(logs.Text),
		LineCount: lineCount, Truncated: logs.Truncated, ObservedAt: time.Now().UnixMilli(),
	}, nil
}

func (s *Service) restartK3sContainer(ctx context.Context, id, operationID string) (*fleetprotocol.ContainerRestartResult, error) {
	op, err := s.k3sRuntime.Control(ctx, fleetprotocol.RuntimeRequest{Action: "control", ResourceID: id, OperationID: operationID, Verb: "restart"})
	if err != nil {
		return nil, k3sRuntimeError(err)
	}
	startedAt := op.UpdatedAt
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for op.State == "pending" {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
		op, err = s.k3sRuntime.Operation(ctx, operationID)
		if err != nil {
			return nil, k3sRuntimeError(err)
		}
	}
	if op.State != "succeeded" {
		return nil, k3sRuntimeFailure(op.Error)
	}
	detail, err := s.k3sRuntime.Container(ctx, id)
	if err != nil {
		return nil, k3sRuntimeError(err)
	}
	return &fleetprotocol.ContainerRestartResult{
		OperationID: operationID, ContainerID: id, Status: op.State,
		StartedAt: startedAt, FinishedAt: op.UpdatedAt, Container: detail.Summary,
	}, nil
}

func k3sRuntimeError(err error) error {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return k3sRuntimeFailure(err.Error())
}

func k3sRuntimeFailure(code string) *FleetAgentResponseError {
	status := http.StatusServiceUnavailable
	switch code {
	case k3sruntime.ErrUnsupported.Error():
		status = http.StatusNotImplemented
	case fleetprotocol.ErrRuntimeRequest.Error():
		status = http.StatusBadRequest
	case k3sruntime.ErrNotFound.Error(), k3sruntime.ErrLogsUnavailable.Error():
		status = http.StatusNotFound
	case k3sruntime.ErrForbidden.Error():
		status = http.StatusForbidden
	case k3sruntime.ErrConflict.Error():
		status = http.StatusConflict
	case k3sruntime.ErrOperationTimeout.Error():
		status = http.StatusGatewayTimeout
	default:
		code = fleetprotocol.ErrorCodeK3sRuntimeUnavailable
	}
	return &FleetAgentResponseError{StatusCode: status, Code: code}
}
