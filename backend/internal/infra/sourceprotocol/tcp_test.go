package sourceprotocol

import (
	"context"
	"encoding/base64"
	"net"
	"strconv"
	"testing"
	"time"

	"backend/internal/domain/sourcestream"

	"github.com/stretchr/testify/require"
)

func TestTCPDriverClientReceivesFrames(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	serverDone := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			serverDone <- err
			return
		}
		defer conn.Close()
		_, err = conn.Write([]byte("one\ntwo\n"))
		serverDone <- err
	}()
	def := sourcestream.SourceDefinition{Name: "tcp", Protocol: sourcestream.TCP, Endpoint: "tcp://" + listener.Addr().String(), RuntimeLocation: "local", TCP: &sourcestream.TCPOptions{Framing: "delimiter", DelimiterHex: "0a", MaxFrameBytes: 64}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var frames []string
	err = (&TCPDriver{}).Watch(ctx, 1, def, sourcestream.Credential{}, func(input Input) error {
		require.Equal(t, tcpResource, input.ResourceRef)
		data := input.Data.(map[string]any)
		payload, err := base64.StdEncoding.DecodeString(data["payload"].(string))
		require.NoError(t, err)
		frames = append(frames, string(payload))
		return nil
	})
	require.Error(t, err)
	require.Equal(t, []string{"one", "two"}, frames)
	require.NoError(t, <-serverDone)
}

func TestTCPDriverServerConnectionIsolation(t *testing.T) {
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := probe.Addr().(*net.TCPAddr).Port
	require.NoError(t, probe.Close())
	def := sourcestream.SourceDefinition{Name: "tcp", Protocol: sourcestream.TCP, Role: sourcestream.ServerRole, Endpoint: "tcp://managed:" + strconv.Itoa(port), RuntimeLocation: "local", TCP: &sourcestream.TCPOptions{Framing: "delimiter", DelimiterHex: "0a", MaxFrameBytes: 64}}
	ctx, cancel := context.WithCancel(context.Background())
	frames := make(chan Input, 2)
	done := make(chan error, 1)
	driver := &TCPDriver{PortStart: port, PortEnd: port}
	require.NoError(t, driver.Probe(ctx, 1, def, sourcestream.Credential{}))
	require.Error(t, (&TCPDriver{PortStart: port + 1, PortEnd: port + 1}).Probe(ctx, 1, def, sourcestream.Credential{}))
	go func() {
		done <- driver.Watch(ctx, 1, def, sourcestream.Credential{}, func(input Input) error { frames <- input; return nil })
	}()
	var first net.Conn
	require.Eventually(t, func() bool {
		first, err = net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 100*time.Millisecond)
		return err == nil
	}, 5*time.Second, 20*time.Millisecond)
	require.NoError(t, driver.Probe(ctx, 1, def, sourcestream.Credential{}))
	require.Error(t, driver.Probe(ctx, 2, def, sourcestream.Credential{}))
	second, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	require.NoError(t, err)
	_, err = first.Write([]byte("a"))
	require.NoError(t, err)
	_, err = second.Write([]byte("b\n"))
	require.NoError(t, err)
	_, err = first.Write([]byte("\n"))
	require.NoError(t, err)
	payloads := map[string]bool{}
	ids := map[string]bool{}
	for i := 0; i < 2; i++ {
		select {
		case frame := <-frames:
			data := frame.Data.(map[string]any)
			payload, err := base64.StdEncoding.DecodeString(data["payload"].(string))
			require.NoError(t, err)
			payloads[string(payload)] = true
			ids[data["connectionId"].(string)] = true
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for TCP frames")
		}
	}
	require.Equal(t, map[string]bool{"a": true, "b": true}, payloads)
	require.Len(t, ids, 2)
	cancel()
	_ = first.Close()
	_ = second.Close()
	require.ErrorIs(t, <-done, context.Canceled)
}

func TestTCPSharedWatchUsesOneConnection(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	def := sourcestream.SourceDefinition{Name: "tcp", Protocol: sourcestream.TCP, Endpoint: "tcp://" + listener.Addr().String(), RuntimeLocation: "local", TCP: &sourcestream.TCPOptions{Framing: "delimiter", DelimiterHex: "0a", MaxFrameBytes: 64}}
	runtime := New()
	defer runtime.Close()
	driver := &TCPDriver{}
	runtime.Register(sourcestream.TCP, driver)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan struct{}, 2)
	values := make(chan string, 2)
	done := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() {
			observed := sourcestream.WithWatchObserver(ctx, func(value bool) {
				if value {
					ready <- struct{}{}
				}
			})
			done <- runtime.Watch(observed, 11, def, sourcestream.Credential{}, func(input Input) error {
				values <- input.Data.(map[string]any)["text"].(string)
				return nil
			})
		}()
	}
	conn, err := listener.Accept()
	require.NoError(t, err)
	defer conn.Close()
	for i := 0; i < 2; i++ {
		select {
		case <-ready:
		case <-time.After(5 * time.Second):
			t.Fatal("watcher did not become ready")
		}
	}
	require.NoError(t, driver.Probe(ctx, 11, def, sourcestream.Credential{}))
	_, err = conn.Write([]byte("value\n"))
	require.NoError(t, err)
	for i := 0; i < 2; i++ {
		select {
		case value := <-values:
			require.Equal(t, "value", value)
		case <-time.After(5 * time.Second):
			t.Fatal("watcher did not receive the frame")
		}
	}
	require.NoError(t, listener.(*net.TCPListener).SetDeadline(time.Now().Add(100*time.Millisecond)))
	_, err = listener.Accept()
	require.Error(t, err)
	cancel()
	<-done
	<-done
}
