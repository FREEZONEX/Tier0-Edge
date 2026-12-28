package camera

// 通过本机 RTSP/TCP 验证 H.264 和 H.265 的 SDP 参数、RTP 分片、解码与缩放。
// 测试只需封装好的 FFmpeg，不依赖编码器、视频文件或现场摄像头。
import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"image/jpeg"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/pion/rtp"
	"github.com/stretchr/testify/require"
)

func TestSelectTrack(t *testing.T) {
	avc := &description.Media{Formats: []format.Format{&format.H264{PacketizationMode: 1}}}
	hevc := &description.Media{Formats: []format.Format{&format.H265{}}}
	session := &description.Session{Medias: []*description.Media{hevc, avc}}
	selected, err := selectTrack(session)
	require.NoError(t, err)
	require.Same(t, avc, selected.media)
	require.Equal(t, "h264", selected.codec)
	session.Medias = []*description.Media{hevc}
	selected, err = selectTrack(session)
	require.NoError(t, err)
	require.Equal(t, "hevc", selected.codec)
	hevc.Formats = []format.Format{&format.H265{MaxDONDiff: 1}}
	_, err = selectTrack(session)
	require.ErrorIs(t, err, ErrCodec, "an unsupported RTP mode must fail the probe")
	hevc.Formats = []format.Format{&format.MJPEG{}}
	_, err = selectTrack(session)
	require.ErrorIs(t, err, ErrCodec)
}

type testCamera struct {
	stream *gortsplib.ServerStream
	plays  atomic.Int32
}

func (*testCamera) OnConnOpen(c *gortsplib.ServerHandlerOnConnOpenCtx) {
	conn := c.Conn.NetConn()
	if !conn.RemoteAddr().(*net.TCPAddr).IP.Equal(conn.LocalAddr().(*net.TCPAddr).IP) {
		c.Conn.Close()
	}
}

func (cam *testCamera) OnDescribe(*gortsplib.ServerHandlerOnDescribeCtx) (*base.Response, *gortsplib.ServerStream, error) {
	return &base.Response{StatusCode: base.StatusOK}, cam.stream, nil
}
func (cam *testCamera) OnSetup(*gortsplib.ServerHandlerOnSetupCtx) (*base.Response, *gortsplib.ServerStream, error) {
	return &base.Response{StatusCode: base.StatusOK}, cam.stream, nil
}
func (cam *testCamera) OnPlay(*gortsplib.ServerHandlerOnPlayCtx) (*base.Response, error) {
	cam.plays.Add(1)
	return &base.Response{StatusCode: base.StatusOK}, nil
}

func TestRTSPDecoder(t *testing.T) {
	if !Available() {
		t.Skip("requires the FFmpeg camera decoder")
	}
	// The camera destination policy forbids loopback. Bind only to a local
	// private IPv4 address and reject every connection from another machine.
	addresses, err := net.InterfaceAddrs()
	require.NoError(t, err)
	var addr string
	for _, address := range addresses {
		ip, _, err := net.ParseCIDR(address.String())
		if err == nil && ip.To4() != nil && ip.IsPrivate() {
			addr = net.JoinHostPort(ip.String(), "0")
			break
		}
	}
	if addr == "" {
		t.Skip("requires a local private IPv4 interface")
	}
	// Single IDR from libx264/libx265 with color=red:s=128x96:r=10,
	// yuv420p, veryfast, zerolatency. Send parameter sets only in SDP.
	nalu := func(raw string) []byte {
		buf, err := hex.DecodeString(raw)
		require.NoError(t, err)
		return buf
	}
	avc := &format.H264{PayloadTyp: 96, PacketizationMode: 1,
		SPS: nalu("6764000aacb4106d8088000003000800000300a4789135"), PPS: nalu("68ef0fcb")}
	hevc := &format.H265{PayloadTyp: 96, VPS: nalu("40010c01ffff01600000030090000003000003001eba0240"),
		SPS: nalu("42010101600000030090000003000003001ea010206165ba924caf0168080000030008000003005040"), PPS: nalu("4401c172b42240")}
	h264, err := avc.CreateEncoder()
	require.NoError(t, err)
	h265, err := hevc.CreateEncoder()
	require.NoError(t, err)
	h264.PayloadMaxSize, h265.PayloadMaxSize = 16, 16
	for _, tc := range []struct {
		name   string
		track  format.Format
		encode func([][]byte) ([]*rtp.Packet, error)
		idr    []byte
	}{
		{"H264", avc, h264.Encode, nalu("65888404bfe4ff05e0fa8181608dff6fca2c88bd23237bd92eb20e95f8b6977e3ac0bab1b83ff4fdc6ff1941189b7ef0000c780c450d")},
		{"H265", hevc, h265.Encode, nalu("2801af78eb0201ffedd1fff693e97b61ad454611ee49726c7120")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listener, err := net.Listen("tcp4", addr)
			require.NoError(t, err)
			defer listener.Close()
			cam := &testCamera{}
			srv := &gortsplib.Server{Handler: cam, RTSPAddress: listener.Addr().String(), Listen: func(string, string) (net.Listener, error) { return listener, nil }}
			media := &description.Media{Type: description.MediaTypeVideo, Formats: []format.Format{tc.track}}
			cam.stream = &gortsplib.ServerStream{Server: srv, Desc: &description.Session{Medias: []*description.Media{media}}}
			require.NoError(t, srv.Start())
			defer srv.Close()
			require.NoError(t, cam.stream.Initialize())
			defer cam.stream.Close()

			cfg := Config{Endpoint: "rtsp://" + listener.Addr().String() + "/camera", MaxWidth: 64, MaxFPS: 2, JPEGQuality: 80}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			require.NoError(t, Probe(ctx, cfg))
			require.Zero(t, cam.plays.Load())
			done := errors.New("got preview")
			result := make(chan error, 1)
			var picture Frame
			go func() {
				result <- Stream(ctx, cfg, func(f Frame) error { picture = f; return done })
			}()
			ticker := time.NewTicker(100 * time.Millisecond)
			defer ticker.Stop()
			var ts uint32
			for {
				select {
				case <-ticker.C:
					packets, err := tc.encode([][]byte{tc.idr})
					require.NoError(t, err)
					require.Greater(t, len(packets), 1)
					for _, packet := range packets {
						packet.Timestamp = ts
						require.NoError(t, cam.stream.WritePacketRTP(media, packet))
					}
					ts += 9000
				case err := <-result:
					require.ErrorIs(t, err, done)
					require.EqualValues(t, 1, cam.plays.Load())
					img, err := jpeg.Decode(bytes.NewReader(picture.JPEG))
					require.NoError(t, err)
					require.Equal(t, 64, img.Bounds().Dx())
					require.Equal(t, 48, img.Bounds().Dy())
					r, g, b, _ := img.At(32, 24).RGBA()
					require.Greater(t, r, g+b)
					return
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
		})
	}
}
