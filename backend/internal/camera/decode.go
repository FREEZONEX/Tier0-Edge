package camera

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"time"
)

const maxPixels = 4096 * 4096

func Available() bool {
	_, err := decoderPath()
	return err == nil
}

func decoderPath() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return findDecoder(filepath.Dir(exe))
}

func findDecoder(dir string) (string, error) {
	name := "ffmpeg"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	// Only unpackaged development builds and older installs need PATH.
	// A broken or non-executable bundled decoder must fail closed.
	bundled := filepath.Join(dir, name)
	if _, err := os.Lstat(bundled); os.IsNotExist(err) {
		return exec.LookPath(name)
	}
	return exec.LookPath(bundled)
}

func decoderCommand(ctx context.Context, path, codec string, maxWidth int) *exec.Cmd {
	filter := fmt.Sprintf("scale=w='min(iw,%d)':h=-1:out_range=full", maxWidth)
	cmd := exec.CommandContext(ctx, path,
		"-nostdin", "-loglevel", "error", "-protocol_whitelist", "pipe",
		"-probesize", "32", "-analyzeduration", "1", "-threads", "1",
		"-max_pixels", strconv.Itoa(maxPixels), "-flags", "low_delay", "-f", codec, "-i", "pipe:0",
		"-vf", filter, "-pix_fmt", "yuv420p", "-color_range", "pc", "-fps_mode", "passthrough",
		"-threads", "1", "-f", "yuv4mpegpipe", "pipe:1")
	cmd.Env = []string{}
	configureDecoderProcess(cmd)
	return cmd
}

// YUV4MPEG2 preserves dimensions and frame boundaries. Drain every frame into
// the same bounded buffer, JPEG-encode only the frames selected by wall time.
// This works even when the camera's advertised frame rate is inaccurate.
func sample(ctx context.Context, src io.Reader, cfg Config, watchdog *time.Timer, emit func(Frame) error) error {
	r := bufio.NewReader(src)
	header, err := r.ReadSlice('\n')
	if err != nil || !bytes.Contains(header, []byte(" C420")) {
		return ErrDecode
	}
	var w, h int
	if _, err := fmt.Sscanf(string(header), "YUV4MPEG2 W%d H%d ", &w, &h); err != nil ||
		w < 1 || h < 1 || w > cfg.MaxWidth || h > 8192 || h > maxPixels/w {
		return ErrDecode
	}
	img := image.NewYCbCr(image.Rect(0, 0, w, h), image.YCbCrSubsampleRatio420)
	interval := time.Duration(math.Ceil(float64(time.Second) / cfg.MaxFPS))
	var last time.Time
	for ctx.Err() == nil {
		marker, err := r.ReadSlice('\n')
		if err != nil || string(marker) != "FRAME\n" {
			return ErrDecode
		}
		for _, plane := range [][]byte{img.Y, img.Cb, img.Cr} {
			if _, err := io.ReadFull(r, plane); err != nil {
				return ErrDecode
			}
		}
		watchdog.Reset(frameTimeout)
		now := time.Now()
		if now.Sub(last) < interval {
			continue
		}
		last = now
		var output bytes.Buffer
		if err := jpeg.Encode(&output, img, &jpeg.Options{Quality: cfg.JPEGQuality}); err != nil {
			return ErrDecode
		}
		if ctx.Err() == nil {
			if err := emit(Frame{JPEG: output.Bytes(), Width: w, Height: h, CaptureMs: now.UnixMilli()}); err != nil {
				return err
			}
		}
	}
	return context.Cause(ctx)
}
