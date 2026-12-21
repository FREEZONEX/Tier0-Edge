package sourceprotocol

import (
	"context"
	"errors"

	"backend/internal/domain/sourcestream"
	"backend/internal/industrialread/profi"
)

// One snapshot is shared across every field of a port or inspection result.
type sensorHandler struct{ industrialHandler }

func (h sensorHandler) Probe(ctx context.Context, r wireRequest) error {
	src, addr, err := h.connect(ctx, r)
	if err == nil {
		_, err = src.SensorSnapshot(ctx, addr, nil)
	}
	if errors.Is(err, profi.ErrUnavailable) {
		return industrialProbeError("SOURCE_MONITOR_UNAVAILABLE", err)
	}
	if err != nil && h.protocol.PassiveMonitor() {
		return industrialProbeError("SOURCE_MONITOR_FRAME", err)
	}
	if err != nil {
		return industrialProbeError("SOURCE_POINT_READ_FAILED", err)
	}
	return nil
}

func (h sensorHandler) Discover(ctx context.Context, r wireRequest) ([]sourcestream.NativeResource, error) {
	if r.Definition.WatchIndustrial == nil {
		return h.industrialHandler.Discover(ctx, r)
	}
	return h.watchResources(r)
}

func (h sensorHandler) poll(ctx context.Context, r wireRequest, _ []sourcestream.NativeResource) (map[string]any, error) {
	if r.Definition.WatchIndustrial == nil {
		return nil, ErrProtocol
	}
	src, addr, err := h.connect(ctx, r)
	if err != nil {
		return nil, err
	}
	return src.SensorSnapshot(ctx, addr, r.Definition.WatchIndustrial)
}
