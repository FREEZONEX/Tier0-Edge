package sourcestreamworker

import (
	"context"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"
)

func TestEventConsumerWaitsForFailedHeadAcrossOwnership(t *testing.T) {
	_, js := programTestNATS(t)
	const subject = "tier0.events.topic.a"
	_, err := js.AddStream(&nats.StreamConfig{Name: eventStream, Subjects: []string{"tier0.events.topic.*"}})
	require.NoError(t, err)
	sub, err := js.PullSubscribe("tier0.events.topic.*", eventConsumer, nats.BindStream(eventStream),
		nats.ManualAck(), nats.AckExplicit(), nats.MaxAckPending(notificationPublishPending))
	require.NoError(t, err)
	const last = notificationPublishPending + 4
	for i := 0; i < last; i++ {
		_, err := js.Publish(subject, []byte("test"))
		require.NoError(t, err)
	}
	// A previous owner left the first message in delayed redelivery. The new
	// owner can fill the entire prefetch window with later messages.
	head, err := sub.Fetch(1, nats.MaxWait(time.Second))
	require.NoError(t, err)
	require.NoError(t, head[0].NakWithDelay(350*time.Millisecond))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var executed []uint64
	worker := &Worker{js: js}
	worker.consumeOrderedEvents(ctx, sub, func(message *nats.Msg, _ *nats.MsgMetadata) bool {
		meta, e := message.Metadata()
		require.NoError(t, e)
		executed = append(executed, meta.Sequence.Stream)
		if meta.Sequence.Stream == 2 && meta.NumDelivered == 1 {
			require.NoError(t, message.NakWithDelay(250*time.Millisecond))
			return false
		}
		require.NoError(t, message.AckSync())
		if meta.Sequence.Stream == last {
			cancel()
		}
		return true
	})
	want := []uint64{1, 2}
	for seq := uint64(2); seq <= last; seq++ {
		want = append(want, seq)
	}
	require.Equal(t, want, executed)
	info, err := js.ConsumerInfo(eventStream, eventConsumer)
	require.NoError(t, err)
	require.EqualValues(t, last, info.AckFloor.Stream)
	require.Zero(t, info.NumAckPending)
}
