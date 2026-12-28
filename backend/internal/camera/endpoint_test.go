package camera

// 校验地址语法、内网摄像头接入、解析后受限目标拒绝及错误脱敏。
import (
	"context"
	"errors"
	"testing"

	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/liberrors"
	"github.com/stretchr/testify/require"
)

func TestEndpoint(t *testing.T) {
	for _, addr := range []string{
		"rtsp://camera.local:554/stream1", "rtsps://10.12.0.5/live", "rtsp://[fd12::100]/channel/2",
	} {
		require.NoError(t, ValidateEndpoint(addr))
	}
	for _, addr := range []string{
		"http://camera.local", "file:///etc/video", "rtsp://", "rtsp://device:0", "rtsp://device:65536",
		"rtsp://device:", "rtsp://user:secret@device", "rtsp://device/?secret=1", "rtsp://device/#secret",
		"rtsp://device/a%0Ab", "rtsp://device/\\other", "rtsp://localhost", "rtsp://metadata.google.internal.",
	} {
		err := ValidateEndpoint(addr)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "secret")
	}
	for _, dest := range []string{
		"127.0.0.1:554", "[::ffff:127.0.0.1]:554", "[::1]:554", "169.254.169.254:554", "100.100.100.200:554",
		"[fd00:ec2::254]:554", "[fe80::abcd]:554", "0.0.0.0:554", "224.0.0.1:554",
	} {
		require.ErrorIs(t, ValidateEndpoint("rtsp://"+dest), ErrAccess)
		conn, err := dialCamera(t.Context(), "tcp", dest)
		require.Nil(t, conn)
		require.ErrorIs(t, err, ErrAccess)
	}
}

func TestSanitizedErrors(t *testing.T) {
	ctx := t.Context()
	require.ErrorIs(t, clientError(ctx, liberrors.ErrClientBadStatusCode{Code: base.StatusUnauthorized, Message: "secret"}), ErrAuthentication)
	require.ErrorIs(t, clientError(ctx, liberrors.ErrClientBadStatusCode{Code: base.StatusMovedPermanently, Message: "secret"}), ErrAccess)
	require.ErrorIs(t, clientError(ctx, errors.New("secret")), ErrConnection)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, Probe(canceled, Config{Endpoint: "rtsp://camera.test"}), context.Canceled)
}
