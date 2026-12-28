package cluster

import (
	"context"
	"encoding/json"
	"time"

	"backend/internal/infra/loglimit"
	"backend/internal/infra/outbox"
	"backend/internal/repo"
)

const storageMemberMode = "members-v1"
const storageMemberModeBytes = len(`,"receiptMode":"` + storageMemberMode + `"`)

var storageBackfillLog = loglimit.New("fleet.storage_backfill")

type storageMemberReceipt struct {
	EventID       string `json:"eventId"`
	Status        string `json:"status"`
	Committed     *bool  `json:"committed"`
	ErrorCode     string `json:"errorCode"`
	BlockingScope string `json:"blockingScope"`
}

func storageMemberRecordID(d repo.CollectionStorageDelivery) string {
	var value struct {
		RecordID string `json:"recordId"`
	}
	_ = json.Unmarshal(d.Value, &value)
	return value.RecordID
}

// Report errors from the negotiated Center request separately from the stable
// member results used for durable retries and quarantine.
func (s *Service) deliverStorageMembers(ctx context.Context, conn storageConnection, events []repo.OutboxEvent, batch []repo.CollectionStorageDelivery, memberMode bool, results map[string]error) error {
	// Quarantined parents survive restarts, lost capability advertisements and
	// new leases. The frozen destination is part of the lookup key.
	blocked, err := repo.BlockedCollectionStorageEvents(ctx, batch[0].Policy, events)
	if err != nil {
		results[events[0].EventID] = err
		return nil
	}
	send, queued := batch, events
	if len(blocked) > 0 {
		send = make([]repo.CollectionStorageDelivery, 0, len(batch)-len(blocked))
		queued = make([]repo.OutboxEvent, 0, cap(send))
		for i, d := range batch {
			if scope := blocked[d.EventID]; scope != "" {
				results[d.EventID] = repo.CollectionMemberFailure{Status: "blocked", Code: "DEPENDENCY_REJECTED", Scope: scope}
				continue
			}
			send = append(send, d)
			queued = append(queued, events[i])
		}
	}
	if len(send) == 0 {
		return nil
	}
	if memberMode && len(blocked) > 0 {
		// Filtering a mixed page can leave a pure run with a smaller ceiling.
		// Reapply the negotiated builder to this exact remaining prefix; its
		// unsent suffix keeps the worker's yield result for the next lease.
		prefix := buildStorageBatch(queued, conn.CenterID, s.storageSendLimits(conn), true)
		if len(prefix) == 0 {
			return nil
		}
		send, queued = send[:len(prefix)], queued[:len(prefix)]
	}
	if !memberMode {
		confirmed, err := s.submitCollectionStorageBatch(ctx, conn, send)
		recordStorageBatchResults(results, queued, confirmed, err)
		return nil
	}
	bounded, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	response, err := s.submitStorageMemberReply(bounded, conn, send)
	var members map[string]storageMemberReceipt
	if err == nil {
		members, err = response.members(send)
		if err == nil {
			s.rememberStoragePeerLimits(conn, response.storagePeerCapabilities)
		}
	}
	if err != nil {
		recordStorageBatchResults(results, queued, nil, err)
		return err
	}
	retryScheduled := false
	for i := range events {
		id := events[i].EventID
		m, sent := members[id]
		if !sent {
			continue
		}
		results[id] = storageMemberResult(m, &retryScheduled)
	}
	return nil
}

func storageMemberResult(m storageMemberReceipt, retryScheduled *bool) error {
	switch m.Status {
	case "committed":
		return nil
	case "rejected":
		return repo.CollectionMemberFailure{Status: "rejected", Code: m.ErrorCode, Scope: m.BlockingScope}
	case "deferred":
		if m.ErrorCode == "DEPENDENCY_REJECTED" {
			return repo.CollectionMemberFailure{Status: "blocked", Code: m.ErrorCode, Scope: m.BlockingScope}
		}
		if *retryScheduled {
			return outbox.ErrYieldStorageBatch
		}
		*retryScheduled = true
		switch m.ErrorCode {
		case "FORBIDDEN":
			return ErrUnauthorized
		case "NOT_FOUND":
			return ErrFleetDefinitionPending
		}
	}
	return errStorageCommitUnconfirmed
}

func (s *Service) submitStorageMemberReply(ctx context.Context, conn storageConnection, batch []repo.CollectionStorageDelivery) (storageMemberResponse, error) {
	var response storageMemberResponse
	payload := storageTargetPayload("commitBatch", batch)
	payload["receiptMode"] = storageMemberMode
	raw, err := s.callStorageConsumer(ctx, conn, "storage.target", batch[0].Policy.TargetCollectionID, "", payload)
	if err != nil {
		s.resetStoragePeerLimits(conn, err)
		return response, err
	}
	if json.Unmarshal(raw, &response) != nil {
		return response, errStorageBatchReceipt
	}
	return response, nil
}

// Validate the entire reply before acknowledging any member, including a
// success following a rejection. Only an earlier rejected Record can park a
// dependent event. Transport errors and missing members never park data.
type storageMemberResponse struct {
	storagePeerCapabilities
	Receipts []storageMemberReceipt `json:"receipts"`
}

func (response *storageMemberResponse) members(batch []repo.CollectionStorageDelivery) (map[string]storageMemberReceipt, error) {
	if response.ReceiptMode != storageMemberMode || len(response.Receipts) != len(batch) {
		return nil, errStorageBatchReceipt
	}
	members := make(map[string]storageMemberReceipt, len(batch))
	for _, m := range response.Receipts {
		if _, exists := members[m.EventID]; exists || m.EventID == "" || m.Committed == nil || *m.Committed != (m.Status == "committed") {
			return nil, errStorageBatchReceipt
		}
		members[m.EventID] = m
	}
	seen := make(map[string]bool, len(batch))
	blockedRecords := map[string]bool{}
	collectionBlocked := false
	for _, d := range batch {
		m, ok := members[d.EventID]
		if !ok || seen[d.EventID] {
			return nil, errStorageBatchReceipt
		}
		seen[d.EventID] = true
		blocked := collectionBlocked || len(blockedRecords) > 0 && blockedRecords[storageMemberRecordID(d)]
		if blocked && m.Status != "deferred" || m.ErrorCode == "DEPENDENCY_REJECTED" && !blocked {
			return nil, errStorageBatchReceipt
		}
		switch m.Status {
		case "committed":
			if m.ErrorCode != "" || m.BlockingScope != "" {
				return nil, errStorageBatchReceipt
			}
		case "rejected":
			switch m.ErrorCode {
			case "INVALID_REQUEST", "SCHEMA_MISMATCH", "CONFLICT":
			default:
				return nil, errStorageBatchReceipt
			}
			switch {
			case m.BlockingScope == "collection":
				collectionBlocked = true
			case m.BlockingScope == "record" && storageMemberRecordID(d) != "":
				blockedRecords[storageMemberRecordID(d)] = true
			default:
				return nil, errStorageBatchReceipt
			}
		case "deferred":
			switch m.ErrorCode {
			case "DEPENDENCY_REJECTED", "DEPENDENCY_PENDING", "RETRY", "NOT_FOUND", "RECORD_LOCKED", "FORBIDDEN":
			default:
				return nil, errStorageBatchReceipt
			}
			if blocked {
				m.ErrorCode = "DEPENDENCY_REJECTED"
				m.BlockingScope = "record"
				if collectionBlocked {
					m.BlockingScope = "collection"
				}
				members[d.EventID] = m
			}
		default:
			return nil, errStorageBatchReceipt
		}
	}
	return members, nil
}
