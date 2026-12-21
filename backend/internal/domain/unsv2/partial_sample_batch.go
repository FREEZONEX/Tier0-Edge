package unsv2

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"backend/internal/repo"
	"gorm.io/gorm"
)

var errPartialSampleBatchFallback = errors.New("partial Sample block requires individual execution")

type partialSampleBatchKey struct{}

type partialSampleReceipt struct {
	id       string
	identity string
	digest   string
	item     Change
}

type partialSampleBatch []partialSampleReceipt

func partialItemReceipt(operation, identity, collectionID, recordID string, raw json.RawMessage, index int) (string, string) {
	intent := []any{operation, raw, collectionID}
	if recordID != "" {
		intent = append(intent, recordID)
	}
	return partialDigest([]any{"partial-item", identity, index}), partialDigest(intent)
}

func (s *Service) tryPartialSampleBlock(ctx context.Context, r partialRequest, identity string, raw []json.RawMessage, items []Change, start, budget int) (Outcome, bool) {
	batch := Batch{Mode: "sync", Items: items}
	receipts := make(partialSampleBatch, len(items))
	for i, item := range items {
		if err := item.validate(); err != nil {
			return Outcome{}, false
		}
		child, digest := partialItemReceipt(r.Operation, identity, item.CollectionID.ID, item.RecordID.ID, raw[i], start+i)
		receipts[i] = partialSampleReceipt{id: "api-receipt-" + child, identity: child, digest: digest, item: item}
	}
	p, err := newPlan(batch)
	if err != nil {
		return Outcome{}, false
	}
	ctx = context.WithValue(ctx, partialSampleBatchKey{}, receipts)
	ctx = context.WithValue(ctx, recordResultBudgetKey{}, budget)
	out, err := s.execute(ctx, batch, p, "", "", false)
	if err == nil {
		return out, true
	}
	if out.Status != "unknown" {
		return Outcome{}, false
	}
	if recovered, ok := receipts.recoverCommitted(ctx); ok {
		return recovered, true
	}
	out.Results = make([]Result, len(items))
	for i, item := range items {
		out.Results[i] = Result{OpID: item.OpID, Action: item.Action, CollectionID: item.CollectionID.ID,
			RecordID: item.RecordID.ID, Time: item.Time, Status: "unknown", Error: partialFault(start+i, err, false)}
	}
	return out, true
}

func (b partialSampleBatch) lock(tx *gorm.DB) error {
	identities := make([]string, len(b))
	for i, entry := range b {
		identities[i] = entry.identity
	}
	exists, err := lockBulkChildReceipts(tx, identities)
	if err == nil && exists {
		return errPartialSampleBatchFallback
	}
	return err
}

func (b partialSampleBatch) save(tx *gorm.DB, out *Outcome) error {
	now := time.Now().UnixMilli()
	rows := make([]repo.UnsMeta, len(b))
	for i, entry := range b {
		result := &out.Results[i]
		result.Status = "committed" // Keep the individual partial writer's result contract.
		raw, err := json.Marshal(receipt{Type: "apiReceipt", Digest: entry.digest,
			Permissions: permissionDescriptors([]Change{entry.item}),
			Outcome:     Outcome{Status: result.Status, Results: []Result{*result}}})
		if err != nil {
			return err
		}
		rows[i] = repo.UnsMeta{Kind: "task", ID: entry.id, Data: raw, Revision: 1, CreatedAt: now, UpdatedAt: now}
	}
	out.Status = "committed"
	return tx.Create(&rows).Error
}

func (b partialSampleBatch) recoverCommitted(ctx context.Context) (Outcome, bool) {
	// A read on a fresh connection may establish the outcome even after the
	// request context expired. Missing receipts do not prove rollback.
	bounded, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	ids := make([]string, len(b))
	for i, entry := range b {
		ids[i] = entry.id
	}
	var rows []repo.UnsMeta
	if err := repo.GetUnsConn(bounded).Select("id", "data").Where("kind='task' AND id IN ?", ids).Find(&rows).Error; err != nil || len(rows) != len(b) {
		return Outcome{}, false
	}
	byID := make(map[string]json.RawMessage, len(rows))
	for _, row := range rows {
		byID[row.ID] = row.Data
	}
	out := Outcome{Status: "committed", Results: make([]Result, len(b))}
	for i, entry := range b {
		var saved receipt
		if err := json.Unmarshal(byID[entry.id], &saved); err != nil || saved.Type != "apiReceipt" ||
			saved.Digest != entry.digest || saved.Outcome.Status != "committed" || len(saved.Outcome.Results) != 1 {
			return Outcome{}, false
		}
		out.Results[i] = saved.Outcome.Results[0]
	}
	return out, true
}
