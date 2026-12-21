package sourcestreamworker

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"backend/internal/domain/sourcestream"
	"backend/internal/repo"
	"github.com/nats-io/nats.go"
)

const durableCollectorSubjectPrefix = "tier0.sample.raw.source."
const durableCollectorStream = "TIER0_SOURCE_SAMPLE_RAW"
const durableCollectorConsumer = "tier0-sample-raw-v1"

func ensureDurableCollectorStream(ctx context.Context, js nats.JetStreamContext, maxMsgs, maxBytes int64) error {
	return ensureSampleRawStream(ctx, js, durableCollectorStream, durableCollectorSubjectPrefix+"*", maxMsgs, maxBytes)
}

func ensureSampleRawStream(ctx context.Context, js nats.JetStreamContext, name, subject string, maxMsgs, maxBytes int64) error {
	return ensureSampleRawStreamSubjects(ctx, js, name, []string{subject}, maxMsgs, maxBytes)
}

func ensureSampleRawStreamSubjects(ctx context.Context, js nats.JetStreamContext, name string, subjects []string, maxMsgs, maxBytes int64) error {
	if js == nil || len(subjects) == 0 || slices.Contains(subjects, "") {
		return repo.ErrInvalidArgument
	}
	config, err := sampleRawStreamConfig(name, subjects[0], maxMsgs, maxBytes)
	if err != nil {
		return err
	}
	config.Subjects = slices.Clone(subjects)
	info, err := js.StreamInfo(config.Name, nats.Context(ctx))
	if errors.Is(err, nats.ErrStreamNotFound) {
		info, err = js.AddStream(&config, nats.Context(ctx))
		if err != nil {
			// Another worker may have created the stream concurrently.
			info, err = js.StreamInfo(config.Name, nats.Context(ctx))
		}
	}
	if err != nil {
		return err
	}
	current := info.Config
	if !slices.Equal(current.Subjects, config.Subjects) || current.Storage != config.Storage ||
		current.Retention != config.Retention || current.Discard != config.Discard || current.MaxAge != 0 ||
		current.MaxMsgs != maxMsgs || current.MaxBytes != maxBytes || current.MaxMsgsPerSubject > 0 ||
		current.NoAck || current.Sealed || current.AllowRollup || current.DenyDelete || current.DenyPurge ||
		current.Replicas != config.Replicas || current.Mirror != nil || len(current.Sources) != 0 {
		return fmt.Errorf("SourceStream.durableRawConfigurationConflict: %w", repo.ErrConflict)
	}
	if current.Compression != config.Compression {
		current.Compression = config.Compression
		if _, err := js.UpdateStream(&current, nats.Context(ctx)); err != nil {
			return fmt.Errorf("SourceStream.durableRawCompressionUpdateFailed: %w", err)
		}
	}
	return nil
}

func openDurableCollectorConsumer(ctx context.Context, js nats.JetStreamContext) (*nats.Subscription, error) {
	return openSampleRawConsumer(ctx, js, durableCollectorStream, durableCollectorConsumer, durableCollectorSubjectPrefix+"*")
}

func openSampleRawConsumer(ctx context.Context, js nats.JetStreamContext, stream, consumer, subject string) (*nats.Subscription, error) {
	if js == nil || stream == "" || consumer == "" || subject == "" {
		return nil, repo.ErrInvalidArgument
	}
	config := &nats.ConsumerConfig{Durable: consumer, FilterSubject: subject,
		AckPolicy: nats.AckExplicitPolicy, AckWait: workerAckWait, MaxDeliver: -1, MaxAckPending: 1, DeliverPolicy: nats.DeliverAllPolicy}
	info, err := js.ConsumerInfo(stream, config.Durable, nats.Context(ctx))
	if errors.Is(err, nats.ErrConsumerNotFound) {
		info, err = js.AddConsumer(stream, config, nats.Context(ctx))
		if err != nil {
			info, err = js.ConsumerInfo(stream, config.Durable, nats.Context(ctx))
		}
	}
	if err != nil {
		return nil, err
	}
	current := info.Config
	if current.FilterSubject != config.FilterSubject || current.AckPolicy != config.AckPolicy ||
		current.AckWait != config.AckWait || current.MaxDeliver != -1 || current.MaxAckPending != config.MaxAckPending ||
		current.DeliverPolicy != nats.DeliverAllPolicy || current.DeliverSubject != "" || len(current.BackOff) != 0 {
		return nil, fmt.Errorf("SourceStream.durableRawConsumerConfigurationConflict: %w", repo.ErrConflict)
	}
	return js.PullSubscribe(config.FilterSubject, config.Durable, nats.Bind(stream, config.Durable))
}

func consumeDurableCollectorLoop(ctx context.Context, sub *nats.Subscription, process func(context.Context, collectorEnvelope) error) error {
	if sub == nil || process == nil {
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
			if err := consumeDurableCollectorMessage(ctx, messages[0], process); err != nil && ctx.Err() == nil {
				isolationLog.Errorf(ctx, "SourceStream durable collector remains pending: error=%v", err)
			}
		}
	}
	return ctx.Err()
}

func prepareDurableCollectorWindows(raws []sourcestream.RawInput, standard map[sourcestream.ExecutionRef]int, maxPayload int64) ([]mappedPublication, bool) {
	if len(raws) == 0 {
		return nil, false
	}
	converted := slices.Clone(raws)
	for i := range converted {
		raw := &converted[i]
		if !strings.HasPrefix(raw.Input.ResourceRef, "opcua:") || raw.Input.DeliveryID != "" || raw.Input.ReceivedAt <= 0 || len(raw.Plans) == 0 || repo.StreamRawExpiry(raw.MessageID) == 0 {
			return nil, false
		}
		for _, ref := range raw.Plans {
			if standard[ref] <= 0 {
				return nil, false
			}
		}
		digest := sha256.Sum256([]byte(raw.MessageID))
		raw.MessageID = repo.StreamDurableRawMessageID(digest[:])
	}
	var result []mappedPublication
	for start := 0; start < len(converted); {
		end := start + 1
		limit := sourcestream.MaxRawSampleWindowSize
		for _, ref := range converted[start].Plans {
			limit = min(limit, standard[ref])
		}
		for end < len(converted) && end-start < limit && converted[end].SourceID == converted[start].SourceID && slices.Equal(converted[end].Plans, converted[start].Plans) {
			end++
		}
		for {
			batch, err := packDurableCollectorBatch(converted[start:end], standard, maxPayload)
			if err == nil {
				result = append(result, batch)
				break
			}
			if end-start == 1 {
				return nil, false
			}
			end = start + (end-start)/2
		}
		start = end
	}
	return result, true
}

func packDurableCollectorBatch(raws []sourcestream.RawInput, standard map[sourcestream.ExecutionRef]int, maxPayload int64) (mappedPublication, error) {
	if len(raws) == 0 || len(raws) > sourcestream.MaxRawSampleWindowSize || maxPayload <= 256 {
		return mappedPublication{}, repo.ErrInvalidArgument
	}
	first := raws[0]
	if first.SourceID <= 0 || len(first.Plans) == 0 || len(first.Plans) > 1000 {
		return mappedPublication{}, repo.ErrInvalidArgument
	}
	seenPlans := make(map[sourcestream.ExecutionRef]bool, len(first.Plans))
	for _, ref := range first.Plans {
		if ref.SourceID != first.SourceID || standard[ref] < len(raws) || seenPlans[ref] {
			return mappedPublication{}, repo.ErrInvalidArgument
		}
		seenPlans[ref] = true
	}
	frame := collectorFrame[collectorMember[sourcestream.SourceInput]]{
		SourceID: first.SourceID, Plans: first.Plans,
		Members: make([]collectorMember[sourcestream.SourceInput], 0, len(raws)),
	}
	identity := struct {
		SourceID int64                       `json:"sourceId"`
		Plans    []sourcestream.ExecutionRef `json:"plans"`
		Members  []string                    `json:"members"`
	}{SourceID: first.SourceID, Plans: first.Plans, Members: make([]string, 0, len(raws))}
	seen := make(map[string]bool, len(raws))
	var observed int64
	for _, raw := range raws {
		if !repo.IsDurableRawMessageID(raw.MessageID) || seen[raw.MessageID] || raw.SourceID != first.SourceID ||
			!slices.Equal(raw.Plans, first.Plans) || raw.Input.ReceivedAt <= 0 ||
			(raw.Trigger != "" && raw.Trigger != sourcestream.SourceTrigger) || raw.TopicID != 0 || raw.CollectionID != "" || raw.MetadataTopicID != "" || len(raw.Lineage) != 0 {
			return mappedPublication{}, repo.ErrInvalidArgument
		}
		seen[raw.MessageID] = true
		frame.Members = append(frame.Members, collectorMember[sourcestream.SourceInput]{MessageID: raw.MessageID, Input: raw.Input})
		identity.Members = append(identity.Members, raw.MessageID)
		observed = max(observed, raw.Input.ReceivedAt)
	}
	data, err := json.Marshal(identity)
	if err != nil {
		return mappedPublication{}, err
	}
	digest := sha256.Sum256(data)
	frame.MessageID = repo.StreamDurableRawMessageID(digest[:])
	data, err = json.Marshal(frame)
	if err != nil {
		return mappedPublication{}, err
	}
	if int64(len(data))+256 > maxPayload {
		return mappedPublication{}, repo.ErrInvalidArgument
	}
	return mappedPublication{sourceID: first.SourceID, id: frame.MessageID, data: data, receivedAt: observed, members: len(raws)}, nil
}

func publishDurableCollectorBatch(ctx context.Context, js nats.JetStreamContext, sourceID int64, batch mappedPublication) (*nats.PubAck, error) {
	if js == nil || sourceID <= 0 || sourceID != batch.sourceID || batch.members <= 0 || !batch.deadline.IsZero() || !repo.IsDurableRawMessageID(batch.id) {
		return nil, repo.ErrInvalidArgument
	}
	message := nats.NewMsg(durableCollectorSubjectPrefix + strconv.FormatInt(sourceID, 10))
	message.Data = batch.data
	message.Header.Set(nats.MsgIdHdr, batch.id)
	// The packer has already validated each member. Validate the wire
	// contents on the consumer, not again before every publish attempt.
	ack, err := js.PublishMsg(message, nats.ExpectStream(durableCollectorStream), nats.Context(ctx))
	if err != nil {
		return nil, err
	}
	if ack == nil || ack.Stream != durableCollectorStream || ack.Sequence == 0 {
		return nil, repo.ErrConflict
	}
	return ack, nil
}

func publishDurableCollectorUntilAccepted(ctx context.Context, js nats.JetStreamContext, sourceID int64, batch mappedPublication) error {
	return retrySampleRawPublication(ctx, func(attempt context.Context) error {
		_, err := publishDurableCollectorBatch(attempt, js, sourceID, batch)
		return err
	})
}

func retrySampleRawPublication(ctx context.Context, publish func(context.Context) error) error {
	for ctx.Err() == nil {
		attempt, cancel := context.WithTimeout(ctx, mappedBrokerTimeout)
		err := publish(attempt)
		cancel()
		if err == nil {
			return nil
		}
		var brokerErr *nats.APIError
		retryable := errors.Is(err, context.DeadlineExceeded) || errors.Is(err, nats.ErrTimeout) ||
			errors.Is(err, nats.ErrDisconnected) || errors.Is(err, nats.ErrNoResponders) ||
			errors.Is(err, nats.ErrNoStreamResponse) || errors.As(err, &brokerErr) && brokerErr.Code >= 500
		if !retryable {
			return err
		}
		if !pause(ctx, 100*time.Millisecond) {
			return ctx.Err()
		}
	}
	return ctx.Err()
}

func consumeDurableCollectorMessage(ctx context.Context, message *nats.Msg, process func(context.Context, collectorEnvelope) error) error {
	return consumeSampleRawMessage(ctx, message, decodeDurableCollectorBatch, process)
}

func consumeSampleRawMessage(ctx context.Context, message *nats.Msg, decode func(*nats.Msg) (collectorEnvelope, error), process func(context.Context, collectorEnvelope) error) error {
	if message == nil || decode == nil || process == nil {
		return repo.ErrInvalidArgument
	}
	batch, err := decode(message)
	if err == nil {
		stop := refreshRawLeases(ctx, []*nats.Msg{message}, workerAckWait/3)
		operation, cancel := context.WithTimeout(ctx, workerOperationTimeout)
		err = process(operation, batch)
		cancel()
		stop()
	}
	if err != nil {
		return errors.Join(err, message.NakWithDelay(time.Second))
	}
	ackCtx, cancelAck := context.WithTimeout(ctx, mappedBrokerTimeout)
	err = message.AckSync(nats.Context(ackCtx))
	cancelAck()
	if err != nil {
		return errors.Join(err, message.NakWithDelay(time.Second))
	}
	return nil
}

func decodeDurableCollectorBatch(message *nats.Msg) (collectorEnvelope, error) {
	var e collectorEnvelope
	if err := decodeIngress(message.Data, &e); err != nil {
		return e, err
	}
	if e.Members == nil || e.SourceID <= 0 || message.Subject != durableCollectorSubjectPrefix+strconv.FormatInt(e.SourceID, 10) ||
		!repo.IsDurableRawMessageID(e.MessageID) || message.Header.Get(nats.MsgIdHdr) != e.MessageID {
		return e, repo.ErrInvalidArgument
	}
	return e, nil
}
