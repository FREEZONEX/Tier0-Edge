package sourcestream

// 验证相机只能由本机管理员授权给已绑定中心，短租约仅通过专用 HTTPS 路由发送指定帧。
// 测试使用独立 PostgreSQL、内存帧和本机 TLS 接收端，不访问外部设备或模型。
import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"backend/internal/camera"
	"backend/internal/contextx"
	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type cameraWatch struct {
	ctx  context.Context
	emit func(SourceInput) error
}

type frameRuntime struct {
	cameraWatchFixture
	watches chan cameraWatch
	cache   sync.Map
}

func (r *frameRuntime) Watch(ctx context.Context, _ int64, _ RuntimeSource, _ Credential, emit func(SourceInput) error) error {
	ReportWatchReady(ctx, true)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case r.watches <- cameraWatch{ctx, emit}:
	}
	<-ctx.Done()
	return ctx.Err()
}

func (r *frameRuntime) CachedCameraFrame(_, _ int64, ref string) (camera.Frame, error) {
	row, ok := r.cache.Load(ref)
	if !ok {
		return camera.Frame{}, repo.ErrNotFound
	}
	return row.(camera.Frame), nil
}

func frameInput(capture int64) SourceInput {
	return SourceInput{ResourceRef: CameraEventsResource, ReceivedAt: capture, Data: map[string]any{
		"kind": "frame", "frameId": uuid.NewString(), "mediaRef": uuid.NewString(), "captureMs": float64(capture),
	}}
}

func takeCameraValue[T any](t *testing.T, c <-chan T) T {
	t.Helper()
	select {
	case value := <-c:
		return value
	case <-time.After(4 * time.Second):
		t.Fatal("camera timeout")
		var empty T
		return empty
	}
}

func TestCameraSubscriptionConsentAndFrameDelivery(t *testing.T) {
	testkit.NewTestDB(t)
	local := programV2ServiceContext("uns.source", "uns.source.manage", "uns.read")
	subject := contextx.Subject{AuthType: "fleetTask", FleetTask: &contextx.FleetTaskSubject{Scope: "runtime.execute", NodeID: "center:cloud:qa:workspace", GrantID: "owner"},
		ResourceKeys: map[string]struct{}{"uns.source": {}, "uns.read": {}, "uns.source.manage": {}}}
	fleet := contextx.WithSubject(local, subject)
	rt := &frameRuntime{watches: make(chan cameraWatch, 4)}
	type upload struct {
		header       http.Header
		method, path string
		body         []byte
	}
	messages := make(chan upload, 8)
	var detached atomic.Bool
	var status atomic.Int32
	status.Store(http.StatusOK)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		messages <- upload{r.Header.Clone(), r.Method, r.RequestURI, raw}
		w.Header().Set("Location", "/redirect")
		w.WriteHeader(int(status.Load()))
	}))
	t.Cleanup(server.Close)
	ca := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600))
	s := New(rt, nil, "")
	t.Cleanup(s.Close)
	require.NoError(t, s.ConfigureEdgeSourcePush(func(ctx context.Context, peer string) (string, error) {
		if ctx.Err() != nil || detached.Load() || peer != subject.FleetTask.NodeID {
			return "", ErrForbidden
		}
		return server.URL + EdgeSourceEventsPath, nil
	}, ca))
	d := cameraSource(t)
	created, err := s.CreateSource(local, d, 0)
	require.NoError(t, err)
	id := created["id"].(int64)
	req := EdgeSubscriptionRequest{Action: "exchange", ID: fmt.Sprint(id), Resources: []string{CameraEventsResource},
		Start: true, DeliveryMode: edgeCameraMode, DeliveryToken: "fixture", DeliveryExpiresAt: time.Now().Add(time.Minute).UnixMilli(),
		SubscriptionID: uuid.NewString(), Epoch: uuid.NewString(), ConfigRevision: created["configRevision"].(int64)}
	catalog, err := s.EdgeResourceCatalog(fleet, id, req.ConfigRevision)
	require.NoError(t, err)
	require.Empty(t, catalog.(map[string]any)["resources"])
	_, err = s.ExchangeEdgeSubscription(fleet, req)
	require.ErrorIs(t, err, ErrForbidden)
	d.Extensions = map[string]json.RawMessage{cameraUploadExtension: json.RawMessage(`{"centerId":"cloud:qa:workspace"}`)}
	for _, denied := range []context.Context{fleet, programV2ServiceContext("uns.source"), context.Background()} {
		_, err = s.UpdateSource(denied, id, created["revision"].(int64), d, "")
		require.ErrorIs(t, err, ErrForbidden)
	}
	allowed, err := s.UpdateSource(local, id, created["revision"].(int64), d, "")
	require.NoError(t, err)
	_, err = s.ExchangeEdgeSubscription(fleet, req)
	require.ErrorIs(t, err, repo.ErrConflict)
	req.ConfigRevision = allowed["configRevision"].(int64)
	catalog, err = s.EdgeResourceCatalog(fleet, id, req.ConfigRevision)
	require.NoError(t, err)
	resources := catalog.(map[string]any)["resources"].([]edgeResource)
	require.Len(t, resources, 1)
	require.Equal(t, "camera-v1", resources[0].Metadata["deliveryMode"])
	require.Equal(t, 5000, resources[0].Metadata["minIntervalMs"])
	remote, err := s.Source(fleet, id)
	require.NoError(t, err)
	require.NotContains(t, remote, "document")
	for _, mutate := range []func(*EdgeSubscriptionRequest){
		func(r *EdgeSubscriptionRequest) { r.Resources = []string{"camera:other"} },
		func(r *EdgeSubscriptionRequest) { r.DeliveryExpiresAt = time.Now().Add(-time.Second).UnixMilli() },
		func(r *EdgeSubscriptionRequest) { r.DeliveryToken = "" },
		func(r *EdgeSubscriptionRequest) { r.DeliveryMode = edgeSubscriptionPushMode; r.Start = false },
		func(r *EdgeSubscriptionRequest) { r.Start = false },
		func(r *EdgeSubscriptionRequest) { r.SamplingIntervalMs = 4999 },
		func(r *EdgeSubscriptionRequest) { r.Epoch = "" },
	} {
		bad := req
		mutate(&bad)
		_, err = s.ExchangeEdgeSubscription(fleet, bad)
		require.Error(t, err)
	}
	wrong := subject
	wrong.FleetTask = &contextx.FleetTaskSubject{NodeID: "center:cloud:qa:other", Scope: "runtime.execute", GrantID: "owner"}
	_, err = s.ExchangeEdgeSubscription(contextx.WithSubject(local, wrong), req)
	require.ErrorIs(t, err, ErrForbidden)
	batch, err := s.ExchangeEdgeSubscription(fleet, req)
	require.NoError(t, err)
	require.Equal(t, req.Epoch, batch.Epoch)
	require.Equal(t, req.DeliveryExpiresAt, batch.LeaseExpiresAt)
	require.Empty(t, batch.Events)
	watch := takeCameraValue(t, rt.watches)
	_, err = s.ExchangeEdgeSubscription(fleet, req)
	require.NoError(t, err)
	bad := req
	bad.Epoch = uuid.NewString()
	_, err = s.ExchangeEdgeSubscription(fleet, bad)
	require.ErrorIs(t, err, repo.ErrConflict)
	bad.Action = "cancel"
	_, err = s.ExchangeEdgeSubscription(fleet, bad)
	require.ErrorIs(t, err, repo.ErrConflict)
	req.Start = false
	req.DeliveryToken = "renewed-fixture"
	_, err = s.ExchangeEdgeSubscription(fleet, req)
	require.NoError(t, err)
	require.Empty(t, rt.watches, "renewals must not create a second watch")

	var encoded bytes.Buffer
	require.NoError(t, jpeg.Encode(&encoded, image.NewGray(image.Rect(0, 0, 64, 48)), nil))
	now := time.Now().UnixMilli()
	send := func(capture int64) map[string]any {
		in := frameInput(capture)
		meta := in.Data.(map[string]any)
		rt.cache.Store(meta["mediaRef"], camera.Frame{JPEG: encoded.Bytes(), CaptureMs: capture})
		require.NoError(t, watch.emit(in))
		return meta
	}
	meta := send(now - 5100)
	msg := takeCameraValue(t, messages)
	require.Equal(t, "POST", msg.method)
	require.Equal(t, "/api/node/v1/fleet/edge-source/frames", msg.path)
	require.Equal(t, "image/jpeg", msg.header.Get("Content-Type"))
	require.Equal(t, "Bearer renewed-fixture", msg.header.Get("Authorization"))
	require.Equal(t, encoded.Bytes(), msg.body)
	raw, err := base64.RawURLEncoding.DecodeString(msg.header.Get("X-Camera-Frame"))
	require.NoError(t, err)
	expected, _ := json.Marshal(map[string]any{"epoch": req.Epoch, "sourceId": req.ID, "subscriptionId": req.SubscriptionID,
		"configRevision": req.ConfigRevision, "sequence": 1, "frameId": meta["frameId"], "captureMs": now - 5100, "sha256": fmt.Sprintf("%x", sha256.Sum256(encoded.Bytes()))})
	require.JSONEq(t, string(expected), string(raw))
	status.Store(http.StatusTemporaryRedirect)
	send(now)
	takeCameraValue(t, messages)
	require.Eventually(t, func() bool {
		b, err := s.ExchangeEdgeSubscription(fleet, req)
		return err == nil && b.Error == "camera_rejected" && b.Dropped == 1
	}, 3*time.Second, 20*time.Millisecond)
	require.Empty(t, messages, "redirects must not forward an image")
	cancel := req
	cancel.Action = "cancel"
	_, err = s.ExchangeEdgeSubscription(fleet, cancel)
	require.NoError(t, err)
	takeCameraValue(t, watch.ctx.Done())
	_, err = s.ExchangeEdgeSubscription(fleet, req)
	require.ErrorIs(t, err, repo.ErrConflict, "a renewal must not resurrect a stopped generation")

	start := func() cameraWatch {
		req.Start = true
		req.SubscriptionID, req.Epoch = uuid.NewString(), uuid.NewString()
		_, err = s.ExchangeEdgeSubscription(fleet, req)
		require.NoError(t, err)
		return takeCameraValue(t, rt.watches)
	}
	watch = start()
	status.Store(http.StatusForbidden)
	send(time.Now().UnixMilli())
	takeCameraValue(t, messages)
	takeCameraValue(t, watch.ctx.Done())
	require.Eventually(t, func() bool {
		s.subscriptionMu.Lock()
		defer s.subscriptionMu.Unlock()
		return len(s.subscriptions) == 0
	}, time.Second, time.Millisecond)
	watch = start()
	detached.Store(true)
	takeCameraValue(t, watch.ctx.Done())
	detached.Store(false)
	require.Eventually(t, func() bool {
		s.subscriptionMu.Lock()
		defer s.subscriptionMu.Unlock()
		return len(s.subscriptions) == 0
	}, time.Second, time.Millisecond)
	watch = start()
	d.Extensions = nil
	_, err = s.UpdateSource(local, id, allowed["revision"].(int64), d, "")
	require.NoError(t, err)
	takeCameraValue(t, watch.ctx.Done())
	require.Empty(t, messages)
}

func TestCameraQueueKeepsNewestWithinRateAndLease(t *testing.T) {
	now := time.Now()
	sub := &edgeSubscription{camera: &cameraUpload{pending: make(chan cameraCandidate, 1)}, expires: now.Add(time.Minute), delivery: edgeSourceDelivery{expires: now.Add(time.Minute)},
		request: EdgeSubscriptionRequest{SamplingIntervalMs: 5000}}
	ctx := context.Background()
	base := now.UnixMilli()
	sub.offerCameraFrame(ctx, SourceInput{ResourceRef: CameraEventsResource, Data: map[string]any{"kind": "status"}})
	sub.offerCameraFrame(ctx, frameInput(base))
	sub.offerCameraFrame(ctx, frameInput(base+4999))
	require.EqualValues(t, 1, sub.sequence)
	latest := frameInput(base + 5000)
	sub.offerCameraFrame(ctx, latest)
	require.EqualValues(t, 1, sub.dropped)
	require.Equal(t, latest.Data.(map[string]any)["frameId"], (<-sub.camera.pending).frameID)
	sub.expires = now.Add(-time.Second)
	sub.offerCameraFrame(ctx, frameInput(base+10000))
	require.Empty(t, sub.camera.pending)
	require.Equal(t, 10000, cameraMinInterval(&CameraOptions{MaxFPS: 0.1}))
}
