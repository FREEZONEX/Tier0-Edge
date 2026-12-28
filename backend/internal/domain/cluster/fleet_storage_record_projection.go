package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"time"

	"backend/internal/repo"
)

const storageRecordProjectionAction = "commitRecordProjection"

// An old outbox may contain one Record event with an attached Sample. Its
// projected Record uses a separate receipt, so acknowledging that half cannot
// acknowledge the Sample half or masquerade as the old atomic event.
type storageRecordProjection struct {
	Record     repo.CollectionStorageDelivery `json:"record"`
	LegacyHash string                         `json:"legacyHash"`
}

func projectedStorageRecordID(legacy string) string {
	return repo.FleetProjectedRecordEventID(legacy)
}

func splitStoredRecordProjection(delivery repo.CollectionStorageDelivery) (storageSampleAppendRow, *storageRecordProjection, error) {
	var sample storageSampleAppendRow
	if err := json.Unmarshal(delivery.Value, &sample); err != nil {
		return sample, nil, ErrInvalid
	}
	if len(sample.Sample) == 0 || bytes.Equal(sample.Sample, []byte("null")) {
		return sample, nil, nil
	}
	legacyHash := storageDeliveryHash(delivery)
	var record map[string]json.RawMessage
	if err := json.Unmarshal(delivery.Value, &record); err != nil {
		return sample, nil, ErrInvalid
	}
	delete(record, "sample")
	delete(record, "quality")
	var err error
	delivery.Value, err = json.Marshal(record)
	if err != nil {
		return sample, nil, err
	}
	sample.LegacyEventID, sample.LegacyHash = delivery.EventID, legacyHash
	return sample, &storageRecordProjection{Record: delivery, LegacyHash: legacyHash}, nil
}

// The Record half is committed first. A rejected parent must not acquire
// Sample evidence, and a missing Record reply cannot advance the Edge FIFO.
func (s *Service) deliverStoredRecordProjection(ctx context.Context, conn storageConnection, p storageRecordProjection, row storageSampleAppendRow, blockedScope string) error {
	if blockedScope != "" {
		return repo.CollectionMemberFailure{Status: "blocked", Code: "DEPENDENCY_REJECTED", Scope: blockedScope}
	}
	id := p.Record.EventID
	results := map[string]error{id: errStorageCommitUnconfirmed}
	s.deliverProjectionPage(ctx, conn, []repo.OutboxEvent{{EventID: id}}, []storageRecordProjection{p}, []storageSampleAppendRow{row}, results)
	return results[id]
}

// Keep the same destination and a single mutation per Record in each
// projection. Size both wire envelopes independently, including the legacy
// IDs and hashes that did not appear on the original Record-only page.
func storageProjectionPrefix(batch []repo.CollectionStorageDelivery, limits storageBatchLimits, first storageRecordProjection, row storageSampleAppendRow) ([]storageRecordProjection, []storageSampleAppendRow) {
	projections := make([]storageRecordProjection, 0, len(batch))
	rows := make([]storageSampleAppendRow, 0, len(batch))
	seen := map[string]bool{}
	target := first.Record.Policy.TargetCollectionID
	recordBytes := len(storageJSON(map[string]any{"resourceId": target, "payload": map[string]any{"action": storageRecordProjectionAction, "recordProjections": []any{}}}))
	sampleBytes := storageAppendRequestBytes(target, first.Record.Policy.CollectionID)
	for i, item := range batch {
		if i >= limits.Sample {
			break
		}
		projection, sample := &first, row
		if i != 0 {
			var err error
			sample, projection, err = splitStoredRecordProjection(item)
			if err != nil || projection == nil {
				break
			}
		}
		if seen[sample.RecordID] {
			break
		}
		seen[sample.RecordID] = true
		recordBytes += len(storageJSON(projection)) + 1
		sampleBytes += len(storageJSON(sample)) + 1
		if max(recordBytes, sampleBytes) > limits.MaxRequestBytes {
			break
		}
		projections = append(projections, *projection)
		rows = append(rows, sample)
	}
	return projections, rows
}

func (s *Service) deliverProjectionPage(ctx context.Context, conn storageConnection, events []repo.OutboxEvent, projections []storageRecordProjection, samples []storageSampleAppendRow, results map[string]error) {
	policy := projections[0].Record.Policy
	bounded, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	payload := map[string]any{"action": storageRecordProjectionAction}
	if len(projections) == 1 {
		payload["recordProjection"] = projections[0]
	} else {
		payload["recordProjections"] = projections
	}
	records := make([]repo.CollectionStorageDelivery, len(projections))
	for i, p := range projections {
		records[i] = p.Record
		records[i].EventID = projectedStorageRecordID(p.Record.EventID)
	}
	raw, err := s.callStorageConsumer(bounded, conn, "storage.target", policy.TargetCollectionID, "", payload)
	if err != nil {
		s.resetStoragePeerLimits(conn, err)
		recordStorageBatchResults(results, events, nil, err)
		return
	}
	var response storageMemberResponse
	if json.Unmarshal(raw, &response) != nil {
		recordStorageBatchResults(results, events, nil, errStorageBatchReceipt)
		return
	}
	members, err := response.members(records)
	if err != nil {
		recordStorageBatchResults(results, events, nil, err)
		return
	}
	confirmed := make([]repo.OutboxEvent, 0, len(events))
	points := make([]storageSampleAppendRow, 0, len(events))
	retry := false
	for i, d := range records {
		receipt := members[d.EventID]
		if receipt.Status != "committed" {
			results[events[i].EventID] = storageMemberResult(receipt, &retry)
			continue
		}
		confirmed = append(confirmed, events[i])
		points = append(points, samples[i])
	}
	if len(confirmed) == 0 {
		return
	}
	ack, err := s.sendStorageSampleAppend(bounded, conn, policy.TargetCollectionID, policy.CollectionID, "", points)
	if err == nil {
		err = recordStorageAppendOutboxOutcome(ctx, policy.Mode, confirmed, ack, results)
	}
	if err != nil {
		recordStorageBatchResults(results, confirmed, nil, err)
	}
}
