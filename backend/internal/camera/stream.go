package camera

import (
	"context"
	"errors"
	"net/url"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/gortsplib/v5/pkg/liberrors"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/pion/rtp"
)

type Config struct {
	Endpoint, Username, Password string
	MaxWidth, JPEGQuality        int
	MaxFPS                       float64
}

type Frame struct {
	JPEG          []byte
	Width, Height int
	CaptureMs     int64
}

const frameTimeout = 10 * time.Second

type videoTrack struct {
	media  *description.Media
	format format.Format
	codec  string
	params h264.AnnexB
	decode func(*rtp.Packet) ([][]byte, error)
}

// Prefer the original H.264 track on multi-track cameras. Both codecs use
// Annex B start codes, but their SDP parameters and RTP decoders differ.
func selectTrack(desc *description.Session) (videoTrack, error) {
	var avc *format.H264
	if media := desc.FindFormat(&avc); media != nil {
		if decoder, err := avc.CreateDecoder(); err == nil {
			return videoTrack{media, avc, "h264", h264.AnnexB{avc.SPS, avc.PPS}, decoder.Decode}, nil
		}
	}
	var hevc *format.H265
	if media := desc.FindFormat(&hevc); media != nil {
		if decoder, err := hevc.CreateDecoder(); err == nil {
			return videoTrack{media, hevc, "hevc", h264.AnnexB{hevc.VPS, hevc.SPS, hevc.PPS}, decoder.Decode}, nil
		}
	}
	return videoTrack{}, ErrCodec
}

// Probe authenticates and checks the SDP only. Scheduled health checks must
// never request a video session or create images.
func Probe(ctx context.Context, cfg Config) error {
	return receive(ctx, cfg, nil)
}

// Stream owns one RTSP/TCP session. emit receives an independent JPEG and
// should return promptly. Cancellation or an emit error stops both processes.
func Stream(ctx context.Context, cfg Config, emit func(Frame) error) error {
	if emit == nil || !(cfg.MaxFPS >= 0.01 && cfg.MaxFPS <= 5) || cfg.MaxWidth < 64 || cfg.MaxWidth > 4096 ||
		cfg.JPEGQuality < 1 || cfg.JPEGQuality > 100 {
		return ErrDecode
	}
	return receive(ctx, cfg, emit)
}

func receive(parent context.Context, cfg Config, emit func(Frame) error) error {
	if parent.Err() != nil {
		return context.Cause(parent)
	}
	u, err := parseEndpoint(cfg.Endpoint)
	if err != nil {
		return err
	}
	var ffmpeg string
	if emit != nil {
		ffmpeg, err = decoderPath()
		if err != nil {
			return ErrUnavailable
		}
	}
	if cfg.Username != "" || cfg.Password != "" {
		u.User = url.UserPassword(cfg.Username, cfg.Password)
	}
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	protocol := gortsplib.ProtocolTCP
	c := &gortsplib.Client{
		Scheme: u.Scheme, Host: u.Host, Protocol: &protocol,
		DialContext: dialCamera, ReadTimeout: frameTimeout, WriteTimeout: 3 * time.Second,
		// The library otherwise follows DESCRIBE redirects with the same credentials.
		OnResponse:    func(r *base.Response) { delete(r.Header, "Location") },
		OnDecodeError: func(error) {},
		OnPacketsLost: func(uint64) {},
	}
	if err := c.Start(); err != nil {
		return ErrConnection
	}
	defer c.Close()
	stopClose := context.AfterFunc(ctx, c.Close)
	defer stopClose()
	desc, _, err := c.Describe(u)
	if err != nil {
		return clientError(ctx, err)
	}
	track, err := selectTrack(desc)
	if err != nil || emit == nil {
		return err
	}
	if _, err := c.Setup(desc.BaseURL, track.media, 0, 0); err != nil {
		return clientError(ctx, err)
	}

	// Only elementary video bytes go through the pipe. No network protocol,
	// camera address or credential is passed to the child process.
	cmd := decoderCommand(ctx, ffmpeg, track.codec, cfg.MaxWidth)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return ErrUnavailable
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return ErrUnavailable
	}
	if err = cmd.Start(); err != nil {
		return ErrUnavailable
	}
	defer func() {
		cancel(nil)
		_ = cmd.Wait()
	}()
	watchdog := time.AfterFunc(frameTimeout, func() { cancel(ErrTimeout) })
	defer watchdog.Stop()
	for _, param := range track.params {
		if len(param) == 0 {
			continue // Cameras can also send parameter sets in-band.
		}
		data, _ := h264.AnnexB{param}.Marshal()
		if _, err := stdin.Write(data); err != nil {
			return ErrDecode
		}
	}
	c.OnPacketRTP(track.media, track.format, func(packet *rtp.Packet) {
		au, err := track.decode(packet)
		if err != nil {
			// Most packets are fragments. The decoder watchdog also handles
			// damaged streams that keep sending RTP without a decodable frame.
			return
		}
		data, _ := h264.AnnexB(au).Marshal()
		if _, err := stdin.Write(data); err != nil {
			cancel(ErrDecode)
		}
	})
	if _, err := c.Play(nil); err != nil {
		return clientError(ctx, err)
	}
	go func() {
		cancel(clientError(ctx, c.Wait()))
	}()
	err = sample(ctx, stdout, cfg, watchdog, emit)
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	return err
}

// Never wrap transport errors. Server responses and URLs can contain secrets.
func clientError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	if errors.Is(err, liberrors.ErrClientRequestTimedOut{}) || errors.Is(err, liberrors.ErrClientTCPTimeout{}) {
		return ErrTimeout
	}
	var auth liberrors.ErrClientAuthSetup
	if errors.As(err, &auth) {
		return ErrAuthentication
	}
	var status liberrors.ErrClientBadStatusCode
	if errors.As(err, &status) {
		if status.Code == base.StatusUnauthorized || status.Code == base.StatusForbidden {
			return ErrAuthentication
		}
		if status.Code >= 300 && status.Code < 400 {
			return ErrAccess
		}
	}
	if errors.Is(err, ErrAccess) {
		return ErrAccess
	}
	return ErrConnection
}
