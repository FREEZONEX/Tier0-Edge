package sourcestreamworker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"backend/internal/config"
	"backend/internal/domain/dataingest"
	"backend/internal/domain/sourcestream"
	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestWorkerRecoversPendingDurableCollectorAfterRestart(t *testing.T) {
	_, dsn := testkit.NewTestDB(t)
	conn, js := programTestNATS(t)
	require.NoError(t, js.DeleteStream("TEST_RAW"))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sink, err := dataingest.New(ctx, config.DataIngestConf{Enabled: true}, dsn)
	require.NoError(t, err)
	defer sink.Close()
	service := sourcestream.New(nil, nil, "")
	defer service.Close()
	worker, err := Start(ctx, conn.ConnectedUrl(), service, sink)
	require.NoError(t, err)
	defer func() {
		if worker != nil {
			worker.Close()
		}
	}()
	ref := sourcestream.ExecutionRef{SourceID: 1, StreamID: 2, VersionID: 3, EntryID: "collect", SourceRevision: 1}
	raw := sourcestream.RawInput{MessageID: repo.StreamDurableRawMessageID(bytes.Repeat([]byte{1}, 16)), SourceID: 1, Plans: []sourcestream.ExecutionRef{ref}, Input: sourcestream.SourceInput{ResourceRef: "opcua:point", ReceivedAt: time.Now().UnixMilli(), Data: 1}}
	batch, err := packDurableCollectorBatch([]sourcestream.RawInput{raw}, map[sourcestream.ExecutionRef]int{ref: 1}, conn.MaxPayload())
	require.NoError(t, err)
	_, err = publishDurableCollectorBatch(ctx, js, 1, batch)
	require.NoError(t, err)
	require.Len(t, worker.partitionedSamples, durableCollectorPartitions)
	raw.MessageID = repo.StreamDurableRawMessageID(bytes.Repeat([]byte{2}, 16))
	raw.Input.Data = map[string]any{"recordId": strings.Repeat("00", 32)}
	sharded, err := packDurableCollectorBatch([]sourcestream.RawInput{raw}, map[sourcestream.ExecutionRef]int{ref: 1}, conn.MaxPayload())
	require.NoError(t, err)
	subject, err := partitionedCollectorSubject(0, 1)
	require.NoError(t, err)
	_, err = js.Publish(subject, sharded.data, nats.MsgId(sharded.id))
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		info, err := js.ConsumerInfo(partitionedCollectorStream, "tier0-sample-shard-v2-0-v1")
		return err == nil && info.Delivered.Stream >= 1
	}, 10*time.Second, 50*time.Millisecond)
	require.Eventually(t, func() bool {
		info, err := js.ConsumerInfo(durableCollectorStream, durableCollectorConsumer)
		return err == nil && info.Delivered.Stream >= 1
	}, 10*time.Second, 50*time.Millisecond)
	worker.Close()
	worker = nil
	info, err := js.StreamInfo(durableCollectorStream)
	require.NoError(t, err)
	require.EqualValues(t, 1, info.State.Msgs, "failed processing cannot acknowledge the input")
	shardInfo, err := js.StreamInfo(partitionedCollectorStream)
	require.NoError(t, err)
	require.EqualValues(t, 1, shardInfo.State.Msgs)
	worker, err = Start(ctx, conn.ConnectedUrl(), service, sink)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		consumer, err := js.ConsumerInfo(durableCollectorStream, durableCollectorConsumer)
		if err != nil || consumer.Delivered.Consumer < 2 {
			return false
		}
		info, err := js.StreamInfo(durableCollectorStream)
		return err == nil && info.State.Msgs == 1
	}, 10*time.Second, 50*time.Millisecond)
	require.Eventually(t, func() bool {
		consumer, err := js.ConsumerInfo(partitionedCollectorStream, "tier0-sample-shard-v2-0-v1")
		if err != nil || consumer.Delivered.Consumer < 2 {
			return false
		}
		info, err := js.StreamInfo(partitionedCollectorStream)
		return err == nil && info.State.Msgs == 1
	}, 10*time.Second, 50*time.Millisecond)
}

func TestPartitionedCollectorPausedHeadRecoveryKeepsCommittedSample(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db := store.UnsDB()
	conn, js := programTestNATS(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	require.NoError(t, db.Create(&repo.UnsMeta{Kind: "collection", ID: "line", Data: []byte(`{"name":"Line","recordSchema":{"type":"object"},"sampleSchema":{"type":"object"}}`), Revision: 1, CreatedAt: now.UnixMilli(), UpdatedAt: now.UnixMilli()}).Error)
	require.NoError(t, db.Create(&repo.UnsRecord{CollectionID: "line", ID: "point", Data: []byte(`{}`), Revision: 1, CreatedAt: now.UnixMilli(), UpdatedAt: now.UnixMilli()}).Error)
	require.NoError(t, ensurePartitionedCollectorStream(ctx, js, 10, 1<<20))
	sub, err := openPartitionedCollectorConsumer(ctx, js, 0)
	require.NoError(t, err)
	publish := func(value byte, streamID int64, point string) string {
		ref := sourcestream.ExecutionRef{SourceID: 1, StreamID: streamID, VersionID: 3, EntryID: "collect"}
		raw := sourcestream.RawInput{MessageID: repo.StreamDurableRawMessageID(bytes.Repeat([]byte{value}, 16)), SourceID: 1, Plans: []sourcestream.ExecutionRef{ref}, Input: sourcestream.SourceInput{ResourceRef: "opcua:point", ReceivedAt: now.UnixMilli(), Data: map[string]any{"recordId": point, "value": value}}}
		batch, err := packDurableCollectorBatch([]sourcestream.RawInput{raw}, map[sourcestream.ExecutionRef]int{ref: 1}, 1<<20)
		require.NoError(t, err)
		require.NoError(t, publishPartitionedCollectorUntilAccepted(ctx, js, 1, partitionedCollectorPublication{partition: 0, batch: batch}))
		return batch.id
	}
	first := publish(1, 2, strings.Repeat("00", 32))
	second := publish(2, 4, "40"+strings.Repeat("00", 31))
	modern, err := jetstream.New(conn)
	require.NoError(t, err)
	stream, err := modern.Stream(ctx, partitionedCollectorStream)
	require.NoError(t, err)
	writes := 0
	paused := true
	process := func(_ context.Context, batch collectorEnvelope) error {
		if batch.MessageID == first && paused {
			return sourcestream.ErrDurableStreamPaused
		}
		if batch.MessageID == first {
			return nil
		}
		digest, err := collectorEnvelopeDigest(batch)
		if err != nil {
			return err
		}
		ref := batch.Plans[0]
		key := repo.ProgramSourceBatchKey{StreamID: ref.StreamID, VersionID: ref.VersionID, EntryID: ref.EntryID, BatchID: batch.MessageID}
		runDigest := sha256.Sum256([]byte(batch.MessageID))
		runs := []repo.ProgramSourceReceipt{{RunID: hex.EncodeToString(runDigest[:]), Details: repo.ProgramSourceCommitDetails{StreamID: ref.StreamID, VersionID: ref.VersionID, EntryID: ref.EntryID, WriteCount: 1}}}
		return db.Transaction(func(tx *gorm.DB) error {
			created, err := repo.ReserveProgramSourceBatch(tx, key, hex.EncodeToString(digest[:]), runs)
			if err != nil || !created {
				return err
			}
			writes++
			return tx.Create(&repo.UnsSample{CollectionID: "line", RecordID: "point", Time: now, ReceivedAt: now, Data: []byte(`{"value":1}`)}).Error
		})
	}
	fetch := func() *nats.Msg {
		messages, err := sub.Fetch(1, nats.MaxWait(3*time.Second))
		require.NoError(t, err)
		return messages[0]
	}
	cache := make(map[string][32]byte)
	err = consumePartitionedCollectorMessageWithLookahead(ctx, fetch(), 0, stream, cache, process, nil)
	require.ErrorIs(t, err, sourcestream.ErrDurableStreamPaused)
	require.Contains(t, cache, second)
	require.Equal(t, 1, writes)
	cache = make(map[string][32]byte)
	err = consumePartitionedCollectorMessageWithLookahead(ctx, fetch(), 0, stream, cache, process, nil)
	require.ErrorIs(t, err, sourcestream.ErrDurableStreamPaused)
	require.Equal(t, 1, writes)
	paused = false
	require.NoError(t, consumePartitionedCollectorMessageWithLookahead(ctx, fetch(), 0, stream, cache, process, nil))
	require.NoError(t, consumePartitionedCollectorMessageWithLookahead(ctx, fetch(), 0, stream, cache, process, nil))
	var count int64
	require.NoError(t, db.Model(&repo.UnsSample{}).Count(&count).Error)
	require.EqualValues(t, 1, count)
	info, err := js.StreamInfo(partitionedCollectorStream)
	require.NoError(t, err)
	require.Zero(t, info.State.Msgs)
}

func TestDurableCollectorCommitThenLostAckDoesNotRepeatSample(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db := store.UnsDB()
	_, js := programTestNATS(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	require.NoError(t, db.Create(&repo.UnsMeta{Kind: "collection", ID: "line", Data: []byte(`{"name":"Line","recordSchema":{"type":"object"},"sampleSchema":{"type":"object"}}`), Revision: 1, CreatedAt: now.UnixMilli(), UpdatedAt: now.UnixMilli()}).Error)
	require.NoError(t, db.Create(&repo.UnsRecord{CollectionID: "line", ID: "point", Data: []byte(`{}`), Revision: 1, CreatedAt: now.UnixMilli(), UpdatedAt: now.UnixMilli()}).Error)
	require.NoError(t, ensureDurableCollectorStream(t.Context(), js, 10, 1<<20))
	_, err := js.AddConsumer(durableCollectorStream, &nats.ConsumerConfig{Durable: "sample", AckPolicy: nats.AckExplicitPolicy, AckWait: 300 * time.Millisecond})
	require.NoError(t, err)
	sub, err := js.PullSubscribe(durableCollectorSubjectPrefix+"*", "sample", nats.Bind(durableCollectorStream, "sample"))
	require.NoError(t, err)
	ref := sourcestream.ExecutionRef{SourceID: 1, StreamID: 2, VersionID: 3, EntryID: "collect"}
	raw := sourcestream.RawInput{MessageID: repo.StreamDurableRawMessageID(bytes.Repeat([]byte{1}, 16)), SourceID: 1, Plans: []sourcestream.ExecutionRef{ref}, Input: sourcestream.SourceInput{ResourceRef: "opcua:point", ReceivedAt: now.UnixMilli(), Data: 1}}
	batch, err := packDurableCollectorBatch([]sourcestream.RawInput{raw}, map[sourcestream.ExecutionRef]int{ref: 1}, 1<<20)
	require.NoError(t, err)
	_, err = js.Publish(durableCollectorSubjectPrefix+"1", batch.data, nats.MsgId(batch.id))
	require.NoError(t, err)
	fetch := func() *nats.Msg {
		messages, err := sub.Fetch(1, nats.MaxWait(3*time.Second))
		require.NoError(t, err)
		return messages[0]
	}
	digest := sha256.Sum256(batch.data)
	fingerprint := hex.EncodeToString(digest[:])
	runDigest := sha256.Sum256([]byte("input run"))
	runs := []repo.ProgramSourceReceipt{{RunID: hex.EncodeToString(runDigest[:]), Details: repo.ProgramSourceCommitDetails{StreamID: ref.StreamID, VersionID: ref.VersionID, EntryID: ref.EntryID, WriteCount: 1}}}
	writes := 0
	commit := func(_ context.Context, envelope collectorEnvelope) error {
		key := repo.ProgramSourceBatchKey{StreamID: ref.StreamID, VersionID: ref.VersionID, EntryID: ref.EntryID, BatchID: envelope.MessageID}
		return db.Transaction(func(tx *gorm.DB) error {
			created, err := repo.ReserveProgramSourceBatch(tx, key, fingerprint, runs)
			if err != nil || !created {
				return err
			}
			writes++
			return tx.Create(&repo.UnsSample{CollectionID: "line", RecordID: "point", Time: now, ReceivedAt: now, Data: []byte(`{"value":1}`)}).Error
		})
	}
	first, cancel := context.WithCancel(t.Context())
	err = consumeDurableCollectorMessage(first, fetch(), func(ctx context.Context, envelope collectorEnvelope) error {
		err := commit(ctx, envelope)
		cancel()
		return err
	})
	require.Error(t, err, "losing the acknowledgement must be visible to the consumer")
	var count int64
	require.NoError(t, db.Model(&repo.UnsSample{}).Count(&count).Error)
	require.EqualValues(t, 1, count)
	var acknowledged int64
	require.NoError(t, db.Raw("SELECT replay_expires_at FROM public.uns_stream_batch_receipt WHERE batch_id=?", batch.id).Scan(&acknowledged).Error)
	require.Zero(t, acknowledged, "a lost acknowledgement must not be marked as confirmed")
	_, err = repo.NewSourceStreamRepo(db).PruneStreamDiagnostics(t.Context(), now.Add(48*time.Hour), 100, 0)
	require.NoError(t, err)
	var members int
	require.NoError(t, db.Raw("SELECT input_count FROM public.uns_stream_batch_receipt WHERE batch_id=?", batch.id).Scan(&members).Error)
	require.Zero(t, members, "old receipt detail can compact without a confirmed ACK")
	require.NoError(t, consumeDurableCollectorMessage(t.Context(), fetch(), commit))
	require.NoError(t, db.Raw("SELECT replay_expires_at FROM public.uns_stream_batch_receipt WHERE batch_id=?", batch.id).Scan(&acknowledged).Error)
	require.Zero(t, acknowledged, "broker acknowledgement does not require a second database write")
	require.Equal(t, 1, writes)
	require.NoError(t, db.Model(&repo.UnsSample{}).Count(&count).Error)
	require.EqualValues(t, 1, count)
	info, err := js.StreamInfo(durableCollectorStream)
	require.NoError(t, err)
	require.Zero(t, info.State.Msgs)
}
