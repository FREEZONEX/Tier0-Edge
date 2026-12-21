package sourcestreamworker

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"backend/internal/domain/sourcestream"
	"backend/internal/repo"
	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
)

// One bounded, lossy retention policy applies to all four business streams.
// Expiry is measured from ingress, not renewed by outbox/retry hops.
type messagePolicy struct {
	maxAge   time.Duration
	maxMsgs  int64
	maxBytes int64
}

func loadMessagePolicy() (messagePolicy, error) {
	p := messagePolicy{maxAge: time.Hour, maxMsgs: 100000, maxBytes: 1024 * 1024 * 1024}
	for _, field := range []struct {
		name string
		set  func(int64)
		max  int64
	}{
		{"SOURCE_STREAM_MESSAGE_MAX_AGE_SECONDS", func(v int64) { p.maxAge = time.Duration(v) * time.Second }, int64((365 * 24 * time.Hour) / time.Second)},
		{"SOURCE_STREAM_MESSAGE_MAX_MSGS", func(v int64) { p.maxMsgs = v }, 1<<63 - 1},
		{"SOURCE_STREAM_MESSAGE_MAX_BYTES", func(v int64) { p.maxBytes = v }, 1<<63 - 1},
	} {
		value := strings.TrimSpace(os.Getenv(field.name))
		if value == "" {
			continue
		}
		n, err := strconv.ParseInt(value, 10, 64)
		if err != nil || n <= 0 || n > field.max {
			return p, fmt.Errorf("invalid positive message limit: %s", field.name)
		}
		field.set(n)
	}
	return p, nil
}

func (p messagePolicy) apply(config *nats.StreamConfig) {
	config.MaxAge, config.MaxMsgs, config.MaxBytes = p.maxAge, p.maxMsgs, p.maxBytes
	config.Discard = nats.DiscardOld
	// DuplicateWindow cannot exceed MaxAge when testing short retention.
	if config.Duplicates > p.maxAge {
		config.Duplicates = p.maxAge
	}
}

func sampleRawStreamConfig(name, subject string, maxMsgs, maxBytes int64) (nats.StreamConfig, error) {
	if name == "" || subject == "" || maxMsgs <= 0 || maxBytes <= 0 {
		return nats.StreamConfig{}, fmt.Errorf("invalid sample RAW stream limits or identity")
	}
	return nats.StreamConfig{
		Name: name, Subjects: []string{subject}, Storage: nats.FileStorage,
		Retention: nats.WorkQueuePolicy, Discard: nats.DiscardNew,
		MaxMsgs: maxMsgs, MaxBytes: maxBytes, Replicas: 1,
		Compression: nats.S2Compression,
	}, nil
}

func (p messagePolicy) deadline(subject string, payload []byte, published time.Time) time.Time {
	at := published
	switch {
	case strings.HasPrefix(subject, "tier0.raw.source."):
		var timing struct {
			MessageID string `json:"messageId"`
			Input     struct {
				ReceivedAt int64 `json:"receivedAt"`
			} `json:"input"`
		}
		if json.Unmarshal(payload, &timing) == nil {
			return p.rawDeadline(sourcestream.RawInput{MessageID: timing.MessageID, Input: sourcestream.SourceInput{ReceivedAt: timing.Input.ReceivedAt}}, published)
		}
	case strings.HasPrefix(subject, "tier0.events.topic."):
		var event struct {
			ReceivedAt time.Time `json:"receivedAt"`
		}
		if json.Unmarshal(payload, &event) == nil && !event.ReceivedAt.IsZero() {
			at = event.ReceivedAt
		}
	case strings.HasPrefix(subject, "tier0.delivery.task."):
		var task struct {
			ReceivedAt int64 `json:"receivedAt"`
		}
		if json.Unmarshal(payload, &task) == nil && task.ReceivedAt > 0 {
			at = time.UnixMilli(task.ReceivedAt)
		}
	}
	return p.ingressDeadline(at, published)
}

func (p messagePolicy) newRawID(receivedAt int64) string {
	id := uuid.New()
	now := time.Now()
	at := now
	if receivedAt > 0 {
		at = time.UnixMilli(receivedAt)
	}
	return repo.StreamRawMessageID(id[:], p.ingressDeadline(at, now))
}

func (p messagePolicy) rawDeadline(raw sourcestream.RawInput, published time.Time) time.Time {
	at := published
	if raw.Input.ReceivedAt > 0 {
		at = time.UnixMilli(raw.Input.ReceivedAt)
	}
	deadline := p.ingressDeadline(at, published)
	if sealed := repo.StreamRawExpiry(raw.MessageID); sealed > 0 && sealed < deadline.UnixMilli() {
		return time.UnixMilli(sealed)
	}
	return deadline
}

func (p messagePolicy) ingressDeadline(at, published time.Time) time.Time {
	// A producer timestamp cannot extend the server's retention window.
	if at.IsZero() || (!published.IsZero() && at.After(published)) {
		at = published
	}
	return at.Add(p.maxAge)
}
