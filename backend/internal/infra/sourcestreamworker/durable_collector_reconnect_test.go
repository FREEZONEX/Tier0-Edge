package sourcestreamworker

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"backend/internal/domain/sourcestream"
	"backend/internal/repo"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"
)

func TestPartitionedCollectorReconnectsAfterServerRestart(t *testing.T) {
	binary, err := exec.LookPath("nats-server")
	if err != nil {
		t.Skip("requires real nats-server")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := listener.Addr().(*net.TCPAddr).Port
	require.NoError(t, listener.Close())
	dir := t.TempDir()
	start := func() *exec.Cmd {
		command := exec.Command(binary, "-js", "-sd", dir, "-a", "127.0.0.1", "-p", strconv.Itoa(port))
		command.Stdout, command.Stderr = io.Discard, io.Discard
		require.NoError(t, command.Start())
		return command
	}
	server := start()
	defer func() { _ = server.Process.Kill(); _ = server.Wait() }()
	url := fmt.Sprintf("nats://127.0.0.1:%d", port)
	var conn *nats.Conn
	require.Eventually(t, func() bool {
		conn, err = nats.Connect(url, nats.Timeout(100*time.Millisecond), nats.ReconnectWait(100*time.Millisecond), nats.MaxReconnects(-1))
		return err == nil
	}, 5*time.Second, 20*time.Millisecond)
	defer conn.Close()
	js, err := conn.JetStream(nats.MaxWait(time.Second))
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, ensurePartitionedCollectorStream(ctx, js, 100, 1<<20))
	sub, err := openPartitionedCollectorConsumer(ctx, js, 0)
	require.NoError(t, err)
	received := make(chan string, 4)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			_ = consumePartitionedCollectorLoop(ctx, sub, 0, func(_ context.Context, envelope collectorEnvelope) error {
				received <- envelope.MessageID
				return nil
			})
			if !pause(ctx, 100*time.Millisecond) {
				return
			}
		}
	}()
	defer func() { cancel(); <-done }()
	ref := sourcestream.ExecutionRef{SourceID: 1, StreamID: 2, VersionID: 3, EntryID: "collect"}
	publish := func(i byte) string {
		raw := sourcestream.RawInput{MessageID: repo.StreamDurableRawMessageID(bytes.Repeat([]byte{i}, 16)), SourceID: 1, Plans: []sourcestream.ExecutionRef{ref}, Input: sourcestream.SourceInput{ResourceRef: "opcua:point", ReceivedAt: time.Now().UnixMilli(), Data: map[string]any{"recordId": strings.Repeat("00", 32), "value": i}}}
		batch, err := packDurableCollectorBatch([]sourcestream.RawInput{raw}, map[sourcestream.ExecutionRef]int{ref: 1}, 1<<20)
		require.NoError(t, err)
		require.NoError(t, publishPartitionedCollectorUntilAccepted(ctx, js, 1, partitionedCollectorPublication{partition: 0, batch: batch}))
		return batch.id
	}
	first := publish(1)
	select {
	case got := <-received:
		require.Equal(t, first, got)
	case <-time.After(5 * time.Second):
		t.Fatal("first message was not consumed")
	}
	require.Eventually(t, func() bool {
		info, err := js.StreamInfo(partitionedCollectorStream)
		return err == nil && info.State.Msgs == 0
	}, 5*time.Second, 20*time.Millisecond)
	for i, signal := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		require.NoError(t, server.Process.Signal(signal))
		_ = server.Wait()
		require.Eventually(t, func() bool { return !conn.IsConnected() }, 5*time.Second, 20*time.Millisecond)
		server = start()
		require.Eventually(t, conn.IsConnected, 10*time.Second, 50*time.Millisecond)
		next := publish(byte(i + 2))
		select {
		case got := <-received:
			require.Equal(t, next, got)
		case <-time.After(10 * time.Second):
			t.Fatalf("consumer did not resume after NATS restart with %v", signal)
		}
		require.Eventually(t, func() bool {
			info, err := js.StreamInfo(partitionedCollectorStream)
			return err == nil && info.State.Msgs == 0
		}, 5*time.Second, 20*time.Millisecond)
	}
}

func TestCollectorAckResponseLossDoesNotBlockPartition(t *testing.T) {
	for _, receivedByServer := range []bool{true, false} {
		t.Run(fmt.Sprintf("serverReceivedACK=%t", receivedByServer), func(t *testing.T) {
			testCollectorAckResponseLoss(t, receivedByServer)
		})
	}
}

func testCollectorAckResponseLoss(t *testing.T, receivedByServer bool) {
	conn, js := programTestNATS(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, ensurePartitionedCollectorStream(ctx, js, 100, 1<<20))
	sub, err := openPartitionedCollectorConsumer(ctx, js, 0)
	require.NoError(t, err)
	ref := sourcestream.ExecutionRef{SourceID: 1, StreamID: 2, VersionID: 3, EntryID: "collect"}
	raw := sourcestream.RawInput{MessageID: repo.StreamDurableRawMessageID(bytes.Repeat([]byte{1}, 16)), SourceID: 1, Plans: []sourcestream.ExecutionRef{ref}, Input: sourcestream.SourceInput{ResourceRef: "opcua:point", ReceivedAt: time.Now().UnixMilli(), Data: map[string]any{"recordId": strings.Repeat("00", 32)}}}
	batch, err := packDurableCollectorBatch([]sourcestream.RawInput{raw}, map[sourcestream.ExecutionRef]int{ref: 1}, 1<<20)
	require.NoError(t, err)
	require.NoError(t, publishPartitionedCollectorUntilAccepted(ctx, js, 1, partitionedCollectorPublication{partition: 0, batch: batch}))
	messages, err := sub.Fetch(1, nats.MaxWait(time.Second))
	require.NoError(t, err)
	require.Len(t, messages, 1)
	originalReply := messages[0].Reply
	blackhole, err := conn.Subscribe("test.ack.blackhole", func(message *nats.Msg) {
		if receivedByServer || !bytes.Equal(message.Data, []byte("+ACK")) {
			_ = conn.Publish(originalReply, message.Data)
		}
	})
	require.NoError(t, err)
	defer blackhole.Unsubscribe()
	require.NoError(t, conn.Flush())
	messages[0].Reply = "test.ack.blackhole"
	done := make(chan error, 1)
	go func() {
		done <- consumeSampleRawMessage(ctx, messages[0], func(*nats.Msg) (collectorEnvelope, error) { return collectorEnvelope{}, nil }, func(context.Context, collectorEnvelope) error { return nil })
	}()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(mappedBrokerTimeout + 2*time.Second):
		cancel()
		<-done
		t.Fatal("lost acknowledgement response blocked the partition")
	}
	if receivedByServer {
		require.Eventually(t, func() bool {
			info, err := js.StreamInfo(partitionedCollectorStream)
			return err == nil && info.State.Msgs == 0
		}, 5*time.Second, 20*time.Millisecond, "the original ACK reached JetStream")
	} else {
		redelivered, err := sub.Fetch(1, nats.MaxWait(3*time.Second))
		require.NoError(t, err)
		require.Len(t, redelivered, 1)
		envelope, err := decodePartitionedCollectorBatch(redelivered[0], 0)
		require.NoError(t, err)
		require.Equal(t, batch.id, envelope.MessageID)
		ackCtx, cancelAck := context.WithTimeout(ctx, time.Second)
		require.NoError(t, redelivered[0].AckSync(nats.Context(ackCtx)))
		cancelAck()
	}
	raw.MessageID = repo.StreamDurableRawMessageID(bytes.Repeat([]byte{2}, 16))
	next, err := packDurableCollectorBatch([]sourcestream.RawInput{raw}, map[sourcestream.ExecutionRef]int{ref: 1}, 1<<20)
	require.NoError(t, err)
	require.NoError(t, publishPartitionedCollectorUntilAccepted(ctx, js, 1, partitionedCollectorPublication{partition: 0, batch: next}))
	messages, err = sub.Fetch(1, nats.MaxWait(3*time.Second))
	require.NoError(t, err)
	require.Len(t, messages, 1)
	envelope, err := decodePartitionedCollectorBatch(messages[0], 0)
	require.NoError(t, err)
	require.Equal(t, next.id, envelope.MessageID)
	ackCtx, cancelAck := context.WithTimeout(ctx, time.Second)
	defer cancelAck()
	require.NoError(t, messages[0].AckSync(nats.Context(ackCtx)))
}
