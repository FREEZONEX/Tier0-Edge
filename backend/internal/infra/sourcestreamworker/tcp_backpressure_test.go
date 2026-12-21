package sourcestreamworker

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"backend/internal/domain/sourcestream"
	"backend/internal/infra/sourceprotocol"

	"github.com/stretchr/testify/require"
)

func TestTCPCollectorBackpressureDeadline(t *testing.T) {
	persistStarted := make(chan struct{}, 1)
	releasePersist := make(chan struct{})
	observed := make(chan error, 1)
	finished := make(chan error, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() {
		finished <- watchMappedWindows(ctx, func(_ context.Context, emit func(sourcestream.SourceInput) error) error {
			if err := emit(sourcestream.SourceInput{ResourceRef: "tcp:frames", Data: 1}); err != nil {
				return err
			}
			<-persistStarted
			if err := emit(sourcestream.SourceInput{ResourceRef: "tcp:frames", Data: 2}); err != nil {
				return err
			}
			delivery, stop := context.WithTimeout(ctx, 50*time.Millisecond)
			defer stop()
			err := emit(sourcestream.SourceInput{ResourceRef: "tcp:frames", Data: 3, DeliveryContext: delivery})
			observed <- err
			return err
		}, func(inputs []sourcestream.SourceInput) (int, error) {
			select {
			case persistStarted <- struct{}{}:
			default:
			}
			<-releasePersist
			return len(inputs), nil
		}, 1)
	}()
	select {
	case err := <-observed:
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-ctx.Done():
		t.Fatal("TCP delivery did not stop while the queue was blocked")
	}
	close(releasePersist)
	select {
	case err := <-finished:
		require.True(t, errors.Is(err, context.DeadlineExceeded))
	case <-ctx.Done():
		t.Fatal("collector did not stop after the blocked write completed")
	}
}

func TestSourceDeliveryContextCancellation(t *testing.T) {
	watch, stopWatch := context.WithCancel(context.Background())
	defer stopWatch()
	delivery, stopDelivery := context.WithCancel(context.Background())
	combined, release := sourceDeliveryContext(watch, delivery)
	defer release()
	stopDelivery()
	select {
	case <-combined.Done():
	case <-time.After(time.Second):
		t.Fatal("delivery cancellation did not reach the publisher")
	}
}

func TestTCPRealSharedWatchDisconnectsOnFullCollector(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	def := sourcestream.SourceDefinition{Name: "tcp", Protocol: sourcestream.TCP, Endpoint: "tcp://" + listener.Addr().String(), RuntimeLocation: "local", TCP: &sourcestream.TCPOptions{Framing: "delimiter", DelimiterHex: "0a", MaxFrameBytes: 64}}
	runtime := sourceprotocol.New()
	t.Cleanup(runtime.Close)
	runtime.Register(sourcestream.TCP, &sourceprotocol.TCPDriver{})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	finished := make(chan error, 1)
	go func() {
		finished <- watchMappedWindows(ctx, func(ctx context.Context, emit func(sourcestream.SourceInput) error) error {
			return runtime.Watch(ctx, 71, def, sourcestream.Credential{}, emit)
		}, func(inputs []sourcestream.SourceInput) (int, error) {
			select {
			case started <- struct{}{}:
			default:
			}
			<-release
			return len(inputs), nil
		}, 1)
	}()
	conn, err := listener.Accept()
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.Write([]byte("first\n"))
	require.NoError(t, err)
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("collector did not begin its blocked write")
	}
	_, err = conn.Write([]byte("second\nthird\n"))
	require.NoError(t, err)
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(8*time.Second)))
	_, err = conn.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF, "TCP must close while downstream remains blocked")
	close(release)
	select {
	case err := <-finished:
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-ctx.Done():
		t.Fatal("collector did not stop after the blocked write completed")
	}
}
