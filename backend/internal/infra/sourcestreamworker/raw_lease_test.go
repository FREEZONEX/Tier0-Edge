package sourcestreamworker

// 真实 JetStream 验证长批次续租不等于消费确认，停止续租后原输入仍能完整重投。
import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"
)

func TestRawLeaseRefreshNeverAcknowledgesPendingInputs(t *testing.T) {
	url := os.Getenv("TEST_SOURCE_NATS_URL")
	if url == "" {
		t.Skip("requires dedicated TEST_SOURCE_NATS_URL")
	}
	connection, err := nats.Connect(url)
	require.NoError(t, err)
	defer connection.Close()
	js, err := connection.JetStream()
	require.NoError(t, err)
	name := "LEASE_" + uuid.NewString()
	_, err = js.AddStream(&nats.StreamConfig{Name: name, Subjects: []string{name}, Storage: nats.FileStorage})
	require.NoError(t, err)
	defer js.DeleteStream(name)
	sub, err := js.PullSubscribe(name, "lease", nats.BindStream(name), nats.ManualAck(), nats.AckWait(600*time.Millisecond), nats.MaxAckPending(rawPullSize))
	require.NoError(t, err)
	for range rawPullSize {
		_, err = js.Publish(name, []byte(`{"input":"lease-regression"}`))
		require.NoError(t, err)
	}
	messages, err := sub.Fetch(rawPullSize, nats.MaxWait(3*time.Second))
	require.NoError(t, err)
	require.Len(t, messages, rawPullSize)
	stop := sync.OnceFunc(refreshRawLeases(context.Background(), messages, 50*time.Millisecond))
	defer stop()
	time.Sleep(1200 * time.Millisecond)
	_, err = sub.Fetch(1, nats.MaxWait(100*time.Millisecond))
	require.ErrorIs(t, err, nats.ErrTimeout, "all pending inputs remain leased")
	info, err := js.ConsumerInfo(name, "lease")
	require.NoError(t, err)
	require.Equal(t, rawPullSize, info.NumAckPending)
	require.Zero(t, info.AckFloor.Stream)
	stop()
	replayed, err := sub.Fetch(rawPullSize, nats.MaxWait(3*time.Second))
	require.NoError(t, err)
	require.Len(t, replayed, rawPullSize)
	for _, message := range replayed {
		metadata, err := message.Metadata()
		require.NoError(t, err)
		require.EqualValues(t, 2, metadata.NumDelivered)
		require.NoError(t, message.AckSync())
	}
}

func TestRawWindowCoalescesPendingAndArrivingInputsWithoutACK(t *testing.T) {
	url := os.Getenv("TEST_SOURCE_NATS_URL")
	if url == "" {
		t.Skip("requires dedicated TEST_SOURCE_NATS_URL")
	}
	connection, err := nats.Connect(url)
	require.NoError(t, err)
	defer connection.Close()
	js, err := connection.JetStream()
	require.NoError(t, err)
	name := "WINDOW_" + uuid.NewString()
	_, err = js.AddStream(&nats.StreamConfig{Name: name, Subjects: []string{name}, Storage: nats.FileStorage})
	require.NoError(t, err)
	defer js.DeleteStream(name)
	sub, err := js.PullSubscribe(name, "window", nats.BindStream(name), nats.ManualAck(), nats.AckWait(30*time.Second), nats.MaxAckPending(rawPullSize))
	require.NoError(t, err)
	for range 2 {
		_, err = js.Publish(name, []byte(`{"input":"already-pending"}`))
		require.NoError(t, err)
	}
	type outcome struct {
		messages []*nats.Msg
		err      error
	}
	result := make(chan outcome, 1)
	go func() {
		messages, err := fetchRawWindow(context.Background(), sub, 3*time.Second, rawPullSize)
		result <- outcome{messages, err}
	}()
	require.Eventually(t, func() bool {
		info, err := js.ConsumerInfo(name, "window")
		return err == nil && info.NumAckPending == 2
	}, time.Second, 5*time.Millisecond)
	_, err = js.Publish(name, []byte(`{"input":"arrived-during-window"}`))
	require.NoError(t, err)
	got := <-result
	require.NoError(t, got.err)
	require.Len(t, got.messages, 3, "pending inputs must not make this pull return before collecting new arrivals")
	info, err := js.ConsumerInfo(name, "window")
	require.NoError(t, err)
	require.Zero(t, info.AckFloor.Stream)
	for i, message := range got.messages {
		metadata, err := message.Metadata()
		require.NoError(t, err)
		require.EqualValues(t, i+1, metadata.Sequence.Stream)
		require.NoError(t, message.AckSync())
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		messages, err := fetchRawWindow(ctx, sub, 5*time.Second, rawPullSize)
		result <- outcome{messages, err}
	}()
	cancel()
	select {
	case stopped := <-result:
		require.Empty(t, stopped.messages)
		require.ErrorIs(t, stopped.err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("worker cancellation did not interrupt the coalescing pull")
	}
}

func TestCommittedRawAcknowledgesWindowWithRealJetStream(t *testing.T) {
	url := os.Getenv("TEST_SOURCE_NATS_URL")
	if url == "" {
		t.Skip("requires dedicated TEST_SOURCE_NATS_URL")
	}
	conn, err := nats.Connect(url)
	require.NoError(t, err)
	defer conn.Close()
	js, err := conn.JetStream()
	require.NoError(t, err)
	name := "ACK_WINDOW_" + uuid.NewString()
	_, err = js.AddStream(&nats.StreamConfig{Name: name, Subjects: []string{name}, Storage: nats.FileStorage})
	require.NoError(t, err)
	defer js.DeleteStream(name)
	sub, err := js.PullSubscribe(name, "window", nats.BindStream(name), nats.ManualAck(), nats.AckExplicit())
	require.NoError(t, err)
	for range rawPullSize {
		_, err = js.Publish(name, []byte("sample"))
		require.NoError(t, err)
	}
	messages, err := sub.Fetch(rawPullSize, nats.MaxWait(3*time.Second))
	require.NoError(t, err)
	require.Len(t, messages, rawPullSize)
	worker := Worker{connection: conn}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	worker.confirmCommittedRaw(canceled, messages)
	info, err := js.ConsumerInfo(name, "window")
	require.NoError(t, err)
	require.Equal(t, rawPullSize, info.NumAckPending)
	worker.confirmCommittedRaw(context.Background(), messages)
	require.Eventually(t, func() bool {
		info, err := js.ConsumerInfo(name, "window")
		return err == nil && info.NumAckPending == 0 && info.AckFloor.Stream == rawPullSize
	}, 3*time.Second, 10*time.Millisecond)
}
