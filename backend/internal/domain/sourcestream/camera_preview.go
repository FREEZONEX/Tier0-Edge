package sourcestream

import (
	"context"
	"time"

	"backend/internal/camera"
	"backend/internal/contextx"
	"backend/internal/repo"
	"github.com/google/uuid"
)

// CameraFrame is a local operator action. A Stream binding only grants
// receipt of events, never access to the image or connection credentials.
func (s *Service) CameraFrame(ctx context.Context, id, revision int64, ref string) (camera.Frame, error) {
	var empty camera.Frame
	subject, ok := contextx.SubjectFrom(ctx)
	if !ok || subject.UserID <= 0 || subject.FleetTask != nil || subject.AuthType != "session" || subject.MCPRestricted ||
		!contextx.HasResource(subject, "uns.source.manage") || !contextx.HasResource(subject, "uns.source") {
		return empty, ErrForbidden
	}
	if id <= 0 || revision <= 0 || (ref != "" && (len(ref) != 36 || uuid.Validate(ref) != nil)) {
		return empty, repo.ErrInvalidArgument
	}
	host, ok := s.runtime.(interface {
		CameraFrame(context.Context, int64, RuntimeSource, Credential, string) (camera.Frame, error)
	})
	if !ok {
		return empty, ErrUnavailable
	}
	def, cred, current, err := s.connectionSnapshot(ctx, id, nil)
	if err != nil {
		return empty, err
	}
	if current.ConfigRevision != revision || def.Protocol != RTSP {
		return empty, repo.ErrConflict
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	frame, err := host.CameraFrame(context.WithValue(ctx, watchConfigRevisionKey{}, revision), id, def, cred, ref)
	if err != nil {
		return empty, err
	}
	// A preview can spend seconds waiting for a keyframe. Fence a concurrent
	// edit, credential change or disable before releasing the image.
	latest, err := repo.NewSourceStreamRepo(ctx).Source(ctx, id)
	if err != nil {
		return empty, err
	}
	if latest.ConfigRevision != revision || latest.DesiredState != "enabled" {
		return empty, repo.ErrConflict
	}
	return frame, nil
}
