package unsmeta

import (
	"context"
	"errors"
	"strings"
	"time"

	"backend/internal/repo"
	"github.com/zeromicro/go-zero/core/logx"
	"gorm.io/gorm"
)

const (
	recordTTLCollectionBatch = 32
	recordTTLRecordBatch     = 50
	recordTTLSampleBatch     = 5000
)

// A durable mark keeps a Record invisible and unrestorable until its Samples
// have been removed. The next sweep resumes any interrupted purge.
var recordTTLExpiredAt = time.Unix(0, 0).UTC()

func RunRecordTTLWorker(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	after := ""
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			after = sweepRecordTTL(ctx, after)
		}
	}
}

// sweepRecordTTL expires one batch of Collections after the cursor and returns
// the cursor for the next tick.
func sweepRecordTTL(ctx context.Context, after string) string {
	ids, err := recordTTLCollections(ctx, after)
	if err != nil {
		if ctx.Err() == nil {
			logx.Errorf("UNS Record TTL discovery failed: %v", err)
		}
		return after
	}
	next := ""
	if len(ids) == recordTTLCollectionBatch {
		next = ids[len(ids)-1]
	}
	for _, id := range ids {
		bounded, cancel := context.WithTimeout(ctx, 15*time.Second)
		err := expireRecordTTLBatch(bounded, id)
		cancel()
		if err != nil && ctx.Err() == nil {
			logx.Errorf("UNS Record TTL sweep failed: %v", err)
		}
		if ctx.Err() != nil {
			return next
		}
	}
	return next
}

// GORM treats every "?" in SQL text as a placeholder, so the jsonpath filter
// is bound as a parameter instead of written inline.
const recordTTLIndexPath = `$.indexes[*] ? (@.expireAfterSeconds > 0)`

// recordTTLCollections lists Collections with a TTL index or with Records left
// by an interrupted purge.
func recordTTLCollections(ctx context.Context, after string) ([]string, error) {
	var ids []string
	err := repo.GetUnsConn(ctx).WithContext(ctx).Table("public.uns_meta AS c").Where(`
		c.kind='collection' AND c.deleted_at=0 AND c.mount_id IS NULL
		AND c.native_app_trash_revision=0 AND c.id > ?
		AND (jsonb_path_exists(c.data, ?::jsonpath)
		     OR EXISTS (SELECT 1 FROM public.uns_record r WHERE r.collection_id=c.id AND r.deleted_at=?))
	`, after, recordTTLIndexPath, recordTTLExpiredAt).Order("c.id").Limit(recordTTLCollectionBatch).Pluck("c.id", &ids).Error
	return ids, err
}

func recordTTLTransaction(ctx context.Context, collectionID string, fn func(*gorm.DB, Document) error) error {
	return repo.NewUnsMetaRepo(ctx).Transaction(ctx, func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT set_config('lock_timeout','2s',true), set_config('statement_timeout','10s',true)").Error; err != nil {
			return err
		}
		if err := lockMetadata(tx, false); err != nil {
			return err
		}
		row, doc, err := collection(ctx, tx, collectionID)
		if errors.Is(err, repo.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if row.MountID != nil || row.NativeAppTrashRevision != 0 || doc.PurgeJobID != "" {
			return nil
		}
		policy, err := repo.CollectionStorage(tx, collectionID)
		if err != nil {
			return err
		}
		if policy.Mode != "local" {
			return nil
		}
		return fn(tx, doc)
	})
}

func expireRecordTTLBatch(ctx context.Context, collectionID string) error {
	err := recordTTLTransaction(ctx, collectionID, func(tx *gorm.DB, doc Document) error {
		ttl := doc.TTL()
		if ttl == nil {
			return nil
		}
		pending, err := recordTTLTaskPending(tx, collectionID, doc)
		if err != nil {
			return err
		}
		if pending {
			return nil
		}
		states, err := QueryIndexStates(repo.WithUnsTransaction(ctx, tx), collectionID, doc)
		if err != nil {
			return err
		}
		ready := false
		for _, index := range IndexStates(states, doc) {
			if index.Spec.ExpireAfterSeconds > 0 && index.State == "ready" {
				ready = true
				break
			}
		}
		if !ready {
			return nil
		}
		parts, err := ParseFieldPath(ttl.Path)
		if err != nil {
			return err
		}
		for i, part := range parts {
			parts[i] = indexLiteral(part)
		}
		field := "jsonb_extract_path(r.data," + strings.Join(parts, ",") + ")"
		value := "((" + field + " #>> '{}'))::numeric"
		now := time.Now().UTC()
		cutoff := now.Add(-time.Duration(ttl.ExpireAfterSeconds) * time.Second)
		excludeReferences := `NOT EXISTS (SELECT 1 FROM public.uns_meta t WHERE t.kind='topic' AND t.deleted_at=0
			AND t.data->'fields' @> jsonb_build_array(jsonb_build_object('collectionId', r.collection_id, 'recordId',r.id)))`
		var records []repo.UnsRecord
		live := `SELECT r.* FROM public.uns_record r WHERE r.collection_id=` + indexLiteral(collectionID) + `
			AND r.deleted_at IS NULL AND r.source_id IS NULL AND (r.lock_expires_at IS NULL OR r.lock_expires_at <= ?)
			AND jsonb_typeof(` + field + `)='number' AND ` + value + ` < ? AND ` + excludeReferences + `
			ORDER BY ` + value + `, r.id LIMIT ? FOR UPDATE`
		if err := tx.Raw(live, now, cutoff.UnixMilli(), recordTTLRecordBatch).Scan(&records).Error; err != nil {
			return err
		}
		if remaining := recordTTLRecordBatch - len(records); remaining > 0 {
			var deleted []repo.UnsRecord
			if err := tx.Raw(`SELECT r.* FROM public.uns_record r WHERE r.collection_id=? AND r.deleted_at<?
				AND r.deleted_at<>? AND `+excludeReferences+` ORDER BY r.deleted_at,r.id LIMIT ? FOR UPDATE`,
				collectionID, cutoff, recordTTLExpiredAt, remaining).Scan(&deleted).Error; err != nil {
				return err
			}
			records = append(records, deleted...)
		}
		for _, record := range records {
			wasLive := !record.DeletedAt.Valid
			revision := record.Revision + 1
			updates := clearRecordLeaseColumns()
			updates["deleted_at"], updates["revision"], updates["updated_at"] = recordTTLExpiredAt, revision, now.UnixMilli()
			if err := tx.Unscoped().Model(&record).UpdateColumns(updates).Error; err != nil {
				return err
			}
			if wasLive {
				event := repo.MetadataResourceEvent{MessageID: programOutputID("ttl", int(revision), collectionID, record.ID),
					CollectionID: collectionID, RecordID: record.ID, ReceivedAt: now.UnixMilli(), Change: "delete"}
				if err := repo.EnqueueMetadataResourceEvents(ctx, tx, event); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return recordTTLTransaction(ctx, collectionID, func(tx *gorm.DB, _ Document) error {
		var ids []string
		if err := tx.Raw(`SELECT id FROM public.uns_record WHERE collection_id=? AND deleted_at=?
			ORDER BY id LIMIT ? FOR UPDATE`, collectionID, recordTTLExpiredAt, recordTTLRecordBatch).Scan(&ids).Error; err != nil || len(ids) == 0 {
			return err
		}
		result := tx.Exec(`DELETE FROM public.uns_sample WHERE (collection_id,record_id,time) IN (
			SELECT collection_id,record_id,time FROM public.uns_sample WHERE collection_id=? AND record_id IN ?
			ORDER BY record_id,time LIMIT ?)`, collectionID, ids, recordTTLSampleBatch)
		if result.Error != nil || result.RowsAffected >= recordTTLSampleBatch {
			return result.Error
		}
		return tx.Exec("DELETE FROM public.uns_record WHERE collection_id=? AND id IN ? AND deleted_at=?", collectionID, ids, recordTTLExpiredAt).Error
	})
}
