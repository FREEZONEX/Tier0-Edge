package cluster

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"backend/internal/domain/unsv2"
	"backend/internal/repo"
	"golang.org/x/sync/semaphore"
)

const (
	storageSampleAppendAction    = "appendSampleBatch"
	storageSampleAppendAckAction = "sampleBatchAcks"
	storageSampleAppendAckPoll   = 15 * time.Millisecond
)

var errSampleBatchRequired = &unsv2.Fault{Code: "FLEET_SAMPLE_BATCH_REQUIRED", Message: "Fleet Sample delivery requires appendSampleBatch and sampleBatchAcks"}

// Older queued Record writes may also carry a Sample. Sending their Record
// acknowledgement alone must never retire the attached Sample.
func carriesStorageSample(d repo.CollectionStorageDelivery) bool {
	if d.Kind == "sample" {
		return true
	}
	if d.Kind != "create" && d.Kind != "upsert" {
		return false
	}
	var value struct {
		Sample json.RawMessage `json:"sample"`
	}
	return json.Unmarshal(d.Value, &value) == nil && len(value.Sample) != 0 && !bytes.Equal(value.Sample, []byte("null"))
}

type storageSampleAppendBatch struct {
	BatchID            string          `json:"batchId"`
	SourceCollectionID string          `json:"sourceCollectionId"`
	Hash               string          `json:"hash"`
	Samples            json.RawMessage `json:"samples"`
	items              []json.RawMessage
}

type storageSampleAppendRow struct {
	RecordID      string          `json:"recordId"`
	Time          int64           `json:"time"`
	Quality       string          `json:"quality,omitempty"`
	Sample        json.RawMessage `json:"sample"`
	LegacyEventID string          `json:"legacyEventId,omitempty"`
	LegacyHash    string          `json:"legacyHash,omitempty"`
}

type storageSampleAppendFailure struct {
	Index int    `json:"index"`
	Code  string `json:"code"`
}

// Missing and null indices must not silently become a failure for row zero:
// the Edge treats every other row as confirmed.
func (f *storageSampleAppendFailure) UnmarshalJSON(data []byte) error {
	var wire struct {
		Index *int   `json:"index"`
		Code  string `json:"code"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.Index == nil || *wire.Index < 0 || wire.Code == "" {
		return errStorageBatchReceipt
	}
	f.Index, f.Code = *wire.Index, wire.Code
	return nil
}

type storageSampleAppendAck struct {
	BatchID  string                       `json:"batchId"`
	Hash     string                       `json:"hash"`
	Count    int                          `json:"count"`
	Failures []storageSampleAppendFailure `json:"failures,omitempty"`
}

type storageSampleAppendAcks struct {
	Acks []storageSampleAppendAck `json:"acks"`
}

type storageSampleAppendAdmission struct {
	Accepted bool `json:"accepted"`
}

func (storageSampleAppendAdmission) HTTPStatus() int { return http.StatusAccepted }

func storageSampleAppendHash(samples json.RawMessage) string {
	sum := sha256.Sum256(samples)
	return hex.EncodeToString(sum[:])
}

func (ack storageSampleAppendAck) matches(batch storageSampleAppendBatch, count int) bool {
	if ack.BatchID != batch.BatchID || ack.Hash != batch.Hash || ack.Count != count {
		return false
	}
	previous := -1
	for _, failure := range ack.Failures {
		if failure.Index <= previous || failure.Index >= count || failure.Code == "" {
			return false
		}
		previous = failure.Index
	}
	return true
}

// Only a durable receipt, pushed on WSS or queried after HTTP admission,
// can retire a local batch.
func (s *Service) sendStorageSampleAppend(ctx context.Context, conn storageConnection, target, source, batchID string, rows []storageSampleAppendRow) (storageSampleAppendAck, error) {
	s.storageCollectionLimits(ctx, conn, target)
	samples, err := json.Marshal(rows)
	if err != nil {
		return storageSampleAppendAck{}, err
	}
	return s.sendStorageSampleAppendBody(ctx, conn, target, source, batchID, samples, len(rows))
}

// A cloud 202 may wait on another replica's append worker. Probe immediately,
// then space out empty HTTPS replies without changing the delivery deadline.
func (c storageConnection) sampleAckDelay(misses uint) time.Duration {
	if c.CenterType == "cloud" && supportsDataSocket(c) {
		return storageSampleAppendAckPoll << min(misses, 3)
	}
	return storageSampleAppendAckPoll
}

func (s *Service) sendStorageSampleAppendBody(ctx context.Context, conn storageConnection, target, source, batchID string, samples json.RawMessage, count int) (storageSampleAppendAck, error) {
	hash := storageSampleAppendHash(samples)
	if batchID == "" {
		// Legacy leases can contain a different set of remaining members after
		// restart. The payload-derived ID never reuses an ID for new membership.
		batchID = storageSampleAppendHash([]byte(source + "/" + hash))
	}
	batch := storageSampleAppendBatch{BatchID: batchID, SourceCollectionID: source, Hash: hash, Samples: samples}
	bounded, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	s.mu.Lock()
	if s.sampleAppendCredit == nil {
		s.sampleAppendCredit = semaphore.NewWeighted(storageSampleInFlightBytes)
		s.sampleAppendSlots = make(chan struct{}, storageWindowMax)
	}
	credit := s.sampleAppendCredit
	slots := s.sampleAppendSlots
	s.mu.Unlock()
	select {
	case slots <- struct{}{}:
		defer func() { <-slots }()
	case <-bounded.Done():
		return storageSampleAppendAck{}, bounded.Err()
	}
	if err := credit.Acquire(bounded, int64(len(samples))); err != nil {
		return storageSampleAppendAck{}, err
	}
	defer credit.Release(int64(len(samples)))
	raw, err := s.callStorageConsumer(bounded, conn, "storage.target", target, "", map[string]any{
		"action": storageSampleAppendAction, "appendBatch": batch,
	})
	request := map[string]any{"action": storageSampleAppendAckAction, "batchIds": []string{batchID}}
	direct := s.storageTransport(conn).receipt == receiptInline
	if direct && errors.Is(err, errStorageReplyLost) && bounded.Err() == nil {
		// The write may already be durable. Query once over the same selected
		// protocol. The outbox owns retry of the original immutable batch.
		raw, err = s.callStorageConsumer(bounded, conn, "storage.target", target, "", request)
	}
	if err != nil {
		s.resetStoragePeerLimits(conn, err)
		return storageSampleAppendAck{}, err
	}
	if !direct {
		var admission storageSampleAppendAdmission
		if json.Unmarshal(raw, &admission) != nil || !admission.Accepted {
			return storageSampleAppendAck{}, errStorageBatchReceipt
		}
	}
	for misses := uint(0); ; misses++ {
		if !direct {
			raw, err = s.callStorageConsumer(bounded, conn, "storage.target", target, "", request)
			if err != nil {
				return storageSampleAppendAck{}, err
			}
		}
		var response storageSampleAppendAcks
		if json.Unmarshal(raw, &response) != nil || len(response.Acks) > 1 {
			return storageSampleAppendAck{}, errStorageBatchReceipt
		}
		if len(response.Acks) == 1 {
			ack := response.Acks[0]
			if !ack.matches(batch, count) {
				return storageSampleAppendAck{}, errStorageBatchReceipt
			}
			return ack, nil
		}
		if direct {
			return storageSampleAppendAck{}, errStorageBatchReceipt
		}
		timer := time.NewTimer(conn.sampleAckDelay(misses))
		select {
		case <-bounded.Done():
			timer.Stop()
			return storageSampleAppendAck{}, bounded.Err()
		case <-timer.C:
		}
	}
}
