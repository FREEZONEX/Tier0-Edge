package camera

// 验证本地 RTSP 实流的探测、首帧、缩放、限频和停止。需要显式指定有权访问的测试源。
import (
	"bytes"
	"context"
	"errors"
	"image/jpeg"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestLiveCamera(t *testing.T) {
	uri := os.Getenv("TIER0_RTSP_TEST_URL")
	if uri == "" {
		t.Skip("set TIER0_RTSP_TEST_URL to a local H.264 or H.265 test stream")
	}
	cfg := Config{Endpoint: uri, MaxFPS: 2, MaxWidth: 320, JPEGQuality: 85}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	require.NoError(t, Probe(ctx, cfg))
	var frames []Frame
	done := errors.New("done")
	err := Stream(ctx, cfg, func(f Frame) error {
		t.Logf("frame %d (%dx%d), %d bytes", f.CaptureMs, f.Width, f.Height, len(f.JPEG))
		frames = append(frames, f)
		if len(frames) == 3 {
			return done
		}
		return nil
	})
	require.ErrorIs(t, err, done)
	for i, f := range frames {
		img, e := jpeg.Decode(bytes.NewReader(f.JPEG))
		require.NoError(t, e)
		require.Equal(t, f.Width, img.Bounds().Dx())
		require.Equal(t, f.Height, img.Bounds().Dy())
		require.LessOrEqual(t, f.Width, cfg.MaxWidth)
		if i > 0 {
			require.GreaterOrEqual(t, f.CaptureMs-frames[i-1].CaptureMs, int64(500))
		}
	}
}

// 仅第一帧应立即编码，后续同一间隔内的新画面应被丢弃；坏帧不可当作有效输出。
func TestSample(t *testing.T) {
	cfg := Config{MaxFPS: 0.2, MaxWidth: 640, JPEGQuality: 80}
	watchdog := time.NewTimer(frameTimeout)
	defer watchdog.Stop()
	const header = "YUV4MPEG2 W2 H2 F25:1 Ip A1:1 C420jpeg\n"
	const pixels = "\x80\x80\x80\x80\x80\x80"
	buf := bytes.NewBufferString(header + "FRAME\n" + pixels + "FRAME\n" + pixels)
	seen := 0
	err := sample(t.Context(), buf, cfg, watchdog, func(f Frame) error {
		seen++
		require.Equal(t, 2, f.Width)
		require.Equal(t, 2, f.Height)
		require.Positive(t, f.CaptureMs)
		_, err := jpeg.Decode(bytes.NewReader(f.JPEG))
		return err
	})
	require.ErrorIs(t, err, ErrDecode) // EOF before the next frame
	require.Equal(t, 1, seen)
	for _, invalid := range []string{"YUV4MPEG2 W641 H1 C420jpeg\n", "YUV4MPEG2 W1 H999999 C420jpeg\n", header + "FRAME\n" + pixels[:4], header + "invalid\n"} {
		r := bytes.NewBufferString(invalid)
		err = sample(t.Context(), r, cfg, watchdog, func(Frame) error { t.Fatal("unexpected frame"); return nil })
		require.ErrorIs(t, err, ErrDecode)
	}
}

func TestBundledDecoderTakesPrecedence(t *testing.T) {
	name := "ffmpeg"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	bin, fallback := t.TempDir(), t.TempDir()
	t.Setenv("PATH", fallback)
	system := filepath.Join(fallback, name)
	require.NoError(t, os.WriteFile(system, nil, 0755))
	path, err := findDecoder(bin)
	require.NoError(t, err)
	require.Equal(t, system, path)
	local := filepath.Join(bin, name)
	require.NoError(t, os.Mkdir(local, 0755))
	_, err = findDecoder(bin)
	require.Error(t, err, "an invalid bundled decoder must not silently run another binary")
	require.NoError(t, os.Remove(local))
	require.NoError(t, os.WriteFile(local, nil, 0755))
	path, err = findDecoder(bin)
	require.NoError(t, err)
	require.Equal(t, local, path)
}
