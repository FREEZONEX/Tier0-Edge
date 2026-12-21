package repo

import (
	"context"
	"encoding/json"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const collectionRecordBackfillTable = "public.uns_collection_storage_record_backfill"

type CollectionRecordBackfill struct {
	ID                  int64
	CenterID            string
	CollectionID        string
	DestinationRevision int64
	TargetCollectionID  string
	RecordID            string
	EventID             string
	ReceivePolicy       json.RawMessage `gorm:"type:jsonb"`
	Value               json.RawMessage `gorm:"type:jsonb"`
}

type CollectionRecordBackfillLatest struct {
	CenterID            string
	CollectionID        string
	DestinationRevision int64
	RecordID            string
	RecordHash          string
}

func RecordBackfillLatest(tx *gorm.DB, p CollectionStoragePolicy, ids []string) (map[string]string, error) {
	var rows []CollectionRecordBackfillLatest
	err := tx.Table(collectionRecordBackfillTable+"_latest").
		Select("record_id,record_hash").
		Where("center_id=? AND collection_id=? AND destination_revision=? AND record_id IN ?", p.CenterID, p.CollectionID, p.Revision, ids).
		Find(&rows).Error
	hashes := make(map[string]string, len(rows))
	for _, row := range rows {
		hashes[row.RecordID] = row.RecordHash
	}
	return hashes, err
}

// Persist only the original destination and snapshots. The caller holds the
// source Record locks, so the remembered state and event order agree.
func SaveCollectionRecordBackfill(tx *gorm.DB, rows []CollectionRecordBackfill, latest []CollectionRecordBackfillLatest) error {
	if len(rows) == 0 {
		return nil
	}
	if err := tx.Table(collectionRecordBackfillTable).CreateInBatches(rows, MaxProgramSourceSampleBatch).Error; err != nil {
		return err
	}
	return tx.Table(collectionRecordBackfillTable+"_latest").Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "center_id"}, {Name: "collection_id"}, {Name: "destination_revision"}, {Name: "record_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"record_hash"}),
	}).CreateInBatches(latest, MaxProgramSourceSampleBatch).Error
}

type CollectionRecordBackfillDestination struct {
	ID                  int64
	CenterID            string
	CollectionID        string
	DestinationRevision int64
	TargetCollectionID  string
}

// Only a still-current connection epoch may resolve an unbound destination.
// A bound destination can be delivered by its exact archived connection.
func NextCollectionRecordBackfillDestination(ctx context.Context) (CollectionRecordBackfillDestination, error) {
	var next CollectionRecordBackfillDestination
	err := GetUnsConn(ctx).Raw(`
		SELECT b.id,b.center_id,b.collection_id,b.destination_revision,
		       COALESCE(NULLIF(b.target_collection_id,''),m.target_collection_id) AS target_collection_id
		FROM public.uns_collection_storage_record_backfill b
		LEFT JOIN public.uns_storage_policy p ON p.id='edge' AND p.center_id=b.center_id AND p.destination_revision=b.destination_revision
		LEFT JOIN public.uns_storage_collection_mapping m ON m.collection_id=b.collection_id
		    AND m.center_id=b.center_id AND m.target_collection_id<>'' AND m.target_revision>0 AND m.last_error=''
		LEFT JOIN public.uns_meta c ON c.id=b.collection_id AND c.kind='collection' AND c.deleted_at=0
		WHERE b.failure='' AND b.next_attempt_at<=now()
		  AND (b.target_collection_id<>'' OR (p.id IS NOT NULL AND m.source_revision=c.revision))
		  AND NOT EXISTS (
		    SELECT 1 FROM public.uns_collection_storage_record_backfill a
		    WHERE a.failure='' AND a.id<b.id AND a.center_id=b.center_id AND a.collection_id=b.collection_id
		      AND (a.destination_revision=b.destination_revision OR
		           a.target_collection_id=COALESCE(NULLIF(b.target_collection_id,''),m.target_collection_id))
		  )
		ORDER BY b.id LIMIT 1`).Scan(&next).Error
	return next, err
}

// Do not wait behind another background enqueue transaction. This lock is
// separate from the Record and storage policy locks used by foreground writes.
func LockCollectionRecordBackfillWorker(tx *gorm.DB) (bool, error) {
	var acquired bool
	err := tx.Raw("SELECT pg_try_advisory_xact_lock(814206108, 100)").Scan(&acquired).Error
	return acquired, err
}

func CollectionRecordBackfillPage(tx *gorm.DB, destination CollectionRecordBackfillDestination, limit int) ([]CollectionRecordBackfill, error) {
	var rows []CollectionRecordBackfill
	err := tx.Raw(`
		WITH candidates AS MATERIALIZED (
		 SELECT * FROM public.uns_collection_storage_record_backfill
		 WHERE center_id=? AND collection_id=? AND destination_revision=? AND failure=''
		 ORDER BY id LIMIT ?
		), measured AS (
		 SELECT *, sum(octet_length(value::text)) OVER (ORDER BY id) AS bytes, row_number() OVER (ORDER BY id) AS position
		 FROM candidates
		)
		SELECT id,center_id,collection_id,destination_revision,target_collection_id,record_id,event_id,receive_policy,value
		FROM measured WHERE position=1 OR bytes<=? ORDER BY id`,
		destination.CenterID, destination.CollectionID, destination.DestinationRevision, limit, MaxCollectionStorageValueBytes*16).Scan(&rows).Error
	if len(rows) > 0 && rows[0].ID != destination.ID {
		return nil, err
	}
	return rows, err
}

func DeferCollectionRecordBackfill(ctx context.Context, destination CollectionRecordBackfillDestination) error {
	return GetUnsConn(ctx).Exec("UPDATE "+collectionRecordBackfillTable+" SET next_attempt_at=now()+interval '5 seconds' WHERE id=? AND failure=''", destination.ID).Error
}

func MarkCollectionRecordBackfillOversized(tx *gorm.DB, id int64) error {
	return tx.Exec("UPDATE "+collectionRecordBackfillTable+" SET failure='RECORD_EXCEEDS_DELIVERY_LIMIT' WHERE id=?", id).Error
}

func CompleteCollectionRecordBackfill(tx *gorm.DB, ids []int64) error {
	return tx.Exec("DELETE FROM "+collectionRecordBackfillTable+" WHERE id IN ?", ids).Error
}

func EarlierCollectionRecordBackfill(tx *gorm.DB, p CollectionStoragePolicy, recordID string) (bool, error) {
	var pending bool
	err := tx.Raw(`
		SELECT EXISTS (SELECT 1 FROM public.uns_collection_storage_record_backfill
		  WHERE center_id=? AND collection_id=? AND record_id=? AND failure=''
		    AND (target_collection_id=? OR (target_collection_id='' AND destination_revision=?)))`,
		p.CenterID, p.CollectionID, recordID, p.TargetCollectionID, p.Revision).Scan(&pending).Error
	return pending, err
}
