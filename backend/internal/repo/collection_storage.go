package repo

import (
	"context"
	"encoding/json"
	"errors"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ResumeCollectionStorageDelivery only wakes unleased deliveries for the exact
// authenticated center. Payloads, destinations and retry counts stay unchanged.
func ResumeCollectionStorageDelivery(db *gorm.DB, centerID string) error {
	if centerID == "" {
		return errors.New("collection storage center identity is required")
	}
	return resumeStorageOutbox(db, centerID, true)
}

func ResumeDisconnectedRecords(ctx context.Context, centerID string) error {
	if centerID == "" {
		return nil
	}
	return resumeStorageOutbox(GetUnsConn(ctx).WithContext(ctx), centerID, false)
}

func resumeStorageOutbox(db *gorm.DB, centerID string, includeStreams bool) error {
	// Only the dedicated network marker may be shortened. Definition/revision
	// issues, ambiguous receipts and Retry-After keep their original deadlines.
	q := db.Table("uns_collection_storage_outbox").Where("status='pending' AND next_retry_time>floor(extract(epoch FROM statement_timestamp())*1000)::bigint")
	const record = "event_type=? AND payload #>> '{policy,centerId}'=? AND last_error='FLEET_RECORD_DISCONNECTED' AND locked_by='' AND locked_until_time=0 AND attempts>0"
	if includeStreams {
		const stream = "event_type=? AND payload #>> '{target,centerId}'=? AND (locked_until_time=0 OR locked_until_time<floor(extract(epoch FROM statement_timestamp())*1000)::bigint)"
		q = q.Where("(("+record+") OR ("+stream+"))", CollectionStorageEvent, centerID, ProgramCloudOutputEvent, centerID)
	} else {
		q = q.Where(record, CollectionStorageEvent, centerID)
	}
	return q.Update("next_retry_time", gorm.Expr("floor(extract(epoch FROM statement_timestamp())*1000)::bigint")).Error
}

// CollectionStorageDefinitionAggregate identifies a definition queued before
// its initial records in the same destination FIFO. It is never a data batch member.
const CollectionStorageDefinitionAggregate = "collection.definition"

const CollectionStorageEvent = "collection.storage.deliver"

// CollectionStorageWaitingForPriorDelivery is the persisted marker for an
// event whose predecessor prevented a delivery attempt.
const CollectionStorageWaitingForPriorDelivery = "WAITING_FOR_PRIOR_DELIVERY"

// MaxCollectionStorageValueBytes is the complete Record/Sample JSON limit
// accepted by both Enterprise and Cloud storage receivers.
const MaxCollectionStorageValueBytes = 256 * 1024

// CollectionStoragePolicy is the resolved policy snapshot carried by a delivery.
// It is not a separate per-Collection configuration table.
type CollectionStoragePolicy struct {
	CollectionID       string `gorm:"primaryKey" json:"collectionId"`
	Mode               string `json:"mode"`
	Revision           int64  `json:"revision"`
	CenterID           string `json:"centerId"`
	TargetCollectionID string `json:"targetCollectionId"`
	UpdatedAt          int64  `gorm:"autoUpdateTime:milli" json:"updatedAt"`
}

// GlobalStoragePolicy stores the Edge destination and its connection revision.
// The Collection sync scope determines which new writes use that destination.
type GlobalStoragePolicy struct {
	ID        string `gorm:"primaryKey" json:"-"`
	Mode      string `gorm:"column:destination_mode" json:"mode"`
	Revision  int64  `gorm:"column:destination_revision" json:"revision"`
	CenterID  string `json:"centerId"`
	UpdatedAt int64  `gorm:"column:destination_updated_at;autoUpdateTime:milli" json:"updatedAt"`
}

func (GlobalStoragePolicy) TableName() string { return "uns_storage_policy" }

func GlobalStorage(in any) (GlobalStoragePolicy, error) {
	p := GlobalStoragePolicy{ID: "edge", Mode: "local"}
	err := GetUnsConn(in).Where("id=? AND destination_mode IS NOT NULL", "edge").Take(&p).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		err = nil
	}
	return p, err
}

func SaveGlobalStorage(in any, policy GlobalStoragePolicy) error {
	return GetUnsConn(in).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "id"}},
		DoUpdates: clause.AssignmentColumns([]string{"destination_mode", "destination_revision", "center_id", "destination_updated_at"}),
	}).Create(&policy).Error
}

type StorageCollectionMapping struct {
	CollectionID       string `gorm:"primaryKey" json:"collectionId"`
	CenterID           string `json:"centerId"`
	TargetCollectionID string `json:"targetCollectionId"`
	SourceRevision     int64  `json:"sourceRevision"`
	TargetRevision     int64  `json:"targetRevision"`
	LastSyncAt         int64  `json:"lastSyncAt"`
	LastAttemptAt      int64  `json:"-"`
	LastError          string `json:"lastError"`
}

func (StorageCollectionMapping) TableName() string { return "uns_storage_collection_mapping" }

type StorageInboundCollection struct {
	NodeID             string `gorm:"primaryKey"`
	CollectionID       string `gorm:"primaryKey"`
	TargetCollectionID string
	SourceRevision     int64
	TargetRevision     int64
	SourceHash         string
}

func (StorageInboundCollection) TableName() string { return "uns_storage_inbound_collection" }
func LocalStorageCollections(in any) *gorm.DB {
	return GetUnsConn(in).Model(&UnsMeta{}).Where("kind='collection' AND deleted_at=0 AND mount_id IS NULL AND NOT EXISTS (SELECT 1 FROM uns_storage_inbound_collection i WHERE i.target_collection_id=uns_meta.id)")
}

var ErrStorageDefinitionPending = errors.New("COLLECTION_DEFINITION_PENDING: synchronize Collection definition with center before remote writes")

func CollectionStorage(in any, id string) (CollectionStoragePolicy, error) {
	return collectionStorage(in, id, false)
}

// Trash reads keep the existing storage destination; recycling is not a switch to local history.
func collectionStorage(in any, id string, includeDeleted bool) (CollectionStoragePolicy, error) {
	p := CollectionStoragePolicy{CollectionID: id, Mode: "local"}
	g, err := GlobalStorage(in)
	if err != nil || g.CenterID == "" {
		return p, err
	}
	local := func() *gorm.DB { return LocalStorageCollections(in) }
	if includeDeleted {
		local = func() *gorm.DB {
			return GetUnsConn(in).Model(&UnsMeta{}).Where("kind='collection' AND mount_id IS NULL AND NOT EXISTS (SELECT 1 FROM uns_storage_inbound_collection i WHERE i.target_collection_id=uns_meta.id)")
		}
	}
	var owned int64
	if err := local().Where(StorageCollectionSelectedSQL).Where("id=?", id).Count(&owned).Error; err != nil {
		return p, err
	}
	if owned == 0 {
		return p, nil
	}
	p.Mode, p.Revision, p.CenterID, p.UpdatedAt = "both", g.Revision, g.CenterID, g.UpdatedAt
	var m StorageCollectionMapping
	err = GetUnsConn(in).Where("collection_id=? AND center_id=?", id, g.CenterID).Take(&m).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return p, nil
	}
	if err != nil {
		return p, err
	}
	var current int64
	currentQuery := local().Where("id=?", id)
	if includeDeleted {
		currentQuery = currentQuery.Where("(revision=? OR (deleted_at>0 AND revision=?)) AND COALESCE(data->>'purgeJobId','')=''", m.SourceRevision, m.SourceRevision+1)
	} else {
		currentQuery = currentQuery.Where("revision=?", m.SourceRevision)
	}
	if err := currentQuery.Count(&current).Error; err != nil {
		return p, err
	}
	if current == 0 || m.TargetCollectionID == "" {
		return p, nil
	}
	p.TargetCollectionID = m.TargetCollectionID
	return p, nil
}

var ErrStorageOperation = errors.New("COLLECTION_STORAGE_UNSUPPORTED: this operation cannot preserve remote storage semantics")
var ErrStorageUnavailable = errors.New("COLLECTION_STORAGE_UNAVAILABLE: center query failed; local history is not a fallback")
var ErrReplicaDataReadOnly = errors.New("synchronized Collection data is read-only on the Center")

type collectionReplicaWriterKey struct{}

type collectionReplicaWriter struct {
	nodeID       string
	collectionID string
}

// WithCollectionReplicaWriter is used by Fleet storage after verifying the
// inbound mapping under its transaction lock.
func WithCollectionReplicaWriter(ctx context.Context, mapping StorageInboundCollection) context.Context {
	return context.WithValue(ctx, collectionReplicaWriterKey{}, collectionReplicaWriter{
		nodeID: mapping.NodeID, collectionID: mapping.TargetCollectionID,
	})
}

func CheckCollectionDataWrite(ctx context.Context, collection UnsMeta) error {
	if collection.OriginNodeID == "" {
		return nil
	}
	writer, _ := ctx.Value(collectionReplicaWriterKey{}).(collectionReplicaWriter)
	if writer.nodeID != collection.OriginNodeID || writer.collectionID != collection.ID {
		return ErrReplicaDataReadOnly
	}
	return nil
}

func requireCollectionDataWrite(in any, id string) error {
	db := GetUnsConn(in)
	var row UnsMeta
	err := db.Model(&UnsMeta{}).Select("id", "origin_node_id").Where("kind='collection' AND id=?", id).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return CheckCollectionDataWrite(db.Statement.Context, row)
}

type CollectionStorageDelivery struct {
	EventID string                  `json:"eventId"`
	Policy  CollectionStoragePolicy `json:"policy"`
	Kind    string                  `json:"kind"`
	Value   json.RawMessage         `json:"value"`
}

// Other writers must fail rather than bypass the policy or the origin mapping.
func RequireLocalCollection(in any, id string) error {
	if err := RequireLocalCollectionStorage(in, id); err != nil {
		return err
	}
	return requireCollectionDataWrite(in, id)
}

// RequireLocalCollectionStorage checks storage placement only. The Fleet
// receiver checks its exact inbound mapping separately.
func RequireLocalCollectionStorage(in any, id string) error {
	p, err := CollectionStorage(in, id)
	if err != nil {
		return err
	}
	if p.Mode != "local" {
		return ErrStorageOperation
	}
	return nil
}

type storageReadTransport struct {
	Read func(context.Context, CollectionStoragePolicy, string, json.RawMessage) (json.RawMessage, error)
}

func (*storageReadTransport) Name() string              { return "collection-storage-reader" }
func (*storageReadTransport) Initialize(*gorm.DB) error { return nil }
func ConfigureCollectionStorageReader(db *gorm.DB, read func(context.Context, CollectionStoragePolicy, string, json.RawMessage) (json.RawMessage, error)) error {
	return db.Use(&storageReadTransport{Read: read})
}
func ReadCollectionStorage(ctx context.Context, id, operation string, body any) (json.RawMessage, bool, error) {
	p, err := collectionStorage(ctx, id, true)
	if err != nil {
		return nil, false, err
	}
	if p.Mode != "center" {
		return nil, false, nil
	}
	if p.TargetCollectionID == "" {
		return nil, true, ErrStorageDefinitionPending
	}
	transport, _ := GetUnsConn(ctx).Config.Plugins["collection-storage-reader"].(*storageReadTransport)
	if transport == nil {
		return nil, true, ErrStorageUnavailable
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, true, err
	}
	raw, err = transport.Read(ctx, p, operation, raw)
	if err == nil {
		var result map[string]json.RawMessage
		if err = json.Unmarshal(raw, &result); err == nil {
			storageReadIdentity(result, operation, id)
			raw, err = json.Marshal(result)
		}
	}
	return raw, true, err
}

// A read path without remote routing must not return retained local history.
func RequireLocalCollectionRead(in any, id string) error {
	p, err := collectionStorage(in, id, true)
	if err != nil {
		return err
	}
	if p.Mode == "center" {
		return ErrStorageOperation
	}
	return nil
}

// Rewrite envelope/document identity only; user data is never traversed.
func storageReadIdentity(result map[string]json.RawMessage, op, id string) {
	identity, _ := json.Marshal(id)
	if _, ok := result["collectionId"]; ok {
		result["collectionId"] = identity
	}
	for _, key := range []string{"items", "list", "records"} {
		var rows []map[string]json.RawMessage
		if json.Unmarshal(result[key], &rows) != nil {
			continue
		}
		for _, row := range rows {
			if _, ok := row["collectionId"]; ok && op != "record.aggregate" && op != "sample.aggregate" {
				row["collectionId"] = identity
			}
			if op == "record.aggregate" || op == "sample.aggregate" {
				var meta map[string]json.RawMessage
				if json.Unmarshal(row["_meta"], &meta) == nil && meta != nil {
					meta["collectionId"] = identity
					row["_meta"], _ = json.Marshal(meta)
				}
			}
		}
		result[key], _ = json.Marshal(rows)
	}
	// Sample latest endpoints wrap each sample separately from business data.
	for _, key := range []string{"series", "latestSamples"} {
		var rows []map[string]json.RawMessage
		if json.Unmarshal(result[key], &rows) != nil {
			continue
		}
		for _, row := range rows {
			var sample map[string]json.RawMessage
			if json.Unmarshal(row["sample"], &sample) == nil && sample != nil {
				sample["collectionId"] = identity
				row["sample"], _ = json.Marshal(sample)
			}
		}
		result[key], _ = json.Marshal(rows)
	}
}

// Bound pending uploads using the installation's logical queue budget.
func CheckCollectionStorageAdmission(tx *gorm.DB, payloadBytes int64) error {
	return checkCollectionStorageAdmission(tx, FleetQueueUsage{Events: 1, Bytes: payloadBytes + fleetQueueRowAllowance})
}

// MaxCollectionStorageWindowSamples bounds one staged window intent. Each entry
// only carries an identity, so the intent stays far below the value limit.
const MaxCollectionStorageWindowSamples = 20000

// CollectionStorageRowAllowance is the per-row queue charge that mirrors the
// outbox usage trigger, exposed for callers that size a batch before staging it.
const CollectionStorageRowAllowance = fleetQueueRowAllowance

// WindowStorageHeadroom checks windows and outbox against their shared budget.
// A busy budget is treated as full so Sample ingestion can use durable backfill.
func WindowStorageHeadroom(tx *gorm.DB, additional FleetQueueUsage) error {
	if additional.Events <= 0 && additional.Bytes <= 0 {
		return nil
	}
	var locked FleetQueueBudget
	if err := tx.Raw(`SELECT * FROM public.uns_storage_queue_budget WHERE budget_id='collection-storage' FOR UPDATE SKIP LOCKED`).Scan(&locked).Error; err != nil {
		return err
	}
	if locked.BudgetID == "" {
		var exists bool
		if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM public.uns_storage_queue_budget WHERE budget_id='collection-storage')`).Scan(&exists).Error; err != nil {
			return err
		}
		if !exists {
			return ErrNotFound
		}
		return ErrFleetQueueFull
	}
	usage, err := collectionStoragePendingUsage(tx)
	if err != nil {
		return err
	}
	usage.Events += additional.Events
	usage.Bytes += additional.Bytes
	if usage.exceeds(locked) {
		return ErrFleetQueueFull
	}
	return nil
}

func collectionStoragePendingUsage(tx *gorm.DB) (FleetQueueUsage, error) {
	var usage FleetQueueUsage
	result := tx.Raw(`WITH windows AS MATERIALIZED (
	 SELECT COALESCE(sum(queued_events),0) AS events,COALESCE(sum(queued_bytes),0) AS bytes
	 FROM public.uns_collection_storage_window WHERE status='pending'
	) SELECT q.events+w.events AS events,q.bytes+w.bytes AS bytes
	 FROM public.uns_collection_storage_outbox_usage q CROSS JOIN windows w WHERE q.singleton`).Scan(&usage)
	if result.Error != nil {
		return usage, result.Error
	}
	if result.RowsAffected != 1 {
		return usage, ErrNotFound
	}
	return usage, nil
}

// MaxCollectionStorageSampleBatch bounds the authenticated Fleet Sample wire batch.
const MaxCollectionStorageSampleBatch = 16384

// EarlierCollectionStorageDelivery checks both the current destination aggregate
// and the source aggregate used by older installations.
func EarlierCollectionStorageDelivery(ctx context.Context, aggregateID string, beforeID int64, policy CollectionStoragePolicy) (bool, error) {
	var exists bool
	db := GetUnsConn(ctx).WithContext(ctx)
	err := db.Raw(`
		SELECT EXISTS (
			SELECT 1 FROM uns_collection_storage_outbox
			WHERE aggregate_id=? AND id<? AND status='pending'
			  AND payload->'policy'->>'centerId'=? AND payload->'policy'->>'targetCollectionId'=?
		) OR EXISTS (
			SELECT 1 FROM uns_collection_storage_outbox
			WHERE aggregate_id=? AND id<? AND status='pending'
			  AND payload->'policy'->>'centerId'=? AND payload->'policy'->>'targetCollectionId'=?
		)`, aggregateID, beforeID, policy.CenterID, policy.TargetCollectionID,
		policy.CollectionID, beforeID, policy.CenterID, policy.TargetCollectionID).Scan(&exists).Error
	return exists, err
}

// Sample pages have their own delivery and never hold back a Record revision.
func EarlierCollectionStorageRecordDelivery(ctx context.Context, aggregateID string, beforeID int64, policy CollectionStoragePolicy) (bool, error) {
	var exists bool
	err := GetUnsConn(ctx).WithContext(ctx).Raw(`
		SELECT EXISTS (
			SELECT 1 FROM public.uns_collection_storage_outbox
			WHERE aggregate_id IN (?,?) AND id<? AND status='pending'
			  AND payload->>'kind' IN ('create','upsert')
			  AND payload #>> '{policy,centerId}'=? AND payload #>> '{policy,targetCollectionId}'=?
		)`, aggregateID, policy.CollectionID, beforeID, policy.CenterID, policy.TargetCollectionID).Scan(&exists).Error
	return exists, err
}

// A batch includes the stored JSONB representation of every new payload.
func CheckCollectionStorageBatchAdmission(tx *gorm.DB, payloads []json.RawMessage) error {
	raw, err := json.Marshal(payloads)
	if err != nil {
		return err
	}
	var bytes int64
	if err := tx.Raw("SELECT COALESCE(sum(octet_length(value::text)),0) FROM jsonb_array_elements(?::jsonb)", string(raw)).Scan(&bytes).Error; err != nil {
		return err
	}
	count := int64(len(payloads))
	return checkCollectionStorageAdmission(tx, FleetQueueUsage{Events: count, Bytes: bytes + count*fleetQueueRowAllowance})
}

func checkCollectionStorageAdmission(tx *gorm.DB, additional FleetQueueUsage) error {
	if _, err := lockFleetQueueBudget(tx, "uns_storage_queue_budget", "collection-storage"); err != nil {
		return err
	}
	return WindowStorageHeadroom(tx, additional)
}

// Capture delivery identities inside the caller's existing write transaction.
// Callers publish them only after commit; no queue payload is exposed.
type collectionDeliveryKey struct{}

func CaptureCollectionDelivery(ctx context.Context) (context.Context, *[]CollectionStorageDelivery) {
	values := []CollectionStorageDelivery{}
	return context.WithValue(ctx, collectionDeliveryKey{}, &values), &values
}
func RecordCollectionDelivery(ctx context.Context, value CollectionStorageDelivery) {
	if values, ok := ctx.Value(collectionDeliveryKey{}).(*[]CollectionStorageDelivery); ok {
		*values = append(*values, value)
	}
}

// Permanent deletion is local to this node; it must not orphan an authoritative center dataset.
func RequireLocalCollectionPurge(in any, id string) error {
	p, err := collectionStorage(in, id, true)
	if err != nil {
		return err
	}
	if p.Mode != "local" {
		return ErrStorageOperation
	}
	return requireCollectionDataWrite(in, id)
}
