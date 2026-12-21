package repo

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"time"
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

type ReplicaSampleNotification struct {
	RecordID   string          `json:"recordId"`
	Time       int64           `json:"time"`
	Quality    string          `json:"quality"`
	Sample     json.RawMessage `json:"sample"`
	ReceivedAt int64           `json:"receivedAt"`
}
