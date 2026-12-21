package repo

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"
)

const ReplicaSampleNoticeOrigin = "replica-sample-batch"
const ReplicaSampleNoticeVersion = 1
const ReplicaSampleNoticeMaxItems = 1024
const ReplicaSampleNoticeMaxBytes = 900 * 1024

// ReplicaSampleNotice is an internal broker envelope, distinct from the
// unchanged ordinary metadata event. Each sample retains its original value
// and ingress clock; Topic consumers reconstruct ordinary logical identities.
type ReplicaSampleNotice struct {
	Origin          string          `json:"origin"`
	Version         int             `json:"version"`
	MessageID       string          `json:"messageId"`
	BatchID         string          `json:"batchId"`
	CollectionID    string          `json:"collectionId"`
	MetadataTopicID string          `json:"metadataTopicId"`
	Page            int             `json:"page"`
	Count           int             `json:"count"`
	ReceivedAt      time.Time       `json:"receivedAt"`
	Samples         json.RawMessage `json:"samples"`
}

func (notice ReplicaSampleNotice) ExpectedMessageID() string {
	notice.MessageID = ""
	payload, err := json.Marshal(notice)
	if err != nil {
		return ""
	}
	hash := sha256.Sum256(payload)
	return "replica-samples:" + hex.EncodeToString(hash[:])
}

// ReplicaSampleLogicalMessageID matches sampleEvent -> metadata routing in the
// ordinary writer, so partial Topic expansion replays through existing receipts.
func ReplicaSampleLogicalMessageID(collection, topic, record string, millis int64) string {
	identity, _ := json.Marshal([]any{"sample:" + strconv.FormatInt(millis, 10), 0, collection, record})
	hash := sha256.Sum256(identity)
	outputID := "program-output-" + hex.EncodeToString(hash[:])
	identity, _ = json.Marshal([3]string{outputID, collection, topic})
	hash = sha256.Sum256(identity)
	return "metadata:" + hex.EncodeToString(hash[:])
}

// Reconstruct the ordinary wire only for a Topic's logical subscriber or DLQ;
// Collection-only consumption never expands individual business payloads.
func ReplicaSampleLogicalEvent(collection, topic string, record ReplicaSampleNotification) ([]byte, error) {
	wire := metadataEventWire{Origin: "metadata", CollectionID: collection, MetadataTopicID: topic,
		RecordID: record.RecordID, ReceivedAt: time.UnixMilli(record.ReceivedAt).UTC(), Change: "sample",
		MessageID: ReplicaSampleLogicalMessageID(collection, topic, record.RecordID, record.Time),
		Data: struct {
			RecordID string          `json:"recordId"`
			Record   any             `json:"record"`
			Sample   json.RawMessage `json:"sample"`
			Time     int64           `json:"time"`
			Quality  string          `json:"quality,omitempty"`
		}{record.RecordID, nil, record.Sample, record.Time, record.Quality},
	}
	return json.Marshal(wire)
}

// PublishReplicaSampleNotifications confirms bounded physical envelopes, not
// individual points. A failed page leaves the same durable intent retryable.
func PublishReplicaSampleNotifications(ctx context.Context, db *gorm.DB, collectionID, batchID string, intent ReplicaSampleNotificationIntent) error {
	transport, _ := db.Config.Plugins["uns-direct-resource-events"].(*resourceEventTransport)
	if transport == nil {
		return errors.New("replica sample notification transport unavailable")
	}
	records := intent.Samples
	if intent.rawSamples != nil {
		if err := json.Unmarshal(intent.rawSamples, &records); err != nil {
			return err
		}
		for i := range records {
			records[i].ReceivedAt = intent.receivedAt
		}
	}
	encoded := make([]json.RawMessage, len(records))
	for i, sample := range records {
		var err error
		encoded[i], err = json.Marshal(sample)
		if err != nil {
			return err
		}
	}
	topics := append([]string{""}, intent.Topics...)
	publisher := transport.publisher.Load().(ResourceEventBatchPublisher)
	messages := make([]ResourceEventNotification, 0, 32)
	bytes := 0
	flush := func() error {
		if len(messages) == 0 {
			return nil
		}
		failures := publisher(WithStrictResourceNotifications(ctx, true), messages)
		if len(failures) != len(messages) {
			return errors.New("replica sample notification result count mismatch")
		}
		for _, failure := range failures {
			if failure != nil {
				return failure
			}
		}
		messages = messages[:0]
		bytes = 0
		return nil
	}
	for _, topic := range topics {
		page := 0
		for start := 0; start < len(encoded); {
			notice := ReplicaSampleNotice{Origin: ReplicaSampleNoticeOrigin, Version: ReplicaSampleNoticeVersion,
				BatchID: batchID, CollectionID: collectionID, MetadataTopicID: topic, Page: page, Samples: json.RawMessage("[]")}
			// Reserve the fixed digest and worst timestamp/count encoding once. The
			// final exact check remains authoritative, including JSON escaping.
			notice.MessageID = "replica-samples:" + strings.Repeat("0", 64)
			notice.Count = ReplicaSampleNoticeMaxItems
			notice.ReceivedAt = time.UnixMilli(253402300799999).UTC()
			header, err := json.Marshal(notice)
			if err != nil {
				return err
			}
			body := make([]byte, 0, min(ReplicaSampleNoticeMaxBytes, 4096))
			body = append(body, '[')
			end := start
			var receivedAt int64
			for end < len(encoded) && end-start < ReplicaSampleNoticeMaxItems {
				if len(header)+len(body)+len(encoded[end])+2 > ReplicaSampleNoticeMaxBytes {
					break
				}
				if end > start {
					body = append(body, ',')
				}
				body = append(body, encoded[end]...)
				receivedAt = max(receivedAt, records[end].ReceivedAt)
				end++
			}
			if end == start {
				return ErrInvalidArgument
			}
			body = append(body, ']')
			notice.Count = end - start
			notice.ReceivedAt = time.UnixMilli(receivedAt).UTC()
			notice.Samples = body
			notice.MessageID = notice.ExpectedMessageID()
			payload, err := json.Marshal(notice)
			if err != nil {
				return err
			}
			if len(payload) > ReplicaSampleNoticeMaxBytes {
				return ErrInvalidArgument
			}
			if len(messages) == cap(messages) || bytes+len(payload) > resourceNotificationMaxBytes {
				if err := flush(); err != nil {
					return err
				}
			}
			messages = append(messages, ResourceEventNotification{Subject: MetadataEventSubject(topic, collectionID), ID: notice.MessageID, Data: payload, ReceivedAt: notice.ReceivedAt})
			bytes += len(payload)
			start = end
			page++
		}
	}
	return flush()
}

type ReplicaSampleNotification struct {
	RecordID   string          `json:"recordId"`
	Time       int64           `json:"time"`
	Quality    string          `json:"quality"`
	Sample     json.RawMessage `json:"sample"`
	ReceivedAt int64           `json:"receivedAt"`
}
type ReplicaSampleNotificationIntent struct {
	Topics     []string                    `json:"topics"`
	Samples    []ReplicaSampleNotification `json:"samples"`
	rawSamples json.RawMessage
	receivedAt int64
}

// New receipts keep the already-frozen append body as one JSONB string rather
// than constructing and parsing a second per-point JSONB object tree. Keeping
// the samples key with a different type makes older readers fail closed: they
// retain the pending intent instead of treating it as an empty successful list.
func EncodeReplicaSampleNotificationIntent(topics []string, receivedAt int64, samples json.RawMessage) ([]byte, error) {
	return json.Marshal(struct {
		Topics     []string `json:"topics"`
		ReceivedAt int64    `json:"receivedAt"`
		Samples    string   `json:"samples"`
	}{topics, receivedAt, string(samples)})
}

func (intent *ReplicaSampleNotificationIntent) UnmarshalJSON(payload []byte) error {
	var wire struct {
		Topics     []string        `json:"topics"`
		ReceivedAt int64           `json:"receivedAt"`
		Samples    json.RawMessage `json:"samples"`
	}
	if err := json.Unmarshal(payload, &wire); err != nil {
		return err
	}
	*intent = ReplicaSampleNotificationIntent{Topics: wire.Topics}
	if len(wire.Samples) > 0 && wire.Samples[0] == '"' {
		var samples string
		if err := json.Unmarshal(wire.Samples, &samples); err != nil {
			return err
		}
		if wire.ReceivedAt <= 0 {
			return ErrInvalidArgument
		}
		intent.rawSamples = json.RawMessage(samples)
		intent.receivedAt = wire.ReceivedAt
		return nil
	}
	return json.Unmarshal(wire.Samples, &intent.Samples)
}

// Freeze the same Topic routes as ordinary writes, once while the Collection
// metadata gate is held. Later retries never deliver history to a newly bound Topic.
func ReplicaSampleNotificationTopics(tx *gorm.DB, collectionID string) ([]string, error) {
	var topics []string
	err := tx.Table("public.uns_meta").Where("kind='topic' AND deleted_at=0 AND data->>'collectionId'=? AND COALESCE(data->>'viewMode','records') IN ('records','')", collectionID).Order("id").Limit(1001).Pluck("id", &topics).Error
	if err != nil {
		return nil, err
	}
	if len(topics) > 1000 {
		return nil, ErrInvalidArgument
	}
	return topics, nil
}
