package unsv2

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"backend/internal/contextx"
	"backend/internal/repo"

	"gorm.io/gorm"
)

// StreamReleaseStatusGet is a Fleet-native, read-only call. The original
// request identity is derived on Edge from the signed center and actor.
const StreamReleaseStatusGet = "streamReleaseStatusGet"

const RuntimeResultUnavailable = "RUNTIME_RESULT_UNAVAILABLE"
const RuntimeResultReconcile = "Confirm the original operation using its idempotency key before issuing another action"

func (s *Service) streamReleaseStatus(ctx context.Context, raw json.RawMessage) (any, error) {
	subject, found := contextx.SubjectFrom(ctx)
	op, _ := fleetNativeOperation(StreamReleaseStatusGet)
	if !found || subject.FleetTask == nil || subject.FleetTask.Scope != "runtime.execute" || !ResourceAllowed(ctx, op) {
		return nil, problem("FORBIDDEN", "Stream release status requires Fleet manage permission")
	}
	var req struct {
		ID             json.RawMessage `json:"id"`
		IdempotencyKey string          `json:"idempotencyKey"`
	}
	if err := Decode(raw, &req); err != nil {
		return nil, err
	}
	id, err := nativeID(map[string]json.RawMessage{"id": req.ID}, "id")
	if err != nil {
		return nil, err
	}
	if repo.StreamHidden(ctx, id) {
		return nil, problem("FORBIDDEN", "Stream access restricted")
	}
	identity, err := requestIdentity(ctx, req.IdempotencyKey)
	if err != nil {
		return nil, err
	}
	status, err := repo.NewSourceStreamRepo(ctx).StreamReleaseStatus(ctx, id, identity)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return map[string]string{"state": "unknown"}, nil
	}
	return runtimeOperationResult(status, err)
}

// Recover the normal response only while the original release still matches
// the current projection. This is a read of a prior write, including when the
// request context ran out of time just after the commit.
func (s *Service) recoverFleetRelease(ctx context.Context, fields map[string]json.RawMessage, identity, digest string, acceptPending bool) (any, bool) {
	subject, _ := contextx.SubjectFrom(ctx)
	if subject.FleetTask == nil || subject.FleetTask.Scope != "runtime.execute" ||
		require(ctx, "uns.stream.manage") != nil || s.sourceRuntime == nil {
		return nil, false
	}
	id, err := nativeID(fields, "id")
	if err != nil {
		return nil, false
	}
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	status, err := repo.NewSourceStreamRepo(readCtx).StreamReleaseStatus(readCtx, id, identity)
	if err != nil || status.Digest != digest {
		return nil, false
	}
	switch status.State {
	case "activated":
		if status.CurrentActiveVersion != status.VersionID || status.CurrentRevision != status.ActivatedRevision {
			return nil, false
		}
	case "pending":
		if !acceptPending {
			return nil, false
		}
	default:
		return nil, false
	}
	view, err := s.sourceRuntime.Stream(readCtx, id)
	if err != nil || int64Number(view["revision"]) != status.CurrentRevision ||
		int64Number(view["activeVersion"]) != status.CurrentActiveVersion || int64Number(view["pendingVersion"]) != status.PendingVersion {
		return nil, false
	}
	value, err := runtimeOperationResult(view, nil)
	return value, err == nil
}
