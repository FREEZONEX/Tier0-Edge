package sourcestreamworker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"backend/internal/domain/sourcestream"
	"backend/internal/repo"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

type collectorStoredReader interface {
	GetMsg(context.Context, uint64, ...jetstream.GetMsgOpt) (*jetstream.RawStreamMsg, error)
}

// The consumer retains only its original unacknowledged head. Lookahead reads
// the stored stream without claiming or acknowledging subsequent envelopes.
func peekPartitionedCollectorBatches(ctx context.Context, stream collectorStoredReader, head *nats.Msg, partition int) ([]collectorEnvelope, error) {
	if stream == nil || head == nil || partition < 0 || partition >= durableCollectorPartitions {
		return nil, repo.ErrInvalidArgument
	}
	first, err := decodePartitionedCollectorBatch(head, partition)
	if err != nil || len(first.Plans) != 1 {
		return nil, repo.ErrInvalidArgument
	}
	metadata, err := head.Metadata()
	if err != nil || metadata.Sequence.Stream == 0 {
		return nil, repo.ErrInvalidArgument
	}
	const maxEnvelopes = 16
	const maxBytes = 4 << 20
	result := []collectorEnvelope{first}
	members, bytes := len(first.Members), len(head.Data)
	sequence := metadata.Sequence.Stream
	scanned := 1
	blockedPoints := make(map[string]struct{})
	filter := fmt.Sprintf("%s%d.*", partitionedCollectorPrefix, partition)
	for len(result) < maxEnvelopes && scanned < maxEnvelopes*4 && members < 8*repo.MaxProgramSourceSampleBatch && bytes < maxBytes {
		attempt, cancel := context.WithTimeout(ctx, time.Second)
		next, err := stream.GetMsg(attempt, sequence+1, jetstream.WithGetMsgSubject(filter))
		cancel()
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			break
		}
		if err != nil {
			return nil, err
		}
		if next == nil || next.Sequence <= sequence {
			break
		}
		scanned++
		sequence = next.Sequence
		message := &nats.Msg{Subject: next.Subject, Header: next.Header, Data: next.Data}
		batch, err := decodePartitionedCollectorBatch(message, partition)
		if err != nil {
			break
		}
		differentPlan := batch.SourceID != first.SourceID || len(batch.Plans) != 1 || !slices.Equal(batch.Plans, first.Plans)
		if differentPlan || len(blockedPoints) > 0 {
			for _, member := range batch.Members {
				id, ok := sourcestream.CollectorPointIdentity(sourcestream.RawInput{SourceID: batch.SourceID, Input: sourcestream.SourceInput{ResourceRef: member.Input.ResourceRef, Data: member.Input.Data}})
				if !ok {
					return result, nil
				}
				if differentPlan {
					blockedPoints[id] = struct{}{}
				} else if _, blocked := blockedPoints[id]; blocked {
					return result, nil
				}
			}
		}
		if differentPlan {
			continue
		}
		if bytes+len(next.Data) > maxBytes || members+len(batch.Members) > 8*repo.MaxProgramSourceSampleBatch {
			break
		}
		result = append(result, batch)
		members += len(batch.Members)
		bytes += len(next.Data)
	}
	return result, nil
}

func processIndependentAfterPaused(ctx context.Context, stream collectorStoredReader, head *nats.Msg, partition int, first collectorEnvelope, committed map[string][32]byte, process func(context.Context, collectorEnvelope) error) {
	metadata, err := head.Metadata()
	if err != nil || metadata.Sequence.Stream == 0 || len(first.Plans) != 1 {
		return
	}
	blocked := make(map[string]struct{})
	addPoints := func(batch collectorEnvelope) ([]string, bool) {
		if len(batch.Plans) != 1 || len(batch.Members) == 0 {
			return nil, false
		}
		points := make([]string, 0, len(batch.Members))
		for _, member := range batch.Members {
			id, ok := sourcestream.CollectorPointIdentity(sourcestream.RawInput{SourceID: batch.SourceID, Input: sourcestream.SourceInput{ResourceRef: member.Input.ResourceRef, Data: member.Input.Data}})
			if !ok {
				return nil, false
			}
			points = append(points, id)
		}
		return points, true
	}
	points, ok := addPoints(first)
	if !ok {
		return
	}
	for _, id := range points {
		blocked[id] = struct{}{}
	}
	sequence := metadata.Sequence.Stream
	filter := fmt.Sprintf("%s%d.*", partitionedCollectorPrefix, partition)
	bytes := len(head.Data)
	for scanned := 0; scanned < 16 && bytes < 4<<20 && ctx.Err() == nil; scanned++ {
		attempt, cancel := context.WithTimeout(ctx, time.Second)
		next, err := stream.GetMsg(attempt, sequence+1, jetstream.WithGetMsgSubject(filter))
		cancel()
		if err != nil || next == nil || next.Sequence <= sequence || bytes+len(next.Data) > 4<<20 {
			return
		}
		sequence = next.Sequence
		bytes += len(next.Data)
		batch, err := decodePartitionedCollectorBatch(&nats.Msg{Subject: next.Subject, Header: next.Header, Data: next.Data}, partition)
		if err != nil {
			return
		}
		points, ok = addPoints(batch)
		if !ok {
			return
		}
		independent := true
		for _, id := range points {
			if _, exists := blocked[id]; exists {
				independent = false
				break
			}
		}
		if independent {
			digest, digestErr := collectorEnvelopeDigest(batch)
			if digestErr != nil {
				return
			}
			if previous, exists := committed[batch.MessageID]; exists && previous == digest {
				continue
			}
			if err := process(ctx, batch); err == nil {
				committed[batch.MessageID] = digest
				continue
			} else if !collectorReferenceDeferred(err) {
				return
			}
		}
		for _, id := range points {
			blocked[id] = struct{}{}
		}
	}
}
