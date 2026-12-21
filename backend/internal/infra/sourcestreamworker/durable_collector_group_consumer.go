package sourcestreamworker

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"

	"backend/internal/domain/sourcestream"
	"backend/internal/repo"
	"github.com/nats-io/nats.go"
)

func collectorReferenceDeferred(err error) bool {
	return errors.Is(err, sourcestream.ErrDurableStreamPaused)
}

func collectorEnvelopeDigest(batch collectorEnvelope) ([32]byte, error) {
	data, err := json.Marshal(batch)
	if err != nil {
		return [32]byte{}, err
	}
	return sha256.Sum256(data), nil
}

func consumePartitionedCollectorMessageWithLookahead(ctx context.Context, message *nats.Msg, partition int, stream collectorStoredReader, committed map[string][32]byte, process func(context.Context, collectorEnvelope) error, processGroup func(context.Context, []collectorEnvelope) error) error {
	if process == nil {
		return repo.ErrInvalidArgument
	}
	if committed == nil {
		committed = make(map[string][32]byte)
	}
	return consumeSampleRawMessage(ctx, message, func(message *nats.Msg) (collectorEnvelope, error) {
		return decodePartitionedCollectorBatch(message, partition)
	}, func(ctx context.Context, head collectorEnvelope) error {
		ctx = sourcestream.WithPartitionedCollectorLane(ctx, partition)
		// A successful group committed and confirmed every receipt. Reuse that
		// result only for identical content within this consumer's lifetime.
		if expected, ok := committed[head.MessageID]; ok {
			delete(committed, head.MessageID)
			if digest, err := collectorEnvelopeDigest(head); err == nil && digest == expected {
				return nil
			}
			return process(ctx, head)
		}
		// A fixed point subscription has already prepared the plan. Do not
		// reread queued payloads, rebuild the plan or couple their receipts.
		if message.Header.Get(pointPartitionsHeader) != "" {
			return process(ctx, head)
		}
		if stream != nil && processGroup != nil {
			batches, err := peekPartitionedCollectorBatches(ctx, stream, message, partition)
			if err == nil && len(batches) > 1 {
				groupCtx, cancel := context.WithTimeout(ctx, workerOperationTimeout/2)
				err = processGroup(groupCtx, batches)
				cancel()
				if err == nil {
					clear(committed)
					for _, batch := range batches[1:] {
						if digest, err := collectorEnvelopeDigest(batch); err == nil {
							committed[batch.MessageID] = digest
						}
					}
					return nil
				}
				if !errors.Is(err, sourcestream.ErrBatchUnsupported) && !collectorReferenceDeferred(err) && !(errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil) {
					return err
				}
			}
		}
		err := process(ctx, head)
		if collectorReferenceDeferred(err) && stream != nil {
			processIndependentAfterPaused(ctx, stream, message, partition, head, committed, process)
		}
		return err
	})
}
