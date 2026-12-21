package sourceprotocol

import (
	"context"
	"io"
	"net"
	"strconv"
	"testing"
	"time"

	"backend/internal/domain/sourcestream"

	"github.com/stretchr/testify/require"
)

func TestTCPClientDisconnectsOnDeliveryTimeout(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	def := sourcestream.SourceDefinition{Name: "backpressure", Protocol: sourcestream.TCP, Endpoint: "tcp://" + listener.Addr().String(), RuntimeLocation: "local", TCP: &sourcestream.TCPOptions{Framing: "delimiter", DelimiterHex: "0a", MaxFrameBytes: 64}}
	driver := &TCPDriver{}
	done := make(chan error, 1)
	go func() {
		done <- driver.Watch(context.Background(), 1, def, sourcestream.Credential{}, func(input Input) error {
			<-input.DeliveryContext.Done()
			return input.DeliveryContext.Err()
		})
	}()
	conn, err := listener.Accept()
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.Write([]byte("blocked\n"))
	require.NoError(t, err)
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(8 * time.Second):
		t.Fatal("client watch remained blocked")
	}
	require.EqualValues(t, 1, driver.timedOut.Load())
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(time.Second)))
	_, err = conn.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF)
}

func TestTCPServerDisconnectsOnDeliveryTimeout(t *testing.T) {
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := probe.Addr().(*net.TCPAddr).Port
	require.NoError(t, probe.Close())
	def := sourcestream.SourceDefinition{Name: "backpressure", Protocol: sourcestream.TCP, Role: sourcestream.ServerRole, Endpoint: "tcp://managed:" + strconv.Itoa(port), RuntimeLocation: "local", TCP: &sourcestream.TCPOptions{Framing: "delimiter", DelimiterHex: "0a", MaxFrameBytes: 64}}
	driver := &TCPDriver{PortStart: port, PortEnd: port}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- driver.Watch(ctx, 1, def, sourcestream.Credential{}, func(input Input) error {
			<-input.DeliveryContext.Done()
			return input.DeliveryContext.Err()
		})
	}()
	var conn net.Conn
	require.Eventually(t, func() bool {
		conn, err = net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 100*time.Millisecond)
		return err == nil
	}, 5*time.Second, 20*time.Millisecond)
	defer conn.Close()
	_, err = conn.Write([]byte("blocked\n"))
	require.NoError(t, err)
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(8*time.Second)))
	_, err = conn.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF)
	require.Eventually(t, func() bool { return driver.timedOut.Load() == 1 }, time.Second, 10*time.Millisecond)
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
}
