package asset

import (
	"time"

	"backend/internal/camera"
	"github.com/google/uuid"
)

// CameraFrames belongs to one active Source revision. It holds private JPEGs
// only in memory. Generic attachment readers cannot resolve these references.
// The owner serializes access and drops the entire cache when the watch ends.
type CameraFrames struct {
	frames []cameraFrame
	bytes  int
}

type cameraFrame struct {
	ref     string
	expires time.Time
	frame   camera.Frame
}

const (
	cameraFrameTTL   = 2 * time.Minute
	cameraFrameBytes = 8 << 20
	cameraFrameCount = 16
)

func (c *CameraFrames) Put(frame camera.Frame, now time.Time) (string, error) {
	n := len(frame.JPEG)
	if n == 0 || n > cameraFrameBytes {
		return "", ErrInvalid
	}
	for len(c.frames) > 0 && (len(c.frames) >= cameraFrameCount || c.bytes+n > cameraFrameBytes || !now.Before(c.frames[0].expires)) {
		c.bytes -= len(c.frames[0].frame.JPEG)
		c.frames[0] = cameraFrame{}
		c.frames = c.frames[1:]
	}
	ref := uuid.NewString()
	c.frames = append(c.frames, cameraFrame{ref, now.Add(cameraFrameTTL), frame})
	c.bytes += n
	return ref, nil
}

// An empty ref requests the latest preview. Never substitute a different
// image for an expired or unknown event reference.
func (c *CameraFrames) Get(ref string, now time.Time) (camera.Frame, bool) {
	for i := len(c.frames) - 1; i >= 0; i-- {
		item := c.frames[i]
		if !now.Before(item.expires) {
			break
		}
		if ref == "" || item.ref == ref {
			return item.frame, true
		}
	}
	return camera.Frame{}, false
}
