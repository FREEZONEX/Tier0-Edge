package sourceprotocol

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"backend/internal/camera"
	ss "backend/internal/domain/sourcestream"
	"backend/internal/repo"
	"github.com/stretchr/testify/require"
)

func rtspTestSource() ss.SourceDefinition {
	return ss.SourceDefinition{Protocol: ss.RTSP, Role: ss.ClientRole, RuntimeLocation: "local", Endpoint: "rtsp://camera.lan/1",
		Camera: &ss.CameraOptions{MaxFPS: 5, MaxWidth: 640, JPEGQuality: 80, Sampling: ss.CameraSampling{Mode: "fixed"}}}
}

func cameraEvent(t *testing.T, ch <-chan Input) map[string]any {
	t.Helper()
	select {
	case in := <-ch:
		require.Equal(t, ss.CameraEventsResource, in.ResourceRef)
		return in.Data.(map[string]any)
	case <-time.After(5 * time.Second):
		t.Fatal("missing camera event")
		return nil
	}
}

// 两条本机订阅共享单次解码，预览按版本取图，取消最后一条才释放。
func TestRTSPSharedCaptureAndPreview(t *testing.T) {
	rt := New()
	defer rt.Close()
	driver := NewRTSPDriver()
	rt.Register(ss.RTSP, driver)
	def := rtspTestSource()
	ctx, cancel := context.WithTimeout(WithSourceRevision(context.Background(), 3), 10*time.Second)
	defer cancel()
	var captures atomic.Int32
	frames := make(chan string, 4)
	stopped := make(chan struct{}, 2)
	driver.stream = func(ctx context.Context, cfg camera.Config, emit func(camera.Frame) error) error {
		captures.Add(1)
		defer func() { stopped <- struct{}{} }()
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case value := <-frames:
				if err := emit(camera.Frame{JPEG: []byte(value), CaptureMs: time.Now().UnixMilli(), Width: 640, Height: 480}); err != nil {
					return err
				}
			}
		}
	}
	watch := func() (chan Input, context.CancelFunc) {
		life, cancel := context.WithCancel(ctx)
		inputs := make(chan Input, 4)
		go func() {
			_ = rt.Watch(life, 12, def, ss.Credential{}, func(in Input) error { inputs <- in; return nil })
		}()
		return inputs, cancel
	}
	a, stopA := watch()
	b, stopB := watch()
	require.Eventually(t, func() bool {
		rt.sharedMu.Lock()
		defer rt.sharedMu.Unlock()
		for _, watch := range rt.shared {
			watch.mu.Lock()
			n := len(watch.consumers)
			watch.mu.Unlock()
			return n == 2
		}
		return false
	}, 3*time.Second, time.Millisecond)
	frames <- "one"
	event := cameraEvent(t, a)
	require.Equal(t, event, cameraEvent(t, b))
	require.Equal(t, "first", event["reason"])
	require.NotContains(t, event, "jpeg")
	ref := event["mediaRef"].(string)
	stopA()
	frames <- "two"
	frames <- "latest"
	next := cameraEvent(t, b)
	require.Equal(t, "fixed", next["reason"])
	require.NotEqual(t, ref, next["mediaRef"])
	frame, err := rt.CameraFrame(ctx, 12, def, ss.Credential{}, ref)
	require.NoError(t, err)
	require.Equal(t, "one", string(frame.JPEG))
	frame, err = rt.CameraFrame(ctx, 12, def, ss.Credential{}, "")
	require.NoError(t, err)
	require.Equal(t, "latest", string(frame.JPEG))
	_, err = rt.CameraFrame(ctx, 13, def, ss.Credential{}, ref)
	require.ErrorIs(t, err, repo.ErrNotFound)
	_, err = rt.CameraFrame(WithSourceRevision(ctx, 4), 12, def, ss.Credential{}, ref)
	require.ErrorIs(t, err, repo.ErrNotFound)
	require.EqualValues(t, 1, captures.Load())
	stopB()
	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatal("decoder still running")
	}
	require.Eventually(t, func() bool {
		_, err := rt.CameraFrame(ctx, 12, def, ss.Credential{}, ref)
		return errors.Is(err, repo.ErrNotFound)
	}, time.Second, time.Millisecond)
	frames <- "preview"
	frame, err = rt.CameraFrame(ctx, 12, def, ss.Credential{}, "")
	require.NoError(t, err)
	require.Equal(t, "preview", string(frame.JPEG))
	require.EqualValues(t, 2, captures.Load())
}

// 断流前的缓存不可再取，恢复后必须收到新帧。
func TestRTSPDisconnectAndRecovery(t *testing.T) {
	driver := NewRTSPDriver()
	rt := New()
	rt.Register(ss.RTSP, driver)
	defer rt.Close()
	ctx, cancel := context.WithTimeout(WithSourceRevision(context.Background(), 1), 8*time.Second)
	defer cancel()
	var attempts int
	drop := make(chan struct{})
	driver.stream = func(ctx context.Context, _ camera.Config, emit func(camera.Frame) error) error {
		attempts++
		if err := emit(camera.Frame{JPEG: []byte{byte(attempts)}, CaptureMs: time.Now().UnixMilli()}); err != nil {
			return err
		}
		if attempts == 1 {
			select {
			case <-drop:
				return camera.ErrConnection
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		<-ctx.Done()
		return ctx.Err()
	}
	def := rtspTestSource()
	events := make(chan Input, 8)
	done := make(chan error, 1)
	go func() {
		done <- driver.Watch(ctx, 1, def, ss.Credential{}, func(in Input) error { events <- in; return nil })
	}()
	first := cameraEvent(t, events)
	close(drop)
	require.Equal(t, map[string]any{"kind": "status", "state": "disconnected"}, cameraEvent(t, events))
	_, err := rt.CameraFrame(ctx, 1, def, ss.Credential{}, first["mediaRef"].(string))
	require.ErrorIs(t, err, repo.ErrNotFound)
	require.Equal(t, "recovered", cameraEvent(t, events)["state"])
	require.NotEqual(t, first["mediaRef"], cameraEvent(t, events)["mediaRef"])
	rt.ReleaseSource(1)
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-ctx.Done():
		t.Fatal("watch was not canceled")
	}
}

// 首帧尚未到达时并发预览应等待同一解码器。即使正在投递的回调尚未退出，
// 取消会话也必须立即禁止通过预览或引用读取旧帧。
func TestRTSPPreviewWaitsForFirstFrameAndExpiresWithWatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt := New()
		defer rt.Close()
		d := NewRTSPDriver()
		rt.Register(ss.RTSP, d)
		ctx := WithSourceRevision(context.Background(), 3)
		def := rtspTestSource()
		first := make(chan struct{})
		var starts atomic.Int32
		d.stream = func(ctx context.Context, _ camera.Config, emit func(camera.Frame) error) error {
			starts.Add(1)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-first:
			}
			if err := emit(camera.Frame{JPEG: []byte("one"), CaptureMs: time.Now().UnixMilli()}); err != nil {
				return err
			}
			<-ctx.Done()
			return ctx.Err()
		}
		events := make(chan Input, 1)
		delivery, finish := context.WithCancel(context.Background())
		defer finish()
		done := make(chan error, 1)
		go func() {
			done <- d.Watch(ctx, 1, def, ss.Credential{}, func(in Input) error {
				events <- in
				<-delivery.Done()
				return nil
			})
		}()
		synctest.Wait()
		type preview struct {
			frame camera.Frame
			err   error
		}
		results := make(chan preview, 2)
		for range cap(results) {
			go func() {
				f, err := rt.CameraFrame(ctx, 1, def, ss.Credential{}, "")
				results <- preview{f, err}
			}()
		}
		synctest.Wait()
		require.Empty(t, results)
		close(first)
		synctest.Wait()
		require.Len(t, results, 2)
		for range cap(results) {
			p := <-results
			require.NoError(t, p.err)
			require.Equal(t, "one", string(p.frame.JPEG))
		}
		require.EqualValues(t, 1, starts.Load())
		ref := cameraEvent(t, events)["mediaRef"].(string)
		rt.ReleaseSource(1)
		_, err := rt.CameraFrame(ctx, 1, def, ss.Credential{}, ref)
		require.ErrorIs(t, err, repo.ErrNotFound)
		_, err = rt.CameraFrame(ctx, 1, def, ss.Credential{}, "")
		require.ErrorIs(t, err, camera.ErrConnection)
		finish()
		synctest.Wait()
		require.ErrorIs(t, <-done, context.Canceled)
		require.Empty(t, d.active)
	})
}

// 停止时即刻唤醒首帧等待者，不依赖解码器清理完成。
func TestRTSPPreviewCanceledBeforeFirstFrame(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt := New()
		defer rt.Close()
		d := NewRTSPDriver()
		rt.Register(ss.RTSP, d)
		ctx := WithSourceRevision(context.Background(), 1)
		_, _, release, err := d.acquire(ctx, 1, false)
		require.NoError(t, err)
		defer release()
		result := make(chan error, 1)
		go func() {
			_, err := rt.CameraFrame(ctx, 1, rtspTestSource(), ss.Credential{}, "")
			result <- err
		}()
		synctest.Wait()
		require.Empty(t, result)
		rt.ReleaseSource(1)
		synctest.Wait()
		require.Len(t, result, 1)
		require.ErrorIs(t, <-result, camera.ErrConnection)
	})
}

// 最后一条订阅取消后，预览必须等旧解码器退出，再独立采集新帧。
func TestRTSPPreviewDuringWatchCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt := New()
		defer rt.Close()
		d := NewRTSPDriver()
		rt.Register(ss.RTSP, d)
		ctx := WithSourceRevision(context.Background(), 3)
		d.stream = func(_ context.Context, _ camera.Config, emit func(camera.Frame) error) error {
			return emit(camera.Frame{JPEG: []byte("fresh")})
		}
		for _, revoke := range []bool{false, true} {
			watch, stop := context.WithCancel(ctx)
			_, _, release, err := d.acquire(watch, 1, false)
			require.NoError(t, err)
			stop()
			var frame camera.Frame
			result := make(chan error, 1)
			go func() {
				var err error
				frame, err = rt.CameraFrame(ctx, 1, rtspTestSource(), ss.Credential{}, "")
				result <- err
			}()
			synctest.Wait()
			require.Empty(t, result)
			if revoke {
				rt.ReleaseSource(1)
			}
			release()
			err = <-result
			if revoke {
				require.ErrorIs(t, err, camera.ErrConnection)
				require.Empty(t, frame.JPEG)
			} else {
				require.NoError(t, err)
				require.Equal(t, "fresh", string(frame.JPEG))
			}
			require.Empty(t, d.active)
		}
	})
}
