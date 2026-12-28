package cluster

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"backend/internal/domain/unsv2"
	"backend/internal/fleetlink"
	"backend/internal/repo"
	"golang.org/x/sync/semaphore"
)

const (
	storageSampleAppendAction    = "appendSampleBatch"
	storageSampleAppendAckAction = "sampleBatchAcks"
)

var errSampleBatchRequired = &unsv2.Fault{Code: "FLEET_SAMPLE_BATCH_REQUIRED", Message: "Fleet Sample delivery requires a committed appendSampleBatch receipt"}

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
	Accepted bool                     `json:"accepted,omitempty"`
	Acks     []storageSampleAppendAck `json:"acks"`
}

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

// 仅与冻结批次完全匹配的最终回执可以推进发件箱。
func (s *Service) sendStorageSampleAppend(ctx context.Context, conn storageConnection, target, source, batchID string, rows []storageSampleAppendRow) (storageSampleAppendAck, error) {
	s.storageCollectionLimits(ctx, conn, target)
	samples, err := json.Marshal(rows)
	if err != nil {
		return storageSampleAppendAck{}, err
	}
	return s.sendStorageSampleAppendBody(ctx, conn, target, source, batchID, samples, len(rows))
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
	raw, err := s.callStorageConsumer(bounded, conn, "storage.target", target, "", map[string]any{
		"action": storageSampleAppendAction, "appendBatch": batch,
	})
	// 新请求直接取得持久回执。仅在响应丢失，或切换期间收到旧 HTTP 受理结果时，
	// 按原批查证一次。仍无有效回执就把原批留在持久发件箱。
	var response storageSampleAppendAcks
	if err == nil && json.Unmarshal(raw, &response) != nil {
		return storageSampleAppendAck{}, errStorageBatchReceipt
	}
	acceptedOnly := err == nil && response.Accepted && response.Acks == nil && s.storageTransport(conn).name == fleetlink.HTTPS
	if (errors.Is(err, errStorageReplyLost) || acceptedOnly) && bounded.Err() == nil {
		raw, err = s.callStorageConsumer(bounded, conn, "storage.target", target, "", map[string]any{
			"action": storageSampleAppendAckAction, "batchIds": []string{batchID},
		})
		response = storageSampleAppendAcks{}
		if err == nil && json.Unmarshal(raw, &response) != nil {
			return storageSampleAppendAck{}, errStorageBatchReceipt
		}
	}
	if err != nil {
		s.resetStoragePeerLimits(conn, err)
		return storageSampleAppendAck{}, err
	}
	if len(response.Acks) != 1 || !response.Acks[0].matches(batch, count) {
		return storageSampleAppendAck{}, errStorageBatchReceipt
	}
	return response.Acks[0], nil
}

func (s *Service) acquireAppendCredit(ctx context.Context, size int64) (func(), error) {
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

	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if err := credit.Acquire(ctx, size); err != nil {
		<-slots
		return nil, err
	}
	return func() { credit.Release(size); <-slots }, nil
}
