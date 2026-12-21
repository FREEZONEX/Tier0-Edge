package sourcestreamworker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"backend/internal/domain/sourcestream"
	"backend/internal/repo"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"
)

func TestPreparePartitionedCollectorWindowsPreservesPointOrder(t *testing.T) {
	ref := sourcestream.ExecutionRef{SourceID: 1, StreamID: 2, VersionID: 3, EntryID: "collect"}
	now := time.Now()
	ids := []string{strings.Repeat("00", 32), strings.Repeat("01", 32), strings.Repeat("00", 32)}
	raws := make([]sourcestream.RawInput, len(ids))
	for i, id := range ids {
		raws[i] = sourcestream.RawInput{MessageID: repo.StreamRawMessageID(bytes.Repeat([]byte{byte(i + 1)}, 16), now.Add(time.Hour)), SourceID: 1, Plans: []sourcestream.ExecutionRef{ref}, Input: sourcestream.SourceInput{ResourceRef: "opcua:point", ReceivedAt: now.UnixMilli() + int64(i), Data: map[string]any{"recordId": id, "value": i}}}
	}
	standard := map[sourcestream.ExecutionRef]int{ref: 10}
	eligible := map[sourcestream.ExecutionRef]bool{ref: true}
	batches, ok := preparePartitionedCollectorWindows(raws, standard, eligible, 1<<20, false)
	require.True(t, ok)
	require.Len(t, batches, 2)
	require.Equal(t, 0, batches[0].partition)
	require.Equal(t, 2, batches[0].batch.members)
	require.Equal(t, 1, batches[1].partition)
	subject, err := partitionedCollectorSubject(0, 1)
	require.NoError(t, err)
	message := nats.NewMsg(subject)
	message.Data = batches[0].batch.data
	message.Header.Set(nats.MsgIdHdr, batches[0].batch.id)
	decoded, err := decodePartitionedCollectorBatch(message, 0)
	require.NoError(t, err)
	var first, second struct {
		Value int `json:"value"`
	}
	require.NoError(t, json.Unmarshal(decoded.Members[0].Input.Data, &first))
	require.NoError(t, json.Unmarshal(decoded.Members[1].Input.Data, &second))
	require.Equal(t, []int{0, 2}, []int{first.Value, second.Value})
	_, ok = preparePartitionedCollectorWindows(raws, standard, nil, 1<<20, false)
	require.False(t, ok)
	raws[1].Input.Data = map[string]any{"value": 1}
	_, ok = preparePartitionedCollectorWindows(raws, standard, eligible, 1<<20, false)
	require.False(t, ok, "one missing point identity must fall back the entire window")
}

func TestPartitionedPublicationIsolatesLanesAndFencesFailures(t *testing.T) {
	failure := errors.New("failed first partition")
	started := make(chan string, 3)
	release := make(chan struct{})
	batches := []partitionedCollectorPublication{
		{partition: 0, batch: mappedPublication{id: "first"}},
		{partition: 0, batch: mappedPublication{id: "second"}},
		{partition: 1, batch: mappedPublication{id: "other"}},
	}
	done := make(chan error, 1)
	go func() {
		done <- publishPartitionedCollectorWindows(t.Context(), batches, func(ctx context.Context, batch partitionedCollectorPublication) error {
			started <- batch.batch.id
			if batch.batch.id == "first" {
				<-release
				return failure
			}
			return nil
		})
	}()
	seen := map[string]bool{}
	for range 2 {
		select {
		case id := <-started:
			seen[id] = true
		case <-time.After(5 * time.Second):
			close(release)
			t.Fatal("independent partition did not publish")
		}
	}
	close(release)
	require.ErrorIs(t, <-done, failure)
	require.Equal(t, map[string]bool{"first": true, "other": true}, seen)
	select {
	case id := <-started:
		t.Fatalf("later batch in failed partition was published: %s", id)
	default:
	}
}

func TestPartitionedLookaheadDoesNotClaimOrSkipHead(t *testing.T) {
	conn, js := programTestNATS(t)
	ctx := t.Context()
	require.NoError(t, ensurePartitionedCollectorStream(ctx, js, 100, 1<<20))
	sub, err := openPartitionedCollectorConsumer(ctx, js, 0)
	require.NoError(t, err)
	batchFor := func(source int64, partition int, value byte) partitionedCollectorPublication {
		ref := sourcestream.ExecutionRef{SourceID: source, StreamID: 2, VersionID: 3, EntryID: "collect"}
		raw := sourcestream.RawInput{MessageID: repo.StreamDurableRawMessageID(bytes.Repeat([]byte{value}, 16)), SourceID: source, Plans: []sourcestream.ExecutionRef{ref}, Input: sourcestream.SourceInput{ResourceRef: "opcua:point", ReceivedAt: time.Now().UnixMilli(), Data: map[string]any{"recordId": fmt.Sprintf("%02x%062x", partition, value), "value": value}}}
		batch, err := packDurableCollectorBatch([]sourcestream.RawInput{raw}, map[sourcestream.ExecutionRef]int{ref: 1}, 1<<20)
		require.NoError(t, err)
		return partitionedCollectorPublication{partition: partition, batch: batch}
	}
	first, unrelated, second, boundary := batchFor(1, 0, 1), batchFor(1, 1, 2), batchFor(1, 0, 3), batchFor(2, 0, 4)
	for _, item := range []struct {
		source int64
		batch  partitionedCollectorPublication
	}{{1, first}, {1, unrelated}, {1, second}, {2, boundary}} {
		require.NoError(t, publishPartitionedCollectorUntilAccepted(ctx, js, item.source, item.batch))
	}
	heads, err := sub.Fetch(1, nats.MaxWait(time.Second))
	require.NoError(t, err)
	modern, err := jetstream.New(conn)
	require.NoError(t, err)
	stream, err := modern.Stream(ctx, partitionedCollectorStream)
	require.NoError(t, err)
	group, err := peekPartitionedCollectorBatches(ctx, stream, heads[0], 0)
	require.NoError(t, err)
	require.Len(t, group, 2)
	require.Equal(t, first.batch.id, group[0].MessageID)
	require.Equal(t, second.batch.id, group[1].MessageID)
	_, err = sub.Fetch(1, nats.MaxWait(100*time.Millisecond))
	require.ErrorIs(t, err, nats.ErrTimeout, "lookahead must not claim the successor")
	require.NoError(t, heads[0].NakWithDelay(100*time.Millisecond))
	replayed, err := sub.Fetch(1, nats.MaxWait(2*time.Second))
	require.NoError(t, err)
	require.Equal(t, first.batch.id, replayed[0].Header.Get(nats.MsgIdHdr))
	require.NoError(t, replayed[0].AckSync())
	next, err := sub.Fetch(1, nats.MaxWait(time.Second))
	require.NoError(t, err)
	require.Equal(t, second.batch.id, next[0].Header.Get(nats.MsgIdHdr))
}

func TestPartitionedLookaheadReadsStoredSuccessorAfterHeadFetch(t *testing.T) {
	conn, js := programTestNATS(t)
	ctx := t.Context()
	require.NoError(t, ensurePartitionedCollectorStream(ctx, js, 100, 1<<20))
	sub, err := openPartitionedCollectorConsumer(ctx, js, 0)
	require.NoError(t, err)
	ref := sourcestream.ExecutionRef{SourceID: 1, StreamID: 2, VersionID: 3, EntryID: "collect"}
	publish := func(value byte) partitionedCollectorPublication {
		raw := sourcestream.RawInput{MessageID: repo.StreamDurableRawMessageID(bytes.Repeat([]byte{value}, 16)), SourceID: 1, Plans: []sourcestream.ExecutionRef{ref}, Input: sourcestream.SourceInput{ResourceRef: "opcua:point", ReceivedAt: time.Now().UnixMilli(), Data: map[string]any{"recordId": fmt.Sprintf("%02x%062x", 0, value), "value": value}}}
		batch, err := packDurableCollectorBatch([]sourcestream.RawInput{raw}, map[sourcestream.ExecutionRef]int{ref: 1}, 1<<20)
		require.NoError(t, err)
		publication := partitionedCollectorPublication{partition: 0, batch: batch}
		require.NoError(t, publishPartitionedCollectorUntilAccepted(ctx, js, 1, publication))
		return publication
	}
	first := publish(1)
	heads, err := sub.Fetch(1, nats.MaxWait(time.Second))
	require.NoError(t, err)
	second := publish(2)
	modern, err := jetstream.New(conn)
	require.NoError(t, err)
	stream, err := modern.Stream(ctx, partitionedCollectorStream)
	require.NoError(t, err)
	group, err := peekPartitionedCollectorBatches(ctx, stream, heads[0], 0)
	require.NoError(t, err)
	require.Len(t, group, 2)
	require.Equal(t, first.batch.id, group[0].MessageID)
	require.Equal(t, second.batch.id, group[1].MessageID)
}

func TestPartitionedLookaheadSkipsOtherSources(t *testing.T) {
	conn, js := programTestNATS(t)
	ctx := t.Context()
	require.NoError(t, ensurePartitionedCollectorStream(ctx, js, 100, 1<<20))
	sub, err := openPartitionedCollectorConsumer(ctx, js, 0)
	require.NoError(t, err)
	batchFor := func(source int64, value byte) partitionedCollectorPublication {
		ref := sourcestream.ExecutionRef{SourceID: source, StreamID: 2, VersionID: 3, EntryID: "collect"}
		raw := sourcestream.RawInput{MessageID: repo.StreamDurableRawMessageID(bytes.Repeat([]byte{value}, 16)), SourceID: source, Plans: []sourcestream.ExecutionRef{ref}, Input: sourcestream.SourceInput{ResourceRef: "opcua:point", ReceivedAt: time.Now().UnixMilli(), Data: map[string]any{"recordId": fmt.Sprintf("%02x%062x", 0, value), "value": value}}}
		batch, err := packDurableCollectorBatch([]sourcestream.RawInput{raw}, map[sourcestream.ExecutionRef]int{ref: 1}, 1<<20)
		require.NoError(t, err)
		publication := partitionedCollectorPublication{partition: 0, batch: batch}
		require.NoError(t, publishPartitionedCollectorUntilAccepted(ctx, js, source, publication))
		return publication
	}
	first, other, second := batchFor(1, 1), batchFor(2, 2), batchFor(1, 3)
	heads, err := sub.Fetch(1, nats.MaxWait(time.Second))
	require.NoError(t, err)
	modern, err := jetstream.New(conn)
	require.NoError(t, err)
	stream, err := modern.Stream(ctx, partitionedCollectorStream)
	require.NoError(t, err)
	group, err := peekPartitionedCollectorBatches(ctx, stream, heads[0], 0)
	require.NoError(t, err)
	require.Len(t, group, 2)
	require.Equal(t, first.batch.id, group[0].MessageID)
	require.Equal(t, second.batch.id, group[1].MessageID)
	require.NotEqual(t, other.batch.id, group[1].MessageID)
}

func TestPartitionedLookaheadDoesNotOvertakeSamePointInOtherStream(t *testing.T) {
	conn, js := programTestNATS(t)
	ctx := t.Context()
	require.NoError(t, ensurePartitionedCollectorStream(ctx, js, 100, 1<<20))
	sub, err := openPartitionedCollectorConsumer(ctx, js, 0)
	require.NoError(t, err)
	publish := func(value byte, streamID int64, point string) string {
		ref := sourcestream.ExecutionRef{SourceID: 1, StreamID: streamID, VersionID: 3, EntryID: "collect"}
		raw := sourcestream.RawInput{MessageID: repo.StreamDurableRawMessageID(bytes.Repeat([]byte{value}, 16)), SourceID: 1, Plans: []sourcestream.ExecutionRef{ref}, Input: sourcestream.SourceInput{ResourceRef: "opcua:point", ReceivedAt: time.Now().UnixMilli(), Data: map[string]any{"recordId": point, "value": value}}}
		batch, err := packDurableCollectorBatch([]sourcestream.RawInput{raw}, map[sourcestream.ExecutionRef]int{ref: 1}, 1<<20)
		require.NoError(t, err)
		require.NoError(t, publishPartitionedCollectorUntilAccepted(ctx, js, 1, partitionedCollectorPublication{partition: 0, batch: batch}))
		return batch.id
	}
	first := publish(1, 2, strings.Repeat("00", 32))
	publish(2, 4, "40"+strings.Repeat("00", 31))
	publish(3, 2, "40"+strings.Repeat("00", 31))
	heads, err := sub.Fetch(1, nats.MaxWait(time.Second))
	require.NoError(t, err)
	modern, err := jetstream.New(conn)
	require.NoError(t, err)
	stream, err := modern.Stream(ctx, partitionedCollectorStream)
	require.NoError(t, err)
	group, err := peekPartitionedCollectorBatches(ctx, stream, heads[0], 0)
	require.NoError(t, err)
	require.Len(t, group, 1)
	require.Equal(t, first, group[0].MessageID)
}

func TestPartitionedCollectorDrainsReadyMessagesWithoutWaitingForMore(t *testing.T) {
	_, js := programTestNATS(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	require.NoError(t, ensurePartitionedCollectorStream(ctx, js, 10, 1<<20))
	sub, err := openPartitionedCollectorConsumer(ctx, js, 0)
	require.NoError(t, err)
	ref := sourcestream.ExecutionRef{SourceID: 1, StreamID: 2, VersionID: 3, EntryID: "collect"}
	var want []string
	for i := byte(1); i <= 2; i++ {
		raw := sourcestream.RawInput{
			MessageID: repo.StreamDurableRawMessageID(bytes.Repeat([]byte{i}, 16)),
			SourceID:  1, Plans: []sourcestream.ExecutionRef{ref},
			Input: sourcestream.SourceInput{ResourceRef: "opcua:point", ReceivedAt: time.Now().UnixMilli(),
				Data: map[string]any{"recordId": strings.Repeat("00", 32), "value": i}},
		}
		batch, err := packDurableCollectorBatch([]sourcestream.RawInput{raw}, map[sourcestream.ExecutionRef]int{ref: 1}, 1<<20)
		require.NoError(t, err)
		require.NoError(t, publishPartitionedCollectorUntilAccepted(ctx, js, 1, partitionedCollectorPublication{partition: 0, batch: batch}))
		want = append(want, batch.id)
	}

	// Both envelopes must clear before the next two-second polling round.
	var got []string
	done := make(chan error, 1)
	go func() {
		done <- consumePartitionedCollectorLoop(ctx, sub, 0, func(_ context.Context, batch collectorEnvelope) error {
			got = append(got, batch.MessageID)
			return nil
		})
	}()
	defer func() {
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
		require.Equal(t, want, got)
	}()
	require.Eventually(t, func() bool {
		info, err := js.StreamInfo(partitionedCollectorStream)
		return err == nil && info.State.Msgs == 0
	}, 2*time.Second, 20*time.Millisecond)
}

func TestPartitionedGroupedConsumerRetriesHeadAndAcknowledgesInOrder(t *testing.T) {
	conn, js := programTestNATS(t)
	ctx := t.Context()
	require.NoError(t, ensurePartitionedCollectorStream(ctx, js, 100, 1<<20))
	sub, err := openPartitionedCollectorConsumer(ctx, js, 0)
	require.NoError(t, err)
	ref := sourcestream.ExecutionRef{SourceID: 1, StreamID: 2, VersionID: 3, EntryID: "collect"}
	ids := make([]string, 3)
	for i := range ids {
		raw := sourcestream.RawInput{MessageID: repo.StreamDurableRawMessageID(bytes.Repeat([]byte{byte(i + 1)}, 16)), SourceID: 1, Plans: []sourcestream.ExecutionRef{ref}, Input: sourcestream.SourceInput{ResourceRef: "opcua:point", ReceivedAt: time.Now().UnixMilli(), Data: map[string]any{"recordId": strings.Repeat("00", 32), "value": i}}}
		batch, err := packDurableCollectorBatch([]sourcestream.RawInput{raw}, map[sourcestream.ExecutionRef]int{ref: 1}, 1<<20)
		require.NoError(t, err)
		ids[i] = batch.id
		require.NoError(t, publishPartitionedCollectorUntilAccepted(ctx, js, 1, partitionedCollectorPublication{partition: 0, batch: batch}))
	}
	modern, err := jetstream.New(conn)
	require.NoError(t, err)
	stream, err := modern.Stream(ctx, partitionedCollectorStream)
	require.NoError(t, err)
	failure := errors.New("transaction failed")
	attempts, singles := 0, []string{}
	process := func(_ context.Context, batch collectorEnvelope) error {
		singles = append(singles, batch.MessageID)
		return nil
	}
	group := func(_ context.Context, batches []collectorEnvelope) error {
		attempts++
		require.Len(t, batches, 3)
		for i := range batches {
			require.Equal(t, ids[i], batches[i].MessageID)
		}
		if attempts == 1 {
			return failure
		}
		return nil
	}
	committed := map[string][32]byte{}
	head, err := sub.Fetch(1, nats.MaxWait(time.Second))
	require.NoError(t, err)
	require.ErrorIs(t, consumePartitionedCollectorMessageWithLookahead(ctx, head[0], 0, stream, committed, process, group), failure)
	replayed, err := sub.Fetch(1, nats.MaxWait(3*time.Second))
	require.NoError(t, err)
	require.Equal(t, ids[0], replayed[0].Header.Get(nats.MsgIdHdr))
	require.NoError(t, consumePartitionedCollectorMessageWithLookahead(ctx, replayed[0], 0, stream, committed, process, group))
	for i := 1; i < len(ids); i++ {
		next, err := sub.Fetch(1, nats.MaxWait(time.Second))
		require.NoError(t, err)
		require.Equal(t, ids[i], next[0].Header.Get(nats.MsgIdHdr))
		if i == 1 {
			altered := bytes.Replace(next[0].Data, []byte(`"value":1`), []byte(`"value":9`), 1)
			require.NotEqual(t, next[0].Data, altered)
			next[0].Data = altered
		}
		require.NoError(t, consumePartitionedCollectorMessageWithLookahead(ctx, next[0], 0, stream, committed, process, group))
	}
	require.Equal(t, 2, attempts)
	require.Equal(t, ids[1:2], singles, "changed contents must use the durable receipt check")
	info, err := js.StreamInfo(partitionedCollectorStream)
	require.NoError(t, err)
	require.Zero(t, info.State.Msgs)
}

func TestPartitionedGroupedConsumerRecoversAfterLostAck(t *testing.T) {
	conn, js := programTestNATS(t)
	ctx := t.Context()
	require.NoError(t, ensurePartitionedCollectorStream(ctx, js, 100, 1<<20))
	sub, err := openPartitionedCollectorConsumer(ctx, js, 0)
	require.NoError(t, err)
	info, err := js.ConsumerInfo(partitionedCollectorStream, "tier0-sample-shard-v2-0-v1")
	require.NoError(t, err)
	config := info.Config
	config.AckWait = 500 * time.Millisecond
	_, err = js.UpdateConsumer(partitionedCollectorStream, &config)
	require.NoError(t, err)
	ref := sourcestream.ExecutionRef{SourceID: 1, StreamID: 2, VersionID: 3, EntryID: "collect"}
	ids := make([]string, 2)
	for i := range ids {
		raw := sourcestream.RawInput{MessageID: repo.StreamDurableRawMessageID(bytes.Repeat([]byte{byte(i + 1)}, 16)), SourceID: 1, Plans: []sourcestream.ExecutionRef{ref}, Input: sourcestream.SourceInput{ResourceRef: "opcua:point", ReceivedAt: time.Now().UnixMilli(), Data: map[string]any{"recordId": strings.Repeat("00", 32), "value": i}}}
		batch, err := packDurableCollectorBatch([]sourcestream.RawInput{raw}, map[sourcestream.ExecutionRef]int{ref: 1}, 1<<20)
		require.NoError(t, err)
		ids[i] = batch.id
		require.NoError(t, publishPartitionedCollectorUntilAccepted(ctx, js, 1, partitionedCollectorPublication{partition: 0, batch: batch}))
	}
	modern, err := jetstream.New(conn)
	require.NoError(t, err)
	stream, err := modern.Stream(ctx, partitionedCollectorStream)
	require.NoError(t, err)
	head, err := sub.Fetch(1, nats.MaxWait(time.Second))
	require.NoError(t, err)
	url := conn.ConnectedUrl()
	commits := 0
	single := func(context.Context, collectorEnvelope) error {
		t.Fatal("unexpected single before reconnect")
		return nil
	}
	group := func(_ context.Context, batches []collectorEnvelope) error {
		require.Len(t, batches, 2)
		commits++
		conn.Close()
		return nil
	}
	err = consumePartitionedCollectorMessageWithLookahead(ctx, head[0], 0, stream, map[string][32]byte{}, single, group)
	require.Error(t, err, "closing the connection must lose the head acknowledgement")
	require.Equal(t, 1, commits)

	reconnected, err := nats.Connect(url)
	require.NoError(t, err)
	defer reconnected.Close()
	newJS, err := reconnected.JetStream()
	require.NoError(t, err)
	newSub, err := newJS.PullSubscribe("tier0.sample.shard.v2.0.*", "tier0-sample-shard-v2-0-v1", nats.Bind(partitionedCollectorStream, "tier0-sample-shard-v2-0-v1"))
	require.NoError(t, err)
	modern, err = jetstream.New(reconnected)
	require.NoError(t, err)
	stream, err = modern.Stream(ctx, partitionedCollectorStream)
	require.NoError(t, err)
	var replayed []string
	single = func(_ context.Context, batch collectorEnvelope) error {
		replayed = append(replayed, batch.MessageID)
		return nil
	}
	group = func(context.Context, []collectorEnvelope) error { return sourcestream.ErrBatchUnsupported }
	known := map[string][32]byte{}
	for _, id := range ids {
		messages, err := newSub.Fetch(1, nats.MaxWait(3*time.Second))
		require.NoError(t, err)
		require.Equal(t, id, messages[0].Header.Get(nats.MsgIdHdr))
		require.NoError(t, consumePartitionedCollectorMessageWithLookahead(ctx, messages[0], 0, stream, known, single, group))
	}
	require.Equal(t, ids, replayed)
	require.Equal(t, 1, commits)
	info, err = newJS.ConsumerInfo(partitionedCollectorStream, "tier0-sample-shard-v2-0-v1")
	require.NoError(t, err)
	require.Zero(t, info.NumAckPending)
}

func TestDedicatedPartitionedCollectorBackpressureAndOrder(t *testing.T) {
	url := os.Getenv("TEST_SOURCE_NATS_FENCE_URL")
	if url == "" {
		t.Skip("requires dedicated current-version JetStream")
	}
	conn, err := nats.Connect(url)
	require.NoError(t, err)
	defer conn.Close()
	js, err := conn.JetStream()
	require.NoError(t, err)
	ctx := t.Context()
	require.NoError(t, ensurePartitionedCollectorStream(ctx, js, 2, 1<<20))
	defer func() { require.NoError(t, js.DeleteStream(partitionedCollectorStream)) }()
	sub, err := openPartitionedCollectorConsumer(ctx, js, 0)
	require.NoError(t, err)
	ref := sourcestream.ExecutionRef{SourceID: 1, StreamID: 2, VersionID: 3, EntryID: "collect"}
	batchFor := func(value byte) partitionedCollectorPublication {
		raw := sourcestream.RawInput{MessageID: repo.StreamDurableRawMessageID(bytes.Repeat([]byte{value}, 16)), SourceID: 1, Plans: []sourcestream.ExecutionRef{ref}, Input: sourcestream.SourceInput{ResourceRef: "opcua:point", ReceivedAt: time.Now().UnixMilli(), Data: map[string]any{"recordId": strings.Repeat("00", 32), "value": value}}}
		batch, err := packDurableCollectorBatch([]sourcestream.RawInput{raw}, map[sourcestream.ExecutionRef]int{ref: 1}, 1<<20)
		require.NoError(t, err)
		return partitionedCollectorPublication{partition: 0, batch: batch}
	}
	first, second, third := batchFor(1), batchFor(2), batchFor(3)
	require.NoError(t, publishPartitionedCollectorUntilAccepted(ctx, js, 1, first))
	require.NoError(t, publishPartitionedCollectorUntilAccepted(ctx, js, 1, second))
	published := make(chan error, 1)
	go func() { published <- publishPartitionedCollectorUntilAccepted(ctx, js, 1, third) }()
	select {
	case err := <-published:
		t.Fatalf("full queue must apply backpressure: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	messages, err := sub.Fetch(1, nats.MaxWait(time.Second))
	require.NoError(t, err)
	require.Equal(t, first.batch.id, messages[0].Header.Get(nats.MsgIdHdr))
	require.NoError(t, messages[0].NakWithDelay(150*time.Millisecond))
	messages, err = sub.Fetch(1, nats.MaxWait(2*time.Second))
	require.NoError(t, err)
	require.Equal(t, first.batch.id, messages[0].Header.Get(nats.MsgIdHdr), "a failed head must be redelivered before its successor")
	require.NoError(t, messages[0].AckSync())
	select {
	case err := <-published:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("sender did not resume after space became available")
	}
	messages, err = sub.Fetch(1, nats.MaxWait(time.Second))
	require.NoError(t, err)
	require.Equal(t, second.batch.id, messages[0].Header.Get(nats.MsgIdHdr))
	require.NoError(t, messages[0].AckSync())
	messages, err = sub.Fetch(1, nats.MaxWait(time.Second))
	require.NoError(t, err)
	require.Equal(t, third.batch.id, messages[0].Header.Get(nats.MsgIdHdr))
	require.NoError(t, messages[0].AckSync())
}

func TestPartitionedCollectorRejectsWrongPointPartition(t *testing.T) {
	_, js := programTestNATS(t)
	require.NoError(t, ensurePartitionedCollectorStream(t.Context(), js, 10, 1<<20))
	sub, err := openPartitionedCollectorConsumer(t.Context(), js, 0)
	require.NoError(t, err)
	ref := sourcestream.ExecutionRef{SourceID: 1, StreamID: 2, VersionID: 3, EntryID: "collect"}
	raw := sourcestream.RawInput{MessageID: repo.StreamDurableRawMessageID(bytes.Repeat([]byte{1}, 16)), SourceID: 1, Plans: []sourcestream.ExecutionRef{ref}, Input: sourcestream.SourceInput{ResourceRef: "opcua:point", ReceivedAt: time.Now().UnixMilli(), Data: map[string]any{"recordId": strings.Repeat("a1", 32)}}}
	batch, err := packDurableCollectorBatch([]sourcestream.RawInput{raw}, map[sourcestream.ExecutionRef]int{ref: 1}, 1<<20)
	require.NoError(t, err)
	subject, err := partitionedCollectorSubject(0, raw.SourceID)
	require.NoError(t, err)
	_, err = js.Publish(subject, batch.data, nats.MsgId(batch.id))
	require.NoError(t, err)
	messages, err := sub.Fetch(1, nats.MaxWait(time.Second))
	require.NoError(t, err)
	called := false
	err = consumePartitionedCollectorMessage(t.Context(), messages[0], 0, func(context.Context, collectorEnvelope) error { called = true; return nil })
	require.ErrorIs(t, err, repo.ErrInvalidArgument)
	require.False(t, called)
	info, err := js.StreamInfo(partitionedCollectorStream)
	require.NoError(t, err)
	require.EqualValues(t, 1, info.State.Msgs)
}

func TestPartitionedCollectorDisabledStreamBlocksOtherStreamInPartition(t *testing.T) {
	_, js := programTestNATS(t)
	require.NoError(t, ensurePartitionedCollectorStream(t.Context(), js, 10, 1<<20))
	sub, err := openPartitionedCollectorConsumer(t.Context(), js, 0)
	require.NoError(t, err)
	ref := sourcestream.ExecutionRef{SourceID: 1, StreamID: 2, VersionID: 3, EntryID: "collect"}
	publish := func(id byte, point string, plan sourcestream.ExecutionRef) string {
		raw := sourcestream.RawInput{MessageID: repo.StreamDurableRawMessageID(bytes.Repeat([]byte{id}, 16)), SourceID: 1, Plans: []sourcestream.ExecutionRef{plan}, Input: sourcestream.SourceInput{ResourceRef: "opcua:point", ReceivedAt: time.Now().UnixMilli(), Data: map[string]any{"recordId": point, "value": id}}}
		batch, err := packDurableCollectorBatch([]sourcestream.RawInput{raw}, map[sourcestream.ExecutionRef]int{plan: 1}, 1<<20)
		require.NoError(t, err)
		require.NoError(t, publishPartitionedCollectorUntilAccepted(t.Context(), js, 1, partitionedCollectorPublication{partition: 0, batch: batch}))
		return batch.id
	}
	first := publish(1, strings.Repeat("00", 32), ref)
	ref.StreamID = 4
	second := publish(2, "40"+strings.Repeat("00", 31), ref)
	messages, err := sub.Fetch(1, nats.MaxWait(time.Second))
	require.NoError(t, err)
	require.Equal(t, first, messages[0].Header.Get(nats.MsgIdHdr))
	err = consumePartitionedCollectorMessage(t.Context(), messages[0], 0, func(context.Context, collectorEnvelope) error { return repo.ErrConflict })
	require.ErrorIs(t, err, repo.ErrConflict)
	messages, err = sub.Fetch(1, nats.MaxWait(2*time.Second))
	require.NoError(t, err)
	require.Equal(t, first, messages[0].Header.Get(nats.MsgIdHdr))
	require.NoError(t, messages[0].AckSync())
	messages, err = sub.Fetch(1, nats.MaxWait(time.Second))
	require.NoError(t, err)
	require.Equal(t, second, messages[0].Header.Get(nats.MsgIdHdr))
	require.NoError(t, messages[0].AckSync())
}

func TestPartitionedCollectorPausedHeadAllowsIndependentPoint(t *testing.T) {
	conn, js := programTestNATS(t)
	ctx := t.Context()
	require.NoError(t, ensurePartitionedCollectorStream(ctx, js, 10, 1<<20))
	sub, err := openPartitionedCollectorConsumer(ctx, js, 0)
	require.NoError(t, err)
	publish := func(id byte, streamID int64, point string) string {
		ref := sourcestream.ExecutionRef{SourceID: 1, StreamID: streamID, VersionID: 3, EntryID: "collect"}
		raw := sourcestream.RawInput{MessageID: repo.StreamDurableRawMessageID(bytes.Repeat([]byte{id}, 16)), SourceID: 1, Plans: []sourcestream.ExecutionRef{ref}, Input: sourcestream.SourceInput{ResourceRef: "opcua:point", ReceivedAt: time.Now().UnixMilli(), Data: map[string]any{"recordId": point, "value": id}}}
		batch, err := packDurableCollectorBatch([]sourcestream.RawInput{raw}, map[sourcestream.ExecutionRef]int{ref: 1}, 1<<20)
		require.NoError(t, err)
		require.NoError(t, publishPartitionedCollectorUntilAccepted(ctx, js, 1, partitionedCollectorPublication{partition: 0, batch: batch}))
		return batch.id
	}
	first := publish(1, 2, strings.Repeat("00", 32))
	second := publish(2, 4, "40"+strings.Repeat("00", 31))
	third := publish(3, 4, strings.Repeat("00", 32))
	modern, err := jetstream.New(conn)
	require.NoError(t, err)
	stream, err := modern.Stream(ctx, partitionedCollectorStream)
	require.NoError(t, err)
	committed := make(map[string][32]byte)
	calls := map[string]int{}
	paused := true
	process := func(_ context.Context, batch collectorEnvelope) error {
		calls[batch.MessageID]++
		if batch.MessageID == first && paused {
			return sourcestream.ErrDurableStreamPaused
		}
		return nil
	}
	fetch := func() *nats.Msg {
		messages, err := sub.Fetch(1, nats.MaxWait(3*time.Second))
		require.NoError(t, err)
		return messages[0]
	}
	err = consumePartitionedCollectorMessageWithLookahead(ctx, fetch(), 0, stream, committed, process, nil)
	require.ErrorIs(t, err, sourcestream.ErrDurableStreamPaused)
	require.Equal(t, 1, calls[first])
	require.Equal(t, 1, calls[second])
	require.Zero(t, calls[third])
	info, err := js.StreamInfo(partitionedCollectorStream)
	require.NoError(t, err)
	require.EqualValues(t, 3, info.State.Msgs)
	paused = false
	for range 3 {
		require.NoError(t, consumePartitionedCollectorMessageWithLookahead(ctx, fetch(), 0, stream, committed, process, nil))
	}
	require.Equal(t, 2, calls[first])
	require.Equal(t, 1, calls[second])
	require.Equal(t, 1, calls[third])
	info, err = js.StreamInfo(partitionedCollectorStream)
	require.NoError(t, err)
	require.Zero(t, info.State.Msgs)
}

func TestPartitionedCollectorOtherConflictDoesNotBypassHead(t *testing.T) {
	conn, js := programTestNATS(t)
	ctx := t.Context()
	require.NoError(t, ensurePartitionedCollectorStream(ctx, js, 10, 1<<20))
	sub, err := openPartitionedCollectorConsumer(ctx, js, 0)
	require.NoError(t, err)
	for i, point := range []string{strings.Repeat("00", 32), "40" + strings.Repeat("00", 31)} {
		ref := sourcestream.ExecutionRef{SourceID: 1, StreamID: int64(i + 2), VersionID: 3, EntryID: "collect"}
		raw := sourcestream.RawInput{MessageID: repo.StreamDurableRawMessageID(bytes.Repeat([]byte{byte(i + 1)}, 16)), SourceID: 1, Plans: []sourcestream.ExecutionRef{ref}, Input: sourcestream.SourceInput{ResourceRef: "opcua:point", ReceivedAt: time.Now().UnixMilli(), Data: map[string]any{"recordId": point, "value": i}}}
		batch, err := packDurableCollectorBatch([]sourcestream.RawInput{raw}, map[sourcestream.ExecutionRef]int{ref: 1}, 1<<20)
		require.NoError(t, err)
		require.NoError(t, publishPartitionedCollectorUntilAccepted(ctx, js, 1, partitionedCollectorPublication{partition: 0, batch: batch}))
	}
	modern, err := jetstream.New(conn)
	require.NoError(t, err)
	stream, err := modern.Stream(ctx, partitionedCollectorStream)
	require.NoError(t, err)
	messages, err := sub.Fetch(1, nats.MaxWait(time.Second))
	require.NoError(t, err)
	calls := 0
	err = consumePartitionedCollectorMessageWithLookahead(ctx, messages[0], 0, stream, nil, func(context.Context, collectorEnvelope) error {
		calls++
		return repo.ErrConflict
	}, nil)
	require.ErrorIs(t, err, repo.ErrConflict)
	require.Equal(t, 1, calls)
	info, err := js.StreamInfo(partitionedCollectorStream)
	require.NoError(t, err)
	require.EqualValues(t, 2, info.State.Msgs)
}

func TestPartitionedCollectorConsumersIsolateRetries(t *testing.T) {
	_, js := programTestNATS(t)
	require.NoError(t, ensurePartitionedCollectorStream(t.Context(), js, 10, 1<<20))
	first, err := openPartitionedCollectorConsumer(t.Context(), js, 0)
	require.NoError(t, err)
	other, err := openPartitionedCollectorConsumer(t.Context(), js, 1)
	require.NoError(t, err)
	_, err = openPartitionedCollectorConsumer(t.Context(), js, durableCollectorPartitions)
	require.ErrorIs(t, err, repo.ErrInvalidArgument)
	firstSubject, err := partitionedCollectorSubject(0, 1)
	require.NoError(t, err)
	otherSubject, err := partitionedCollectorSubject(1, 1)
	require.NoError(t, err)
	for _, message := range []struct{ subject, value string }{{firstSubject, "a1"}, {firstSubject, "a2"}, {otherSubject, "b1"}} {
		_, err = js.Publish(message.subject, []byte(message.value))
		require.NoError(t, err)
	}
	messages, err := first.Fetch(1, nats.MaxWait(time.Second))
	require.NoError(t, err)
	require.Equal(t, "a1", string(messages[0].Data))
	require.NoError(t, messages[0].NakWithDelay(250*time.Millisecond))
	messages, err = other.Fetch(1, nats.MaxWait(time.Second))
	require.NoError(t, err)
	require.Equal(t, "b1", string(messages[0].Data))
	require.NoError(t, messages[0].AckSync())
	messages, err = first.Fetch(1, nats.MaxWait(2*time.Second))
	require.NoError(t, err)
	require.Equal(t, "a1", string(messages[0].Data), "failed partition must retry its head before the successor")
	require.NoError(t, messages[0].AckSync())
	messages, err = first.Fetch(1, nats.MaxWait(time.Second))
	require.NoError(t, err)
	require.Equal(t, "a2", string(messages[0].Data))
	require.NoError(t, messages[0].AckSync())
	info, err := js.StreamInfo(partitionedCollectorStream)
	require.NoError(t, err)
	require.Zero(t, info.State.Msgs)
}

func TestLegacyPartitionedCollectorBatchRemainsReadable(t *testing.T) {
	ref := sourcestream.ExecutionRef{SourceID: 1, StreamID: 2, VersionID: 3, EntryID: "collect"}
	raw := sourcestream.RawInput{MessageID: repo.StreamDurableRawMessageID(bytes.Repeat([]byte{1}, 16)), SourceID: 1, Plans: []sourcestream.ExecutionRef{ref}, Input: sourcestream.SourceInput{ResourceRef: "opcua:point", ReceivedAt: time.Now().UnixMilli(), Data: map[string]any{"recordId": strings.Repeat("a1", 32), "value": 1}}}
	legacyPartition, ok := legacyDurableCollectorPartition(raw)
	require.True(t, ok)
	require.Equal(t, 1, legacyPartition)
	currentPartition, ok := durableCollectorPartition(raw)
	require.True(t, ok)
	require.Equal(t, 33, currentPartition)
	batch, err := packDurableCollectorBatch([]sourcestream.RawInput{raw}, map[sourcestream.ExecutionRef]int{ref: 1}, 1<<20)
	require.NoError(t, err)
	subject, err := legacyPartitionedCollectorSubject(legacyPartition, raw.SourceID)
	require.NoError(t, err)
	message := nats.NewMsg(subject)
	message.Data = batch.data
	message.Header.Set(nats.MsgIdHdr, batch.id)
	decoded, err := decodeLegacyPartitionedCollectorBatch(message, legacyPartition)
	require.NoError(t, err)
	require.Len(t, decoded.Members, 1)
	_, err = decodePartitionedCollectorBatch(message, legacyPartition)
	require.Error(t, err, "V2 decoder must not reinterpret a legacy subject")
}

func TestDurableCollectorPartitionUsesStableRecordIdentity(t *testing.T) {
	id := strings.Repeat("a1", 32)
	raw := sourcestream.RawInput{SourceID: 1, Input: sourcestream.SourceInput{ResourceRef: "opcua:ns=2;s=point", Data: map[string]any{"recordId": id}}}
	partition, ok := durableCollectorPartition(raw)
	require.True(t, ok)
	require.Equal(t, 33, partition)
	raw.SourceID = 2
	raw.Input.ResourceRef = "opcua:ns=5;s=point"
	raw.Input.Data = json.RawMessage(fmt.Sprintf(`{"recordId":%q}`, id))
	again, ok := durableCollectorPartition(raw)
	require.True(t, ok)
	require.Equal(t, partition, again, "the same record must stay in the same partition across source or namespace changes")
	for _, invalid := range []any{
		map[string]any{}, map[string]any{"recordId": strings.ToUpper(id)}, map[string]any{"recordId": "not-a-hash"},
		map[string]any{"recordId": strings.Repeat("zz", 32)}, json.RawMessage(`{"recordId":`),
	} {
		raw.Input.Data = invalid
		_, ok := durableCollectorPartition(raw)
		require.False(t, ok)
	}
	raw.Input.Data = map[string]any{"recordId": id}
	raw.Input.ResourceRef = "mqtt:factory"
	_, ok = durableCollectorPartition(raw)
	require.False(t, ok)
}

func TestPartitionedPointWindowRetainsMappingOnReplay(t *testing.T) {
	_, js := programTestNATS(t)
	ctx := t.Context()
	require.NoError(t, ensurePartitionedCollectorStream(ctx, js, 10, 1<<20))
	sub, err := openPartitionedCollectorConsumer(ctx, js, 1)
	require.NoError(t, err)
	ref := sourcestream.ExecutionRef{SourceID: 1, StreamID: 2, VersionID: 3, EntryID: "collect", DetachedPointMQTT: true}
	now := time.Now()
	var raws []sourcestream.RawInput
	for i, key := range []string{"a1", "01", "a1"} {
		raws = append(raws, sourcestream.RawInput{
			SourceID: 1, Plans: []sourcestream.ExecutionRef{ref},
			MessageID: repo.StreamRawMessageID(bytes.Repeat([]byte{byte(i + 1)}, 16), now.Add(time.Hour)),
			Input: sourcestream.SourceInput{ResourceRef: "opcua:point", ReceivedAt: now.UnixMilli() + int64(i),
				Data: map[string]any{"recordId": strings.Repeat(key, 32)}},
		})
	}
	prepare := func(point bool) []partitionedCollectorPublication {
		result, ok := preparePartitionedCollectorWindows(raws, map[sourcestream.ExecutionRef]int{ref: 10},
			map[sourcestream.ExecutionRef]bool{ref: true}, 1<<20, point)
		require.True(t, ok)
		return result
	}
	original := prepare(false)
	require.Len(t, original, 2)
	require.Equal(t, 33, original[1].partition)
	current := prepare(true)
	require.Len(t, current, 1)
	require.Equal(t, 1, current[0].partition)
	require.NoError(t, publishPartitionedCollectorUntilAccepted(ctx, js, 1, current[0]))
	deliveries, err := sub.Fetch(1, nats.MaxWait(time.Second))
	require.NoError(t, err)
	msg := deliveries[0]
	batch, err := decodePartitionedCollectorBatch(msg, 1)
	require.NoError(t, err)
	require.Len(t, batch.Members, len(raws))
	for i, member := range batch.Members {
		require.Equal(t, raws[i].Input.ReceivedAt, member.Input.ReceivedAt)
	}
	msg.Header.Set(pointPartitionsHeader, "unknown")
	_, err = decodePartitionedCollectorBatch(msg, 1)
	require.ErrorIs(t, err, repo.ErrInvalidArgument)
	msg.Header.Del(pointPartitionsHeader)
	_, err = decodePartitionedCollectorBatch(msg, 1)
	require.ErrorIs(t, err, repo.ErrInvalidArgument)
	msg.Subject, err = partitionedCollectorSubject(33, 1)
	require.NoError(t, err)
	msg.Data = original[1].batch.data
	msg.Header.Set(nats.MsgIdHdr, original[1].batch.id)
	_, err = decodePartitionedCollectorBatch(msg, 33)
	require.NoError(t, err, "a detached V2 envelope without the header keeps its original route")
}

func TestPointCollectorPartitionsCoverAllLanes(t *testing.T) {
	_, js := programTestNATS(t)
	ctx := t.Context()
	require.NoError(t, ensurePartitionedCollectorStream(ctx, js, 100, 1<<20))
	ref := sourcestream.ExecutionRef{SourceID: 1, StreamID: 2, VersionID: 3, EntryID: "collect", DetachedPointMQTT: true}
	now := time.Now()
	raws := make([]sourcestream.RawInput, 0, durableCollectorPartitions)
	for partition := 0; partition < durableCollectorPartitions; partition++ {
		raws = append(raws, sourcestream.RawInput{
			SourceID: 1, Plans: []sourcestream.ExecutionRef{ref},
			MessageID: repo.StreamRawMessageID(bytes.Repeat([]byte{byte(partition + 1)}, 16), now.Add(time.Hour)),
			Input: sourcestream.SourceInput{ResourceRef: "opcua:point", ReceivedAt: now.UnixMilli() + int64(partition),
				Data: map[string]any{"recordId": strings.Repeat(fmt.Sprintf("%02x", partition), 32)}},
		})
		actual, ok := durableCollectorPartition(raws[len(raws)-1])
		require.True(t, ok)
		require.Equal(t, partition, actual)
	}
	publications, ok := preparePartitionedCollectorWindows(raws, map[sourcestream.ExecutionRef]int{ref: 10},
		map[sourcestream.ExecutionRef]bool{ref: true}, 1<<20, true)
	require.True(t, ok)
	require.Len(t, publications, pointCollectorPartitions)
	seen := make(map[int]int, pointCollectorPartitions)
	for _, publication := range publications {
		require.GreaterOrEqual(t, publication.partition, 0)
		require.Less(t, publication.partition, pointCollectorPartitions)
		require.Equal(t, 4, publication.batch.members, "sixty-four lanes fold into sixteen equal groups")
		seen[publication.partition] = publication.batch.members
	}
	require.Len(t, seen, pointCollectorPartitions)
	// Lane 8 was folded into lane 0 by the old eight-way mapping. The new
	// mapping keeps it independent and seals the wider width in the header.
	publication := publications[8]
	require.NoError(t, publishPartitionedCollectorUntilAccepted(ctx, js, 1, publication))
	sub, err := openPartitionedCollectorConsumer(ctx, js, 8)
	require.NoError(t, err)
	deliveries, err := sub.Fetch(1, nats.MaxWait(time.Second))
	require.NoError(t, err)
	require.Equal(t, "16", deliveries[0].Header.Get(pointPartitionsHeader))
	_, err = decodePartitionedCollectorBatch(deliveries[0], 8)
	require.NoError(t, err)
	deliveries[0].Header.Set(pointPartitionsHeader, "8")
	_, err = decodePartitionedCollectorBatch(deliveries[0], 8)
	require.ErrorIs(t, err, repo.ErrInvalidArgument, "an old width must be drained before an upgrade")
}
