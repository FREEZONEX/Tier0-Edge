package sourcestreamworker

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"backend/internal/domain/sourcestream"
	"backend/internal/repo"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"
)

func TestPrepareDurableCollectorWindowsKeepsAllOrFallsBack(t *testing.T) {
	ref := sourcestream.ExecutionRef{SourceID: 1, StreamID: 2, VersionID: 3, EntryID: "collect"}
	next := ref
	next.VersionID = 4
	now := time.Now()
	raws := make([]sourcestream.RawInput, 5)
	for i := range raws {
		raws[i] = sourcestream.RawInput{MessageID: repo.StreamRawMessageID(bytes.Repeat([]byte{byte(i + 1)}, 16), now.Add(time.Hour)), SourceID: 1, Plans: []sourcestream.ExecutionRef{ref}, Input: sourcestream.SourceInput{ResourceRef: "opcua:point", ReceivedAt: now.UnixMilli(), Data: i}}
	}
	raws[4].Plans = []sourcestream.ExecutionRef{next}
	limits := map[sourcestream.ExecutionRef]int{ref: 2, next: 2}
	batches, ok := prepareDurableCollectorWindows(raws, limits, 1<<20)
	require.True(t, ok)
	require.Len(t, batches, 3)
	require.Equal(t, []int{2, 2, 1}, []int{batches[0].members, batches[1].members, batches[2].members})
	replay, ok := prepareDurableCollectorWindows(raws, limits, 1<<20)
	require.True(t, ok)
	for i := range batches {
		require.Equal(t, batches[i].id, replay[i].id)
	}
	_, ok = prepareDurableCollectorWindows(raws, map[sourcestream.ExecutionRef]int{ref: 2}, 1<<20)
	require.False(t, ok, "mixed supported and unsupported plans must stay on the old path")
	raws[4].Input.DeliveryID = "external"
	_, ok = prepareDurableCollectorWindows(raws, limits, 1<<20)
	require.False(t, ok)
}

func TestPublishDurableCollectorRequiresBrokerAcceptance(t *testing.T) {
	_, js := programTestNATS(t)
	ctx := t.Context()
	require.NoError(t, ensureDurableCollectorStream(ctx, js, 1, 1<<20))
	ref := sourcestream.ExecutionRef{SourceID: 1, StreamID: 2, VersionID: 3, EntryID: "collect"}
	batchFor := func(i byte) mappedPublication {
		raw := sourcestream.RawInput{MessageID: repo.StreamDurableRawMessageID(bytes.Repeat([]byte{i}, 16)), SourceID: 1, Plans: []sourcestream.ExecutionRef{ref}, Input: sourcestream.SourceInput{ResourceRef: "opcua:a", ReceivedAt: time.Now().UnixMilli(), Data: i}}
		batch, err := packDurableCollectorBatch([]sourcestream.RawInput{raw}, map[sourcestream.ExecutionRef]int{ref: 1}, 1<<20)
		require.NoError(t, err)
		return batch
	}
	first, second := batchFor(1), batchFor(2)
	ack, err := publishDurableCollectorBatch(ctx, js, 1, first)
	require.NoError(t, err)
	require.False(t, ack.Duplicate)
	replay, err := publishDurableCollectorBatch(ctx, js, 1, first)
	require.NoError(t, err)
	require.True(t, replay.Duplicate)
	require.Equal(t, ack.Sequence, replay.Sequence)
	_, err = publishDurableCollectorBatch(ctx, js, 1, second)
	require.Error(t, err, "a full durable queue must not report acceptance")
	var full *nats.APIError
	require.ErrorAs(t, err, &full)
	require.Equal(t, 503, full.Code)
	info, err := js.StreamInfo(durableCollectorStream)
	require.NoError(t, err)
	require.EqualValues(t, 1, info.State.Msgs)
	_, err = publishDurableCollectorBatch(ctx, js, 2, first)
	require.ErrorIs(t, err, repo.ErrInvalidArgument)
	published := make(chan error, 1)
	go func() { published <- publishDurableCollectorUntilAccepted(ctx, js, 1, second) }()
	select {
	case err := <-published:
		t.Fatalf("full queue must apply backpressure, got %v", err)
	case <-time.After(250 * time.Millisecond):
	}
	sub, err := openDurableCollectorConsumer(ctx, js)
	require.NoError(t, err)
	messages, err := sub.Fetch(1, nats.MaxWait(time.Second))
	require.NoError(t, err)
	require.NoError(t, messages[0].AckSync())
	select {
	case err := <-published:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("sender did not resume after queue space became available")
	}
	stalled, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, publishDurableCollectorUntilAccepted(stalled, js, 1, batchFor(3)), context.DeadlineExceeded)
	info, err = js.StreamInfo(durableCollectorStream)
	require.NoError(t, err)
	require.EqualValues(t, 1, info.State.Msgs)
}

func TestDurableCollectorConsumerRetriesInOrder(t *testing.T) {
	_, js := programTestNATS(t)
	require.NoError(t, ensureDurableCollectorStream(t.Context(), js, 10, 1<<20))
	sub, err := openDurableCollectorConsumer(t.Context(), js)
	require.NoError(t, err)
	ref := sourcestream.ExecutionRef{SourceID: 1, StreamID: 2, VersionID: 3, EntryID: "collect"}
	var ids []string
	for i := 1; i <= 2; i++ {
		raw := sourcestream.RawInput{MessageID: repo.StreamDurableRawMessageID(bytes.Repeat([]byte{byte(i)}, 16)), SourceID: 1, Plans: []sourcestream.ExecutionRef{ref}, Input: sourcestream.SourceInput{ResourceRef: "opcua:a", ReceivedAt: time.Now().UnixMilli(), Data: i}}
		batch, err := packDurableCollectorBatch([]sourcestream.RawInput{raw}, map[sourcestream.ExecutionRef]int{ref: 1}, 1<<20)
		require.NoError(t, err)
		ids = append(ids, batch.id)
		_, err = js.Publish(durableCollectorSubjectPrefix+"1", batch.data, nats.MsgId(batch.id))
		require.NoError(t, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	seen := make(chan string, 3)
	done := make(chan error, 1)
	go func() {
		count := 0
		done <- consumeDurableCollectorLoop(ctx, sub, func(_ context.Context, batch collectorEnvelope) error {
			seen <- batch.MessageID
			count++
			if count == 1 {
				return errors.New("retry")
			}
			return nil
		})
	}()
	for _, expected := range []string{ids[0], ids[0], ids[1]} {
		select {
		case got := <-seen:
			require.Equal(t, expected, got)
		case <-time.After(5 * time.Second):
			t.Fatal("consumer did not retry the head before the next input")
		}
	}
	require.Eventually(t, func() bool {
		info, err := js.StreamInfo(durableCollectorStream)
		return err == nil && info.State.Msgs == 0
	}, 2*time.Second, 10*time.Millisecond)
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	info, err := js.ConsumerInfo(durableCollectorStream, durableCollectorConsumer)
	require.NoError(t, err)
	config := info.Config
	config.MaxDeliver = 3
	_, err = js.UpdateConsumer(durableCollectorStream, &config)
	require.NoError(t, err)
	_, err = openDurableCollectorConsumer(t.Context(), js)
	require.ErrorIs(t, err, repo.ErrConflict)
	info, err = js.ConsumerInfo(durableCollectorStream, durableCollectorConsumer)
	require.NoError(t, err)
	require.Equal(t, 3, info.Config.MaxDeliver)
}

func TestEnsureDurableCollectorStreamPreservesExistingConfiguration(t *testing.T) {
	_, js := programTestNATS(t)
	ctx := t.Context()
	require.NoError(t, ensureDurableCollectorStream(ctx, js, 2, 1<<20))
	require.NoError(t, ensureDurableCollectorStream(ctx, js, 2, 1<<20))
	_, err := js.Publish(durableCollectorSubjectPrefix+"1", []byte("retained"))
	require.NoError(t, err)
	info, err := js.StreamInfo(durableCollectorStream)
	require.NoError(t, err)
	require.Equal(t, nats.WorkQueuePolicy, info.Config.Retention)
	require.Equal(t, nats.DiscardNew, info.Config.Discard)
	require.EqualValues(t, 1, info.State.Msgs)
	require.ErrorIs(t, ensureDurableCollectorStream(ctx, js, 3, 1<<20), repo.ErrConflict)
	after, err := js.StreamInfo(durableCollectorStream)
	require.NoError(t, err)
	require.Equal(t, info.Config, after.Config)
	require.EqualValues(t, 1, after.State.Msgs)
	legacy, err := js.StreamInfo("TEST_RAW")
	require.NoError(t, err)
	require.Equal(t, nats.LimitsPolicy, legacy.Config.Retention)
}

func TestDurableCollectorAcknowledgesOnlyAfterCommit(t *testing.T) {
	_, js := programTestNATS(t)
	config, err := sampleRawStreamConfig("SAMPLE_RAW", durableCollectorSubjectPrefix+"*", 10, 1<<20)
	require.NoError(t, err)
	_, err = js.AddStream(&config)
	require.NoError(t, err)
	_, err = js.AddConsumer(config.Name, &nats.ConsumerConfig{Durable: "sample", AckPolicy: nats.AckExplicitPolicy, AckWait: 2 * time.Second})
	require.NoError(t, err)
	sub, err := js.PullSubscribe(config.Subjects[0], "sample", nats.Bind(config.Name, "sample"))
	require.NoError(t, err)
	ref := sourcestream.ExecutionRef{SourceID: 1, StreamID: 2, VersionID: 3, EntryID: "collect"}
	raw := sourcestream.RawInput{MessageID: repo.StreamDurableRawMessageID(bytes.Repeat([]byte{1}, 16)), SourceID: 1, Plans: []sourcestream.ExecutionRef{ref}, Input: sourcestream.SourceInput{ResourceRef: "opcua:a", ReceivedAt: time.Now().UnixMilli(), Data: 1}}
	batch, err := packDurableCollectorBatch([]sourcestream.RawInput{raw}, map[sourcestream.ExecutionRef]int{ref: 1}, 1<<20)
	require.NoError(t, err)
	_, err = js.Publish(durableCollectorSubjectPrefix+"1", batch.data, nats.MsgId(batch.id))
	require.NoError(t, err)
	fetch := func() *nats.Msg {
		messages, err := sub.Fetch(1, nats.MaxWait(3*time.Second))
		require.NoError(t, err)
		return messages[0]
	}
	failure := errors.New("database unavailable")
	calls := 0
	process := func(_ context.Context, envelope collectorEnvelope) error {
		calls++
		require.Equal(t, batch.id, envelope.MessageID)
		if calls == 1 {
			return failure
		}
		return nil
	}
	require.ErrorIs(t, consumeDurableCollectorMessage(t.Context(), fetch(), process), failure)
	info, err := js.StreamInfo(config.Name)
	require.NoError(t, err)
	require.EqualValues(t, 1, info.State.Msgs)
	require.NoError(t, consumeDurableCollectorMessage(t.Context(), fetch(), process))
	require.Equal(t, 2, calls)
	require.Eventually(t, func() bool {
		info, err := js.StreamInfo(config.Name)
		return err == nil && info.State.Msgs == 0
	}, time.Second, 10*time.Millisecond)
}

func TestDurableCollectorEnvelopeIdentityAndIsolation(t *testing.T) {
	ref := sourcestream.ExecutionRef{SourceID: 1, StreamID: 2, VersionID: 3, EntryID: "collect", SourceRevision: 1}
	policy := map[sourcestream.ExecutionRef]int{ref: 2}
	raws := make([]sourcestream.RawInput, 2)
	for i := range raws {
		raws[i] = sourcestream.RawInput{MessageID: repo.StreamDurableRawMessageID(bytes.Repeat([]byte{byte(i + 1)}, 16)), SourceID: 1, Plans: []sourcestream.ExecutionRef{ref}, Input: sourcestream.SourceInput{ResourceRef: "opcua:a", ReceivedAt: time.Now().UnixMilli(), Data: i}}
	}
	pack := func() (mappedPublication, error) { return packDurableCollectorBatch(raws, policy, 1<<20) }
	message, err := pack()
	require.NoError(t, err)
	require.True(t, repo.IsDurableRawMessageID(message.id))
	require.True(t, message.deadline.IsZero())
	again, err := pack()
	require.NoError(t, err)
	require.Equal(t, message.id, again.id)
	raws[0].Input.Data = "changed"
	again, err = pack()
	require.NoError(t, err)
	require.Equal(t, message.id, again.id, "changed input must reuse the identity so the receipt detects a conflict")
	require.NotEqual(t, message.data, again.data)
	wire := nats.NewMsg(durableCollectorSubjectPrefix + "1")
	wire.Data = message.data
	wire.Header.Set(nats.MsgIdHdr, message.id)
	decoded, err := decodeDurableCollectorBatch(wire)
	require.NoError(t, err)
	require.Len(t, decoded.Members, 2)
	_, err = decodeCollectorBatch(wire)
	require.ErrorIs(t, err, repo.ErrInvalidArgument)
	wire.Subject = "tier0.raw.source.1"
	_, err = decodeDurableCollectorBatch(wire)
	require.ErrorIs(t, err, repo.ErrInvalidArgument)
	wire.Subject = durableCollectorSubjectPrefix + "1"
	wire.Header.Set(nats.MsgIdHdr, "other")
	_, err = decodeDurableCollectorBatch(wire)
	require.ErrorIs(t, err, repo.ErrInvalidArgument)

	original := raws[1].MessageID
	raws[1].MessageID = raws[0].MessageID
	_, err = pack()
	require.ErrorIs(t, err, repo.ErrInvalidArgument)
	raws[1].MessageID = repo.StreamRawMessageID(bytes.Repeat([]byte{2}, 16), time.Now().Add(time.Hour))
	_, err = pack()
	require.ErrorIs(t, err, repo.ErrInvalidArgument)
	raws[1].MessageID = original
	_, err = packDurableCollectorBatch(raws, policy, 256)
	require.ErrorIs(t, err, repo.ErrInvalidArgument)
	_, err = packDurableCollectorBatch(raws, map[sourcestream.ExecutionRef]int{ref: 1}, 1<<20)
	require.ErrorIs(t, err, repo.ErrInvalidArgument)
}
