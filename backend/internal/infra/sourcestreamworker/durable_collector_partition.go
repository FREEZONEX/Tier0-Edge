package sourcestreamworker

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"backend/internal/domain/sourcestream"
	"backend/internal/repo"
	"github.com/nats-io/nats.go"
)

const legacyDurableCollectorPartitions = 16
const durableCollectorPartitions = 64

// The fixed point writer bypasses the JS executor. Keep its bursts in larger
// batches on a subset of the existing queues. Sixteen lanes leave headroom for
// twenty thousand points per second while every record keeps a stable owner.
// The width is sealed in the envelope header: upgrades must drain the old
// eight-lane mapping before switching, and rollbacks must drain the new one.
// Unmarked V2 messages always retain their original 64-way mapping.
const pointCollectorPartitions = 16
const pointPartitionsHeader = "Tier0-Point-Partitions"

const partitionedCollectorStream = "TIER0_SOURCE_SAMPLE_SHARDED_V2"
const partitionedCollectorPrefix = "tier0.sample.shard.v2."
const legacyPartitionedCollectorStream = "TIER0_SOURCE_SAMPLE_SHARDED"
const legacyPartitionedCollectorPrefix = "tier0.sample.shard."

func ensurePartitionedCollectorStream(ctx context.Context, js nats.JetStreamContext, maxMsgs, maxBytes int64) error {
	return ensureSampleRawStream(ctx, js, partitionedCollectorStream, partitionedCollectorPrefix+"*.*", maxMsgs, maxBytes)
}

func partitionedCollectorSubject(partition int, sourceID int64) (string, error) {
	if partition < 0 || partition >= durableCollectorPartitions || sourceID <= 0 {
		return "", repo.ErrInvalidArgument
	}
	return partitionedCollectorPrefix + strconv.Itoa(partition) + "." + strconv.FormatInt(sourceID, 10), nil
}

func openPartitionedCollectorConsumer(ctx context.Context, js nats.JetStreamContext, partition int) (*nats.Subscription, error) {
	if partition < 0 || partition >= durableCollectorPartitions {
		return nil, repo.ErrInvalidArgument
	}
	return openSampleRawConsumer(ctx, js, partitionedCollectorStream, fmt.Sprintf("tier0-sample-shard-v2-%d-v1", partition), partitionedCollectorPrefix+strconv.Itoa(partition)+".*")
}

func legacyPartitionedCollectorSubject(partition int, sourceID int64) (string, error) {
	if partition < 0 || partition >= legacyDurableCollectorPartitions || sourceID <= 0 {
		return "", repo.ErrInvalidArgument
	}
	return legacyPartitionedCollectorPrefix + strconv.Itoa(partition) + "." + strconv.FormatInt(sourceID, 10), nil
}

func openLegacyPartitionedCollectorConsumer(ctx context.Context, js nats.JetStreamContext, partition int) (*nats.Subscription, error) {
	if partition < 0 || partition >= legacyDurableCollectorPartitions {
		return nil, repo.ErrInvalidArgument
	}
	return openSampleRawConsumer(ctx, js, legacyPartitionedCollectorStream, fmt.Sprintf("tier0-sample-shard-%d-v1", partition), legacyPartitionedCollectorPrefix+strconv.Itoa(partition)+".*")
}

type partitionedCollectorPublication struct {
	partition int
	point     bool
	batch     mappedPublication
}

func preparePartitionedCollectorWindows(raws []sourcestream.RawInput, standard map[sourcestream.ExecutionRef]int, partitionable map[sourcestream.ExecutionRef]bool, maxPayload int64, point bool) ([]partitionedCollectorPublication, bool) {
	if len(raws) == 0 {
		return nil, false
	}
	var groups [durableCollectorPartitions][]sourcestream.RawInput
	for _, raw := range raws {
		partition, ok := durableCollectorPartition(raw)
		if !ok || len(raw.Plans) == 0 {
			return nil, false
		}
		for _, ref := range raw.Plans {
			if !partitionable[ref] {
				return nil, false
			}
		}
		if point {
			if len(raw.Plans) != 1 || !raw.Plans[0].DetachedPointMQTT {
				return nil, false
			}
			partition %= pointCollectorPartitions
		}
		groups[partition] = append(groups[partition], raw)
	}
	var result []partitionedCollectorPublication
	active := make([]int, 0, durableCollectorPartitions)
	for partition, group := range groups {
		if len(group) > 0 {
			active = append(active, partition)
		}
	}
	if len(active) == 1 {
		partition := active[0]
		batches, ok := prepareDurableCollectorWindows(groups[partition], standard, maxPayload)
		if !ok {
			return nil, false
		}
		for _, batch := range batches {
			result = append(result, partitionedCollectorPublication{partition: partition, point: point, batch: batch})
		}
		return result, true
	}
	// Partition groups own disjoint records and can be encoded concurrently.
	// Keep the original partition order in the returned slice; ordering within
	// each group is unchanged and publication still fans out per partition.
	prepared := make([][]mappedPublication, durableCollectorPartitions)
	eligible := make([]bool, durableCollectorPartitions)
	failures := make([]error, durableCollectorPartitions)
	var workers sync.WaitGroup
	permits := make(chan struct{}, 8)
	for _, partition := range active {
		partition := partition
		permits <- struct{}{}
		workers.Go(func() {
			defer func() { <-permits }()
			batches, ok := prepareDurableCollectorWindows(groups[partition], standard, maxPayload)
			prepared[partition] = batches
			eligible[partition] = ok
			if !ok {
				failures[partition] = repo.ErrInvalidArgument
			}
		})
	}
	workers.Wait()
	if err := errors.Join(failures[:]...); err != nil {
		return nil, false
	}
	for _, partition := range active {
		if !eligible[partition] {
			return nil, false
		}
		for _, batch := range prepared[partition] {
			result = append(result, partitionedCollectorPublication{partition: partition, point: point, batch: batch})
		}
	}
	return result, true
}

func publishPartitionedCollectorWindows(ctx context.Context, publications []partitionedCollectorPublication, publish func(context.Context, partitionedCollectorPublication) error) error {
	if publish == nil {
		return repo.ErrInvalidArgument
	}
	var partitions [durableCollectorPartitions][]partitionedCollectorPublication
	for _, publication := range publications {
		if publication.partition < 0 || publication.partition >= durableCollectorPartitions {
			return repo.ErrInvalidArgument
		}
		partitions[publication.partition] = append(partitions[publication.partition], publication)
	}
	var failures [durableCollectorPartitions]error
	var workers sync.WaitGroup
	for partition, batches := range partitions {
		if len(batches) == 0 {
			continue
		}
		workers.Go(func() {
			for _, batch := range batches {
				if err := publish(ctx, batch); err != nil {
					failures[partition] = err
					return
				}
			}
		})
	}
	workers.Wait()
	return errors.Join(failures[:]...)
}

func publishPartitionedCollectorUntilAccepted(ctx context.Context, js nats.JetStreamContext, sourceID int64, publication partitionedCollectorPublication) error {
	if js == nil || sourceID != publication.batch.sourceID || publication.batch.members <= 0 || !publication.batch.deadline.IsZero() || !repo.IsDurableRawMessageID(publication.batch.id) {
		return repo.ErrInvalidArgument
	}
	subject, err := partitionedCollectorSubject(publication.partition, sourceID)
	if err != nil {
		return err
	}
	message := nats.NewMsg(subject)
	message.Data = publication.batch.data
	message.Header.Set(nats.MsgIdHdr, publication.batch.id)
	if publication.point {
		message.Header.Set(pointPartitionsHeader, strconv.Itoa(pointCollectorPartitions))
	}
	return retrySampleRawPublication(ctx, func(attempt context.Context) error {
		ack, err := js.PublishMsg(message, nats.ExpectStream(partitionedCollectorStream), nats.Context(attempt))
		if err != nil {
			return err
		}
		if ack == nil || ack.Stream != partitionedCollectorStream || ack.Sequence == 0 {
			return repo.ErrConflict
		}
		return nil
	})
}

func consumePartitionedCollectorLoop(ctx context.Context, sub *nats.Subscription, partition int, process func(context.Context, collectorEnvelope) error) error {
	return consumePartitionedCollectorLoopWithLookahead(ctx, sub, partition, nil, process, nil)
}

func consumePartitionedCollectorLoopWithLookahead(ctx context.Context, sub *nats.Subscription, partition int, stream collectorStoredReader, process func(context.Context, collectorEnvelope) error, processGroup func(context.Context, []collectorEnvelope) error) error {
	if sub == nil || process == nil || partition < 0 || partition >= durableCollectorPartitions {
		return repo.ErrInvalidArgument
	}
	committed := make(map[string][32]byte)
	for ctx.Err() == nil {
		// MaxAckPending is one per partition. Fetching more blocks the head until
		// timeout. Lookahead can still group stored successors without claiming them.
		messages, err := sub.Fetch(1, nats.MaxWait(time.Second))
		if errors.Is(err, nats.ErrTimeout) {
			continue
		}
		if err != nil {
			return err
		}
		for _, message := range messages {
			if err := consumePartitionedCollectorMessageWithLookahead(ctx, message, partition, stream, committed, process, processGroup); err != nil && ctx.Err() == nil {
				isolationLog.Errorf(ctx, "SourceStream partitioned collector remains pending: partition=%d error=%v", partition, err)
			}
		}
	}
	return ctx.Err()
}

func consumePartitionedCollectorMessage(ctx context.Context, message *nats.Msg, partition int, process func(context.Context, collectorEnvelope) error) error {
	return consumeSampleRawMessage(ctx, message, func(message *nats.Msg) (collectorEnvelope, error) {
		return decodePartitionedCollectorBatch(message, partition)
	}, func(ctx context.Context, batch collectorEnvelope) error {
		return process(sourcestream.WithPartitionedCollectorLane(ctx, partition), batch)
	})
}

func decodePartitionedCollectorBatch(message *nats.Msg, partition int) (collectorEnvelope, error) {
	var batch collectorEnvelope
	if partition < 0 || partition >= durableCollectorPartitions {
		return batch, repo.ErrInvalidArgument
	}
	if err := decodeIngress(message.Data, &batch); err != nil {
		return batch, err
	}
	subject, err := partitionedCollectorSubject(partition, batch.SourceID)
	if err != nil || message.Subject != subject || batch.Members == nil || len(batch.Members) == 0 ||
		!repo.IsDurableRawMessageID(batch.MessageID) || message.Header.Get(nats.MsgIdHdr) != batch.MessageID {
		return batch, repo.ErrInvalidArgument
	}
	width := message.Header.Get(pointPartitionsHeader)
	if width != "" && (width != strconv.Itoa(pointCollectorPartitions) || len(batch.Plans) != 1 || !batch.Plans[0].DetachedPointMQTT) {
		return batch, repo.ErrInvalidArgument
	}
	for _, member := range batch.Members {
		raw := sourcestream.RawInput{SourceID: batch.SourceID, Input: sourcestream.SourceInput{ResourceRef: member.Input.ResourceRef, Data: member.Input.Data}}
		actual, ok := durableCollectorPartition(raw)
		if width != "" {
			actual %= pointCollectorPartitions
		}
		if !ok || actual != partition {
			return batch, repo.ErrInvalidArgument
		}
	}
	return batch, nil
}

func consumeLegacyPartitionedCollectorLoop(ctx context.Context, sub *nats.Subscription, partition int, process func(context.Context, collectorEnvelope) error) error {
	if sub == nil || process == nil || partition < 0 || partition >= legacyDurableCollectorPartitions {
		return repo.ErrInvalidArgument
	}
	for ctx.Err() == nil {
		messages, err := sub.Fetch(1, nats.MaxWait(time.Second))
		if errors.Is(err, nats.ErrTimeout) {
			continue
		}
		if err != nil {
			return err
		}
		if len(messages) == 1 {
			if err := consumeSampleRawMessage(ctx, messages[0], func(message *nats.Msg) (collectorEnvelope, error) {
				return decodeLegacyPartitionedCollectorBatch(message, partition)
			}, func(ctx context.Context, batch collectorEnvelope) error {
				return process(sourcestream.WithPartitionedCollectorLane(ctx, partition), batch)
			}); err != nil && ctx.Err() == nil {
				isolationLog.Errorf(ctx, "SourceStream legacy partitioned collector remains pending: partition=%d error=%v", partition, err)
			}
		}
	}
	return ctx.Err()
}

func decodeLegacyPartitionedCollectorBatch(message *nats.Msg, partition int) (collectorEnvelope, error) {
	var batch collectorEnvelope
	if partition < 0 || partition >= legacyDurableCollectorPartitions {
		return batch, repo.ErrInvalidArgument
	}
	if err := decodeIngress(message.Data, &batch); err != nil {
		return batch, err
	}
	subject, err := legacyPartitionedCollectorSubject(partition, batch.SourceID)
	if err != nil || message.Subject != subject || batch.Members == nil || len(batch.Members) == 0 ||
		!repo.IsDurableRawMessageID(batch.MessageID) || message.Header.Get(nats.MsgIdHdr) != batch.MessageID {
		return batch, repo.ErrInvalidArgument
	}
	for _, member := range batch.Members {
		raw := sourcestream.RawInput{SourceID: batch.SourceID, Input: sourcestream.SourceInput{ResourceRef: member.Input.ResourceRef, Data: member.Input.Data}}
		actual, ok := legacyDurableCollectorPartition(raw)
		if !ok || actual != partition {
			return batch, repo.ErrInvalidArgument
		}
	}
	return batch, nil
}

func legacyDurableCollectorPartition(raw sourcestream.RawInput) (int, bool) {
	id, ok := sourcestream.CollectorPointIdentity(raw)
	if !ok {
		return 0, false
	}
	digest, err := hex.DecodeString(id[:2])
	if err != nil {
		return 0, false
	}
	return int(digest[0]) % legacyDurableCollectorPartitions, true
}

func durableCollectorPartition(raw sourcestream.RawInput) (int, bool) {
	id, ok := sourcestream.CollectorPointIdentity(raw)
	if !ok {
		return 0, false
	}
	digest, err := hex.DecodeString(id[:2])
	if err != nil {
		return 0, false
	}
	return int(digest[0]) % durableCollectorPartitions, true
}
