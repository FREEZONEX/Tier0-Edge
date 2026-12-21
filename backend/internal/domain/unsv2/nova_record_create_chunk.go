package unsv2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"backend/internal/repo"
	"gorm.io/gorm"
)

// Avoid speculative batch setup for a handful of sequential inserts.
const minNovaRecordCreateChunk = 8

var errNovaRecordCreateChunkFallback = errors.New("record create chunk requires individual execution")

type novaRecordCreateChunkKey struct{}

type novaRecordCreateReceipt struct {
	identity string
	digest   string
	item     Change
}

func novaRecordCreateChunkEnd(items []Change, start int) int {
	first := items[start]
	// Keep independent transactions small so multiple bulk requests can run
	// concurrently within PostgreSQL's shared identity and receipt lock table.
	stop := min(start+SyncItems, len(items))
	ids := make(map[string]bool, stop-start)
	end := start
	for _, item := range items[start:stop] {
		if item.Action != "record.create" || item.CollectionID != first.CollectionID || item.ID.Ref != "" || ids[item.ID.ID] ||
			item.ManagedBy != nil || item.ReturnDocument != "" || item.ExpectedRevision != 0 || item.Release ||
			item.LockToken != "" || len(item.LockTokens) != 0 || len(item.Bindings) != 0 || len(item.DependsOn) != 0 {
			break
		}
		if item.ID.ID != "" {
			ids[item.ID.ID] = true
		}
		end++
	}
	return end
}

func novaRecordWriteItem(batch Batch, index int) Batch {
	key := ""
	if batch.IdempotencyKey != "" {
		key = fmt.Sprintf("%s/%d", batch.IdempotencyKey, index)
	}
	return Batch{AssertLocks: batch.AssertLocks, Mode: "sync", DryRun: batch.DryRun, IdempotencyKey: key, Items: batch.Items[index : index+1]}
}

func (s *Service) applyNovaRecordCreateChunk(ctx context.Context, batch Batch, start, end int) (Outcome, error) {
	var receipts []novaRecordCreateReceipt
	if batch.IdempotencyKey != "" {
		receipts = make([]novaRecordCreateReceipt, 0, end-start)
		for i := start; i < end; i++ {
			one := novaRecordWriteItem(batch, i)
			identity, err := requestIdentity(ctx, one.IdempotencyKey)
			if err != nil {
				return Outcome{}, err
			}
			receipts = append(receipts, novaRecordCreateReceipt{identity: identity, digest: requestHash(one), item: batch.Items[i]})
		}
	}
	ctx = context.WithValue(ctx, novaRecordCreateChunkKey{}, receipts)
	return s.Apply(ctx, Batch{Mode: "sync", Items: batch.Items[start:end]})
}

func novaRecordCreateChunkRequested(ctx context.Context) bool {
	_, ok := ctx.Value(novaRecordCreateChunkKey{}).([]novaRecordCreateReceipt)
	return ok
}

func lockNovaRecordCreateReceipts(ctx context.Context, tx *gorm.DB) error {
	receipts, _ := ctx.Value(novaRecordCreateChunkKey{}).([]novaRecordCreateReceipt)
	if len(receipts) == 0 {
		return nil
	}
	identities := make([]string, 0, len(receipts))
	for _, entry := range receipts {
		identities = append(identities, entry.identity)
	}
	exists, err := lockBulkChildReceipts(tx, identities)
	if err != nil {
		return err
	}
	if exists {
		return errNovaRecordCreateChunkFallback
	}
	return nil
}

// Use the same child receipt locks and names as the individual writer.
func lockBulkChildReceipts(tx *gorm.DB, identities []string) (bool, error) {
	ids := make([]string, 0, 2*len(identities))
	for _, identity := range identities {
		ids = append(ids, "api-receipt-"+identity, "api-job-"+identity)
	}
	payload, err := json.Marshal(identities)
	if err != nil {
		return false, err
	}
	if err := tx.Exec(`WITH keys AS MATERIALIZED (
		SELECT DISTINCT hashtextextended(value,812300001) AS lock_key
		FROM jsonb_array_elements_text(?::jsonb) AS value
	) SELECT pg_advisory_xact_lock(lock_key) FROM keys ORDER BY lock_key`, string(payload)).Error; err != nil {
		return false, err
	}
	var exists bool
	err = tx.Raw(`SELECT EXISTS(SELECT 1 FROM public.uns_meta WHERE kind='task' AND id IN ?)`, ids).Scan(&exists).Error
	return exists, err
}

func saveNovaRecordCreateReceipts(ctx context.Context, tx *gorm.DB, results []Result) error {
	receipts, _ := ctx.Value(novaRecordCreateChunkKey{}).([]novaRecordCreateReceipt)
	if len(receipts) == 0 {
		return nil
	}
	if len(results) != len(receipts) {
		return errNovaRecordCreateChunkFallback
	}
	now := time.Now().UnixMilli()
	rows := make([]repo.UnsMeta, 0, len(receipts))
	for i, entry := range receipts {
		result := results[i]
		if result.OpID != entry.item.OpID || result.Status != "created" {
			return errNovaRecordCreateChunkFallback
		}
		item := entry.item
		item.ID.ID = result.ID // The planner may have generated this identity.
		raw, err := json.Marshal(receipt{Type: "apiReceipt", Digest: entry.digest,
			Permissions: permissionDescriptors([]Change{item}), Outcome: Outcome{Status: "committed", Results: []Result{result}}})
		if err != nil {
			return err
		}
		rows = append(rows, repo.UnsMeta{Kind: "task", ID: "api-receipt-" + entry.identity, Data: raw, Revision: 1, CreatedAt: now, UpdatedAt: now})
	}
	return tx.Create(&rows).Error
}
