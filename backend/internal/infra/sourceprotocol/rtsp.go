package sourceprotocol

import (
	"context"
	"errors"
	"math"
	"sync"
	"time"

	"backend/internal/camera"
	"backend/internal/domain/asset"
	"backend/internal/domain/sourcehealth"
	"backend/internal/domain/sourcestream"
	"backend/internal/repo"

	"github.com/google/uuid"
)

const maxCameraFrameAge = 10 * time.Second

// sharedSourceWatch fans out only the metadata. The driver owns one decoder
// and one private, revision-scoped frame cache for all local subscribers.
type RTSPDriver struct {
	mu     sync.Mutex
	active map[int64]*cameraSession
	stream func(context.Context, camera.Config, func(camera.Frame) error) error
	closed bool
}
type cameraSession struct {
	revision int64
	cancel   context.CancelFunc
	canceled <-chan struct{} // invalidate readers immediately, even during a pending delivery
	done     chan struct{}   // only release ownership once the decoder has exited
	ready    chan struct{}   // shared by previews awaiting the next frame
	preview  bool
	revoked  bool // explicit ReleaseSource, distinct from the last subscriber leaving
	frames   asset.CameraFrames
}

func (s *cameraSession) stopped() bool {
	select {
	case <-s.canceled:
		return true
	default:
		return false
	}
}

// The caller holds the driver lock. A waiter can still hold a session
// pointer after it has been canceled and removed from the active map.
func (s *cameraSession) frame(ref string) (camera.Frame, bool) {
	if s.stopped() {
		return camera.Frame{}, false
	}
	return s.frames.Get(ref, time.Now())
}

func NewRTSPDriver() *RTSPDriver {
	return &RTSPDriver{active: make(map[int64]*cameraSession), stream: camera.Stream}
}

func cameraConfig(def sourcestream.RuntimeSource, cred sourcestream.Credential) camera.Config {
	return camera.Config{Endpoint: def.Endpoint, Username: cred.Username, Password: cred.Secret,
		MaxWidth: def.Camera.MaxWidth, JPEGQuality: def.Camera.JPEGQuality, MaxFPS: def.Camera.MaxFPS}
}

func (d *RTSPDriver) Probe(ctx context.Context, id int64, def sourcestream.RuntimeSource, cred sourcestream.Credential) error {
	if !camera.Available() {
		return sourcehealth.Fail("runtime", "SOURCE_CAMERA_DECODER_MISSING", "The FFmpeg camera decoder is unavailable", camera.ErrUnavailable)
	}
	if def.Camera == nil {
		return ErrProtocol
	}
	err := camera.Probe(ctx, cameraConfig(def, cred))
	switch {
	case errors.Is(err, camera.ErrAuthentication):
		return sourcehealth.Fail("authentication", "SOURCE_AUTH_FAILED", "Camera credentials were rejected", err)
	case errors.Is(err, camera.ErrCodec):
		return sourcehealth.Fail("protocol", "SOURCE_CAMERA_CODEC_UNSUPPORTED", "Camera requires an H.264 or H.265 track", err)
	}
	return err
}

func (*RTSPDriver) Discover(_ context.Context, _ int64, _ sourcestream.RuntimeSource, _ sourcestream.Credential, parent string) ([]sourcestream.NativeResource, error) {
	if parent != "" {
		return []sourcestream.NativeResource{}, nil
	}
	return []sourcestream.NativeResource{{ID: sourcestream.CameraEventsResource, Name: "Camera events", Models: []sourcestream.AccessModel{sourcestream.Publish}}}, nil
}

func (*RTSPDriver) Invoke(context.Context, int64, sourcestream.RuntimeSource, sourcestream.Credential, string, any) (any, error) {
	return nil, sourcestream.ErrForbidden
}

func (d *RTSPDriver) ReleaseSource(id int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if session := d.active[id]; session != nil {
		session.revoked = true
		session.cancel()
	}
}
func (d *RTSPDriver) Close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.closed = true
	for _, session := range d.active {
		session.cancel()
	}
}

// A short preview and a subscription must never start two decoders. Wait for
// the previous owner to finish closing its network socket and media process.
func (d *RTSPDriver) acquire(ctx context.Context, id int64, preview bool) (context.Context, *cameraSession, func(), error) {
	for {
		d.mu.Lock()
		if d.closed || ctx.Err() != nil || (d.active[id] == nil && len(d.active) >= sourcePoolLimit) {
			d.mu.Unlock()
			return nil, nil, nil, sourcestream.ErrUnavailable
		}
		if old := d.active[id]; old != nil {
			samePreview := preview && old.revision == connectionConfigRevision(ctx)
			if samePreview && old.revoked {
				d.mu.Unlock()
				return nil, nil, nil, camera.ErrConnection
			}
			if samePreview && !old.preview && !old.stopped() {
				d.mu.Unlock()
				return ctx, old, nil, nil
			}
			d.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, nil, nil, ctx.Err()
			case <-old.done:
				// ReleaseSource may have revoked the session during cleanup.
				if samePreview && old.revoked {
					return nil, nil, nil, camera.ErrConnection
				}
				continue
			}
		}
		life, cancel := context.WithCancel(ctx)
		session := &cameraSession{
			revision: connectionConfigRevision(ctx), preview: preview,
			cancel: cancel, canceled: life.Done(), done: make(chan struct{}),
		}
		d.active[id] = session
		d.mu.Unlock()
		return life, session, func() {
			cancel()
			d.mu.Lock()
			delete(d.active, id)
			session.frames = asset.CameraFrames{}
			close(session.done)
			d.mu.Unlock()
		}, nil
	}
}

// CachedCameraFrame never opens a stream or substitutes the latest frame.
// The caller must authorize both the consumer and the pinned Source revision.
func (r *Runtime) CachedCameraFrame(id, revision int64, ref string) (camera.Frame, error) {
	d, ok := r.drivers[sourcestream.RTSP].(*RTSPDriver)
	if !ok || ref == "" || revision <= 0 {
		return camera.Frame{}, repo.ErrNotFound
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if session := d.active[id]; session != nil && session.revision == revision {
		if frame, ok := session.frame(ref); ok {
			return frame, nil
		}
	}
	return camera.Frame{}, repo.ErrNotFound
}

func (r *Runtime) CameraFrame(ctx context.Context, id int64, def sourcestream.RuntimeSource, cred sourcestream.Credential, ref string) (camera.Frame, error) {
	var frame camera.Frame
	d, ok := r.drivers[sourcestream.RTSP].(*RTSPDriver)
	if !ok || def.Protocol != sourcestream.RTSP || def.Camera == nil {
		return frame, sourcestream.ErrUnavailable
	}
	if ref != "" {
		return r.CachedCameraFrame(id, connectionConfigRevision(ctx), ref)
	}
	life, session, release, err := d.acquire(ctx, id, true)
	if err != nil {
		return frame, err
	}
	if release == nil {
		// Reuse an existing watch, including while its first keyframe is pending.
		for {
			d.mu.Lock()
			frame, ok = session.frame("")
			if !ok && session.ready == nil {
				session.ready = make(chan struct{})
			}
			ready := session.ready
			d.mu.Unlock()
			if ok {
				return frame, nil
			}
			select {
			case <-ctx.Done():
				return frame, ctx.Err()
			case <-session.canceled:
				return frame, camera.ErrConnection
			case <-ready:
			}
		}
	}
	defer release()
	stop := errors.New("preview complete")
	err = d.stream(life, cameraConfig(def, cred), func(f camera.Frame) error {
		frame = f
		return stop
	})
	if errors.Is(err, stop) && life.Err() == nil {
		return frame, nil
	}
	if life.Err() != nil {
		return camera.Frame{}, life.Err()
	}
	if err == nil {
		err = camera.ErrDecode
	}
	return camera.Frame{}, err
}

func (d *RTSPDriver) Watch(ctx context.Context, id int64, def sourcestream.RuntimeSource, cred sourcestream.Credential, emit func(Input) error) error {
	if def.Camera == nil || def.Camera.MaxFPS <= 0 || emit == nil || connectionConfigRevision(ctx) <= 0 {
		return ErrProtocol
	}
	ctx, session, release, err := d.acquire(ctx, id, false)
	if err != nil {
		return err
	}
	defer release()
	cfg := cameraConfig(def, cred)
	interval := time.Duration(math.Ceil(float64(time.Second) / cfg.MaxFPS))
	var last time.Time
	disconnected := false
	backoff := time.Second
	status := func(state string) error {
		return emit(Input{ResourceRef: sourcestream.CameraEventsResource, ReceivedAt: time.Now().UnixMilli(),
			Data: map[string]any{"kind": "status", "state": state}})
	}
	for ctx.Err() == nil {
		ready := false
		streamErr, deliveryErr := d.readFrames(ctx, cfg, func(frame camera.Frame) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if time.Since(time.UnixMilli(frame.CaptureMs)) > maxCameraFrameAge {
				return nil
			}
			if !ready {
				ready = true
				sourcestream.ReportWatchReady(ctx, true)
				backoff = time.Second
				if disconnected {
					if err := status("recovered"); err != nil {
						return err
					}
					disconnected = false
				}
			}
			now := time.Now()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if now.Sub(time.UnixMilli(frame.CaptureMs)) > maxCameraFrameAge {
				return nil
			}
			d.mu.Lock()
			ref, err := session.frames.Put(frame, now)
			if err == nil && session.ready != nil {
				close(session.ready)
				session.ready = nil
			}
			d.mu.Unlock()
			if err != nil {
				return err
			}
			reason := "fixed"
			if last.IsZero() {
				reason = "first"
			}
			last = now
			return emit(Input{ResourceRef: sourcestream.CameraEventsResource, ReceivedAt: now.UnixMilli(),
				Data: map[string]any{"kind": "frame", "frameId": uuid.NewString(), "captureMs": frame.CaptureMs,
					"mediaRef": ref, "width": frame.Width, "height": frame.Height, "bytes": len(frame.JPEG), "reason": reason}})
		}, &last, interval)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if deliveryErr != nil {
			return deliveryErr
		}
		sourcestream.ReportWatchReady(ctx, false)
		d.mu.Lock()
		session.frames = asset.CameraFrames{}
		d.mu.Unlock()
		if !disconnected {
			if err := status("disconnected"); err != nil {
				return err
			}
			disconnected = true
		}
		if errors.Is(streamErr, camera.ErrUnavailable) || errors.Is(streamErr, camera.ErrAccess) ||
			errors.Is(streamErr, camera.ErrAuthentication) || errors.Is(streamErr, camera.ErrCodec) {
			return streamErr
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		backoff = min(30*time.Second, backoff*2)
	}
	return ctx.Err()
}

// Keep draining the decoder while an event is being accepted. At most one
// newer candidate survives a slow consumer; reconnects discard the old queue.
func (d *RTSPDriver) readFrames(ctx context.Context, cfg camera.Config, deliver func(camera.Frame) error, last *time.Time, interval time.Duration) (error, error) {
	life, cancel := context.WithCancel(ctx)
	latest := make(chan camera.Frame, 1)
	done := make(chan struct{})
	var streamErr error
	go func() {
		defer close(done)
		streamErr = d.stream(life, cfg, func(frame camera.Frame) error {
			select {
			case <-latest:
			default:
			}
			latest <- frame
			return life.Err()
		})
	}()
	defer func() { cancel(); <-done }()
	for {
		if wait := time.Until(last.Add(interval)); wait > 0 {
			select {
			case <-done:
				return streamErr, nil
			case <-life.Done():
				return life.Err(), nil
			case <-time.After(wait):
			}
		}
		select {
		case <-life.Done():
			return life.Err(), nil
		case <-done:
			return streamErr, nil
		case frame := <-latest:
			select {
			case <-done:
				return streamErr, nil
			default:
			}
			if err := deliver(frame); err != nil {
				return nil, err
			}
		}
	}
}
