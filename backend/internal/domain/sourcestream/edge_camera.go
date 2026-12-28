package sourcestream

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"backend/internal/camera"
	"backend/internal/contextx"
	"backend/internal/repo"
	"github.com/google/uuid"
)

const (
	edgeCameraMode          = "camera-v1"
	EdgeSourceFramesPath    = "/api/node/v1/fleet/edge-source/frames"
	cameraUploadExtension   = "cameraUpload"
	edgeCameraUploadTimeout = 20 * time.Second
	edgeCameraMaxAge        = 10 * time.Second
)

// A local manager opts in to one bound Cloud workspace. The Source config
// revision protects the grant together with its endpoint and sampling policy.
func cameraPeer(d SourceDefinition) string {
	var grant struct {
		CenterID string `json:"centerId"`
	}
	decoder := json.NewDecoder(bytes.NewReader(d.Extensions[cameraUploadExtension]))
	decoder.DisallowUnknownFields()
	if d.Protocol != RTSP || d.Camera == nil || decoder.Decode(&grant) != nil || grant.CenterID == "" {
		return ""
	}
	return "center:" + grant.CenterID
}

func (s *Service) checkCameraUpload(ctx context.Context, d SourceDefinition) error {
	if _, present := d.Extensions[cameraUploadExtension]; !present {
		return nil
	}
	peer := cameraPeer(d)
	if peer == "" {
		return invalid("extensions.cameraUpload", "invalid")
	}
	subject, ok := contextx.SubjectFrom(ctx)
	if !ok || subject.UserID <= 0 || subject.AuthType != "session" || subject.FleetTask != nil || subject.MCPRestricted ||
		!contextx.HasResource(subject, "uns.source") || !contextx.HasResource(subject, "uns.source.manage") || s.edgeSourcePush == nil {
		return ErrForbidden
	}
	if _, err := s.edgeSourcePush.resolve(ctx, peer); err != nil {
		return ErrForbidden
	}
	return nil
}

func cameraSubscriber(subject contextx.Subject) bool {
	return subject.FleetTask != nil && subject.FleetTask.Scope == "runtime.execute" &&
		subject.FleetTask.GrantID != "" && !subject.MCPRestricted &&
		contextx.HasResource(subject, "uns.source") && contextx.HasResource(subject, "uns.read")
}

func (s *Service) cameraUploadAllowed(ctx context.Context, d SourceDefinition) bool {
	subject, ok := contextx.SubjectFrom(ctx)
	if !ok || !cameraSubscriber(subject) || s.edgeSourcePush == nil {
		return false
	}
	peer := cameraPeer(d)
	if peer == "" || subject.FleetTask.NodeID != peer {
		return false
	}
	_, err := s.edgeSourcePush.resolve(ctx, peer)
	return err == nil
}

func cameraMinInterval(options *CameraOptions) int {
	return max(5000, int(math.Ceil(1000/options.MaxFPS)))
}

func cameraUploadResource(options *CameraOptions, revision int64) edgeResource {
	return edgeResource{
		ResourceRef: CameraEventsResource, Name: "Camera frames", Modes: []string{"receive"},
		Permission: "uns.source", RequiredPermissions: []string{"uns.source", "uns.read"}, ConfigRevision: revision,
		InputSchema:  resourceObject(map[string]any{}),
		OutputSchema: resourceObject(map[string]any{"frameId": map[string]string{"type": "string"}, "captureMs": map[string]string{"type": "integer"}}),
		Metadata: map[string]any{"deliveryMode": edgeCameraMode, "minIntervalMs": cameraMinInterval(options),
			"maxWidth": options.MaxWidth, "jpegQuality": options.JPEGQuality},
	}
}

type cameraFrameCache interface {
	CachedCameraFrame(id, revision int64, ref string) (camera.Frame, error)
}

type cameraUpload struct {
	pending     chan cameraCandidate
	lastCapture int64
}

type cameraCandidate struct {
	ref, frameID        string
	captureMs, sequence int64
}

// Keep only an exact private cache reference. A disconnect clears the cache,
// so a queued frame can never be replaced by a different preview image.
func (sub *edgeSubscription) offerCameraFrame(ctx context.Context, input SourceInput) {
	data, _ := input.Data.(map[string]any)
	if input.ResourceRef != CameraEventsResource || data["kind"] != "frame" {
		return
	}
	frameID, _ := data["frameId"].(string)
	ref, _ := data["mediaRef"].(string)
	// The shared watch makes independent JSON copies of the metadata.
	var capture int64
	switch value := data["captureMs"].(type) {
	case int64:
		capture = value
	case float64:
		capture = int64(value)
	}
	sub.mu.Lock()
	defer sub.mu.Unlock()
	if ctx.Err() != nil || !time.Now().Before(sub.expires) || !time.Now().Before(sub.delivery.expires) {
		return
	}
	if capture <= 0 || uuid.Validate(ref) != nil || uuid.Validate(frameID) != nil {
		sub.dropped++
		return
	}
	if capture-sub.camera.lastCapture < int64(sub.request.SamplingIntervalMs) {
		return
	}
	sub.camera.lastCapture = capture
	sub.lastDataAt = capture
	sub.sequence++
	select {
	case <-sub.camera.pending:
		sub.dropped++
		edgePushDeliveryCount.Inc("camera_replaced")
	default:
	}
	sub.camera.pending <- cameraCandidate{ref, frameID, capture, sub.sequence}
}

func (s *Service) cameraBindingCurrent(ctx context.Context, row repo.Source, sub *edgeSubscription) bool {
	sub.mu.Lock()
	delivery := sub.delivery
	sub.mu.Unlock()
	if row.DesiredState != "enabled" || row.ConfigRevision != sub.request.ConfigRevision || row.Protocol != string(RTSP) {
		return false
	}
	endpoint, err := s.edgeSourcePush.resolve(ctx, delivery.peer)
	return err == nil && endpoint == delivery.endpoint
}

func (s *Service) sendCameraFrames(ctx context.Context, id int64, sub *edgeSubscription) {
	for {
		select {
		case <-ctx.Done():
			return
		case candidate := <-sub.camera.pending:
			result, pause := s.sendCameraFrame(ctx, id, sub, candidate)
			edgePushDeliveryCount.Inc(result)
			sub.mu.Lock()
			if result == "camera_accepted" {
				sub.err = ""
			} else {
				sub.dropped++
				sub.err = result
			}
			sub.mu.Unlock()
			switch result {
			case "camera_revoked", "camera_expired", "camera_binding_changed":
				sub.cancel()
				return
			}
			if pause > 0 {
				select {
				case <-ctx.Done():
					return
				case <-time.After(pause):
				}
			}
		}
	}
}

type cameraFrameMetadata struct {
	SourceID       string `json:"sourceId"`
	SubscriptionID string `json:"subscriptionId"`
	ConfigRevision int64  `json:"configRevision"`
	Epoch          string `json:"epoch"`
	Sequence       int64  `json:"sequence"`
	FrameID        string `json:"frameId"`
	CaptureMs      int64  `json:"captureMs"`
	SHA256         string `json:"sha256"`
}

func (s *Service) sendCameraFrame(ctx context.Context, id int64, sub *edgeSubscription, candidate cameraCandidate) (string, time.Duration) {
	sub.mu.Lock()
	delivery, expiry := sub.delivery, sub.expires
	sub.mu.Unlock()
	if delivery.expires.Before(expiry) {
		expiry = delivery.expires
	}
	if ctx.Err() != nil || !time.Now().Before(expiry) {
		return "camera_expired", 0
	}
	life, cancel := context.WithDeadline(ctx, expiry)
	defer cancel()
	stop := context.AfterFunc(s.edgeSourcePush.ctx, cancel)
	defer stop()
	current, err := repo.NewSourceStreamRepo(life).Source(life, id)
	if err != nil || !s.cameraBindingCurrent(life, current, sub) {
		return "camera_binding_changed", 0
	}
	frame, err := s.runtime.(cameraFrameCache).CachedCameraFrame(id, sub.request.ConfigRevision, candidate.ref)
	if err != nil || frame.CaptureMs != candidate.captureMs || time.Since(time.UnixMilli(frame.CaptureMs)) > edgeCameraMaxAge {
		return "camera_frame_expired", 0
	}
	if len(frame.JPEG) == 0 || len(frame.JPEG) > edgeSubscriptionMaxBytes {
		return "camera_frame_size", 0
	}
	sum := sha256.Sum256(frame.JPEG)
	metadata, err := json.Marshal(cameraFrameMetadata{SourceID: sub.request.ID, SubscriptionID: sub.request.SubscriptionID,
		ConfigRevision: sub.request.ConfigRevision, Epoch: sub.epoch, Sequence: candidate.sequence, FrameID: candidate.frameID,
		CaptureMs: frame.CaptureMs, SHA256: hex.EncodeToString(sum[:])})
	if err != nil {
		return "camera_metadata_invalid", 0
	}
	endpoint := strings.TrimSuffix(delivery.endpoint, EdgeSourceEventsPath) + EdgeSourceFramesPath
	req, err := http.NewRequestWithContext(life, http.MethodPost, endpoint, bytes.NewReader(frame.JPEG))
	if err != nil {
		return "camera_request_invalid", 0
	}
	req.Header.Set("Content-Type", "image/jpeg")
	req.Header.Set("Authorization", "Bearer "+delivery.token)
	req.Header.Set("X-Camera-Frame", base64.RawURLEncoding.EncodeToString(metadata))
	client, err := s.edgeSourcePush.httpClient(true)
	if err != nil {
		return "camera_tls_unavailable", 0
	}
	resp, err := client.Do(req)
	if err != nil {
		return "camera_upload_failed", 0
	}
	defer resp.Body.Close()
	// Neither errors nor receipts may enter logs or a retry queue.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	switch resp.StatusCode {
	case http.StatusOK:
		return "camera_accepted", 0
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusConflict:
		return "camera_revoked", 0
	case http.StatusTooManyRequests:
		seconds, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
		return "camera_throttled", time.Duration(min(120, max(5, seconds))) * time.Second
	default:
		return "camera_rejected", 0
	}
}
