package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"backend/internal/domain/unsv2"
	"backend/internal/infra/outbox"
	"backend/internal/repo"
)

const streamOutputConsumer = "stream-output"

// 只在发布预检调用，最终写权限和 Schema 由云端对每次提交重新检查。
func (s *Service) DescribeProgramCloudOutput(ctx context.Context, collection string) (repo.ProgramCloudTarget, error) {
	c, err := s.storageConnection()
	if err != nil {
		return repo.ProgramCloudTarget{}, err
	}
	bounded, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	raw, err := s.callStorageConsumer(bounded, c, "storage.target", collection, streamOutputConsumer, map[string]any{"action": "describeStreamOutput"})
	var response struct {
		Writable bool `json:"writable"`
	}
	if err != nil {
		code := programCloudDeliveryError(err)
		return repo.ProgramCloudTarget{}, &unsv2.Fault{Code: code, Message: "Center Collection output preflight failed", Retryable: code == "CLOUD_OUTPUT_UNAVAILABLE" || code == "STREAM_OUTPUT_UNAVAILABLE"}
	}
	target := repo.ProgramCloudTarget{CenterID: c.CenterID, NodeID: c.NodeID, CollectionID: collection}
	if json.Unmarshal(raw, &response) != nil || !response.Writable {
		return target, ErrInvalid
	}
	if !target.Valid() {
		return target, ErrInvalid
	}
	return target, nil
}

// 历史事件仅使用原节点和中心；当前连接改变后不能重定向到另一云端。
func (s *Service) programCloudConnection(target repo.ProgramCloudTarget) (storageConnection, error) {
	if !target.Valid() {
		return storageConnection{}, ErrInvalid
	}
	current, err := s.storageConnection()
	if errors.Is(err, ErrHostCannotConnect) {
		return storageConnection{}, err
	}
	if err == nil && current.CenterID == target.CenterID && current.NodeID == target.NodeID {
		return current, nil
	}
	entries, err := os.ReadDir(s.cfg.IdentityDir)
	if err != nil {
		return storageConnection{}, err
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "connection-archive-") || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(s.cfg.IdentityDir, entry.Name()))
		if err != nil {
			return storageConnection{}, err
		}
		var saved storageConnection
		if json.Unmarshal(raw, &saved) == nil && saved.CenterID == target.CenterID && saved.NodeID == target.NodeID {
			return saved, nil
		}
	}
	return storageConnection{}, errors.New("ORIGINAL_CENTER_UNAVAILABLE")
}

func (s *Service) DeliverProgramCloudOutputBatch(ctx context.Context, events []repo.OutboxEvent) map[string]error {
	results := map[string]error{}
	if len(events) == 0 {
		return results
	}
	sort.SliceStable(events, func(i, j int) bool { return events[i].ID < events[j].ID })
	for _, event := range events {
		results[event.EventID] = outbox.ErrYieldStorageBatch
	}
	head := events[0]
	var first repo.ProgramCloudEnvelope
	if json.Unmarshal(head.Payload, &first) != nil || first.Delivery.EventID != head.EventID || !first.Target.Valid() {
		results[head.EventID] = ErrInvalid
		return results
	}
	var prior int64
	err := repo.GetUnsConn(ctx).Table("uns_collection_storage_outbox").
		Where("aggregate_id=? AND id<? AND status='pending'", head.AggregateID, head.ID).Count(&prior).Error
	conn, connectionErr := s.programCloudConnection(first.Target)
	if err != nil || connectionErr != nil || prior != 0 {
		results[head.EventID] = errors.New("CLOUD_OUTPUT_UNAVAILABLE")
		return results
	}
	limits := s.storageSendLimits(conn)
	const action = "commitStreamOutputBatch"
	size := storageRequestSize(first.Target.CollectionID, action)
	batch := make([]repo.ProgramCloudDelivery, 0, min(limits.Stream, len(events)))
	ids := make([]string, 0, cap(batch))
	for _, event := range events[:min(limits.Stream, len(events))] {
		var item repo.ProgramCloudEnvelope
		if json.Unmarshal(event.Payload, &item) != nil || item.Target != first.Target || item.Delivery.EventID != event.EventID {
			break
		}
		encodedBytes := len(storageJSON(item.Delivery))
		if len(batch) > 0 {
			encodedBytes++
		}
		if size+encodedBytes > limits.MaxRequestBytes {
			break
		}
		size += encodedBytes
		batch = append(batch, item.Delivery)
		ids = append(ids, event.EventID)
	}
	if len(batch) == 0 {
		results[head.EventID] = ErrInvalid
		return results
	}
	receipts, err := s.submitStorageDeliveries(ctx, conn, first.Target.CollectionID, streamOutputConsumer, action, batch, ids)
	if err == nil && completeProgramCloudOutputReceipts(batch, receipts) {
		for _, id := range ids {
			results[id] = nil
		}
	} else if errors.Is(err, errStorageBatchReceipt) {
		results[head.EventID] = errStorageBatchReceipt
	} else {
		results[head.EventID] = errors.New(programCloudDeliveryError(err))
	}
	return results
}

// A Stream batch commits atomically. Only a complete, unique receipt set for
// the submitted events can release its queue rows, including after a lost ACK.
func completeProgramCloudOutputReceipts(batch []repo.ProgramCloudDelivery, receipts map[string]bool) bool {
	if len(receipts) != len(batch) {
		return false
	}
	for _, delivery := range batch {
		if !receipts[delivery.EventID] {
			return false
		}
	}
	return true
}

func programCloudDeliveryError(err error) string {
	var peer *fleetPeerError
	if errors.As(err, &peer) {
		if knownStreamOutputCode(peer.Code) {
			return peer.Code
		}
		if peer.Status == 403 {
			return "STREAM_OUTPUT_NODE_DENIED"
		}
	}
	return "CLOUD_OUTPUT_UNAVAILABLE"
}

func knownStreamOutputCode(code string) bool {
	switch code {
	case "STREAM_OUTPUT_INVALID_REQUEST", "STREAM_OUTPUT_NODE_DENIED", "STREAM_OUTPUT_TARGET_DENIED", "STREAM_OUTPUT_EVENT_CONFLICT", "STREAM_OUTPUT_RECORD_CONFLICT", "STREAM_OUTPUT_CONFLICT", "STREAM_OUTPUT_TARGET_UNAVAILABLE", "STREAM_OUTPUT_SCHEMA_MISMATCH", "STREAM_OUTPUT_UNAVAILABLE":
		return true
	}
	return false
}
