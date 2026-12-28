package asset

import (
	"backend/internal/camera"
	"github.com/stretchr/testify/require"
	"testing"
	"time"
)

// 帧引用必须始终指向同一画面，容量或有效期耗尽不可回落到最新帧。
func TestCameraFrameRetention(t *testing.T) {
	var frames CameraFrames
	now := time.Now()
	first, err := frames.Put(camera.Frame{JPEG: []byte("first")}, now)
	require.NoError(t, err)
	second, err := frames.Put(camera.Frame{JPEG: []byte("second")}, now.Add(time.Second))
	require.NoError(t, err)
	f, ok := frames.Get(first, now.Add(time.Second))
	require.True(t, ok)
	require.Equal(t, "first", string(f.JPEG))
	f, ok = frames.Get("", now.Add(time.Second))
	require.True(t, ok)
	require.Equal(t, "second", string(f.JPEG))
	_, ok = frames.Get(first, now.Add(cameraFrameTTL))
	require.False(t, ok)
	_, ok = frames.Get(second, now.Add(cameraFrameTTL))
	require.True(t, ok)
	_, err = frames.Put(camera.Frame{JPEG: make([]byte, cameraFrameBytes)}, now.Add(cameraFrameTTL))
	require.NoError(t, err)
	require.Len(t, frames.frames, 1)
	_, ok = frames.Get(second, now.Add(cameraFrameTTL))
	require.False(t, ok)
}
