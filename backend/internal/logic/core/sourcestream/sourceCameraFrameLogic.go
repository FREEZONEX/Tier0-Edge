package sourcestream

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"backend/internal/camera"
	domain "backend/internal/domain/sourcestream"
	respx "backend/internal/httpx"
	"backend/internal/repo"
	"backend/internal/svc"
	"backend/internal/types"
)

func ServeSourceCameraFrame(w http.ResponseWriter, r *http.Request, service *svc.ServiceContext, req *types.SourceCameraFrameReq) error {
	w.Header().Set("Cache-Control", "private, no-store")
	if len(r.Header.Values("X-Fleet-Node-Id")) > 0 {
		return apiError(domain.ErrForbidden)
	}
	rev, err := strconv.ParseInt(req.ConfigRevision, 10, 64)
	if err != nil || rev <= 0 || strconv.FormatInt(rev, 10) != req.ConfigRevision {
		return apiError(repo.ErrInvalidArgument)
	}
	if service.App == nil || service.App.SourceStream == nil {
		return apiError(domain.ErrUnavailable)
	}
	frame, err := service.App.SourceStream.CameraFrame(r.Context(), req.SourceId, rev, req.MediaRef)
	switch {
	case errors.Is(err, camera.ErrUnavailable):
		return respx.NewHTTPError(http.StatusServiceUnavailable, "SourceStream.cameraDecoderMissing")
	case errors.Is(err, camera.ErrCodec):
		return respx.NewHTTPError(http.StatusBadGateway, "SourceStream.cameraCodecUnsupported")
	case errors.Is(err, camera.ErrAuthentication):
		return respx.NewHTTPError(http.StatusBadGateway, "SourceStream.credentialInvalid")
	case errors.Is(err, camera.ErrTimeout), errors.Is(err, context.DeadlineExceeded):
		return respx.NewHTTPError(http.StatusGatewayTimeout, "SourceStream.protocolFailed")
	case errors.Is(err, camera.ErrEndpoint), errors.Is(err, camera.ErrAccess), errors.Is(err, camera.ErrConnection), errors.Is(err, camera.ErrDecode):
		return respx.NewHTTPError(http.StatusBadGateway, "SourceStream.protocolFailed")
	case err != nil:
		return apiError(err)
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Capture-Ms", strconv.FormatInt(frame.CaptureMs, 10))
	_, _ = w.Write(frame.JPEG)
	return nil
}
