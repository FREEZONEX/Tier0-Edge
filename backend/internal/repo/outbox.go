package repo

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type OutboxEvent struct {
	ID              int64           `gorm:"column:id;primaryKey" json:"id"`
	EventID         string          `gorm:"column:event_id;uniqueIndex:idx_sys_outbox_event_event_id" json:"eventId"`
	EventType       string          `gorm:"column:event_type" json:"eventType"`
	AggregateType   string          `gorm:"column:aggregate_type" json:"aggregateType"`
	AggregateID     string          `gorm:"column:aggregate_id" json:"aggregateId"`
	Payload         json.RawMessage `gorm:"column:payload;type:jsonb" json:"payload"`
	Status          string          `gorm:"column:status" json:"status"`
	Attempts        int             `gorm:"column:attempts" json:"attempts"`
	NextRetryTime   int64           `gorm:"column:next_retry_time" json:"nextRetryTime"`
	LastError       string          `gorm:"column:last_error" json:"lastError"`
	LockedBy        string          `gorm:"column:locked_by" json:"lockedBy"`
	LockedUntilTime int64           `gorm:"column:locked_until_time" json:"lockedUntilTime"`
	// RetentionSampleConfirmed is supplied by the validated Fleet storage ACK.
	RetentionSampleConfirmed bool  `gorm:"-" json:"-"`
	HeadLeaseID              int64 `gorm:"-" json:"-"`
	// A scheduling hint, never a substitute for claiming the other FIFO head.
	OtherStorageHeads bool `gorm:"-" json:"-"`
	// Only the actual head carries the immutable original member identities.
	HeadLeaseMembers []string `gorm:"-" json:"-"`
	OnlyTime
}

func (OutboxEvent) TableName() string { return "sys_outbox_event" }

func (r *OutboxRepo) EnqueueOutbox(ctx context.Context, event OutboxEvent) error {
	if r.table == "uns_collection_storage_outbox" && (event.EventType == CollectionStorageEvent || event.EventType == ProgramCloudOutputEvent) {
		return r.enqueueStorageEvent(ctx, event)
	}
	return r.EnqueueOutboxAt(ctx, event, time.Now())
}

// EnqueueOutboxAt stores an explicit not-before time for an ordinary outbox event.
func (r *OutboxRepo) EnqueueOutboxAt(ctx context.Context, event OutboxEvent, at time.Time) error {
	prepareOutboxEvent(&event, at.UTC().UnixMilli())
	return r.query(ctx).
		Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "event_id"}}, DoNothing: true}).
		Create(&event).Error
}

func prepareOutboxEvent(event *OutboxEvent, now int64) {
	if len(event.Payload) == 0 {
		event.Payload = json.RawMessage(`{}`)
	}
	event.Status = "pending"
	event.Attempts = 0
	event.NextRetryTime = now
}

// Conflicting inserts abort the caller's transaction so the existing payload
// can be checked on retry.
func (r *OutboxRepo) EnqueueOutboxBatch(ctx context.Context, events []OutboxEvent) error {
	if len(events) == 0 {
		return nil
	}
	if r.table == "uns_collection_storage_outbox" {
		return r.enqueueStorageBatch(ctx, events, nil)
	}
	now := time.Now().UTC().UnixMilli()
	for i := range events {
		prepareOutboxEvent(&events[i], now)
	}
	return r.query(ctx).Create(&events).Error
}

// EnqueueRecordBackfill transfers the original upload deadline with its exact
// event. An already due snapshot must not wait for another collection period.
func (r *OutboxRepo) EnqueueRecordBackfill(ctx context.Context, events []OutboxEvent, source []CollectionRecordBackfill) error {
	if r.table != "uns_collection_storage_outbox" || len(events) == 0 {
		return ErrInvalidArgument
	}
	originals := make(map[string]*CollectionRecordBackfill, len(source))
	for i := range source {
		originals[source[i].EventID] = &source[i]
	}
	return r.enqueueStorageBatch(ctx, events, originals)
}

func (r *OutboxRepo) enqueueStorageBatch(ctx context.Context, events []OutboxEvent, originals map[string]*CollectionRecordBackfill) error {
	var admission collectionStorageAdmission
	if originals == nil {
		var err error
		admission, err = r.collectionStorageAdmission(ctx)
		if err != nil {
			return err
		}
	} else {
		if err := r.db.WithContext(ctx).Raw("SELECT statement_timestamp() AS at,floor(extract(epoch FROM statement_timestamp())*1000)::bigint AS next_retry_time").Scan(&admission).Error; err != nil {
			return err
		}
	}
	type storageRow struct {
		OutboxEvent
		ReleaseAtMS          int64
		UploadPolicyRevision *int64
	}
	rows := make([]storageRow, len(events))
	for i, event := range events {
		prepareOutboxEvent(&event, admission.NextRetryTime)
		event.CreatedTime, event.UpdatedTime = admission.At, admission.At
		rows[i].OutboxEvent = event
		if originals != nil {
			snapshot := originals[event.EventID]
			if snapshot == nil || event.EventType != CollectionStorageEvent {
				return ErrInvalidArgument
			}
			rows[i].ReleaseAtMS = snapshot.ReleaseAtMS
			rows[i].UploadPolicyRevision = snapshot.UploadPolicyRevision
		} else if event.EventType == CollectionStorageEvent {
			rows[i].ReleaseAtMS = admission.ReleaseAtMS
			rows[i].UploadPolicyRevision = admission.UploadPolicyRevision
		}
	}
	return r.query(ctx).Create(&rows).Error
}

const collectionStorageAdmissionSQL = `
 SELECT t.at, t.ms AS next_retry_time,
  CASE WHEN COALESCE(p.upload_mode,'periodic')='periodic'
       THEN (t.ms / v.interval_ms + 1) * v.interval_ms ELSE 0 END AS release_at_ms,
  p.upload_revision AS upload_policy_revision
 FROM (
  SELECT statement_timestamp() AS at, floor(extract(epoch FROM statement_timestamp()) * 1000)::bigint AS ms
 ) t LEFT JOIN uns_storage_policy p ON p.id='edge'
 CROSS JOIN LATERAL (SELECT COALESCE(p.flush_interval_ms, ?::bigint) AS interval_ms) v`

type collectionStorageAdmission struct {
	At                   time.Time
	NextRetryTime        int64
	ReleaseAtMS          int64
	UploadPolicyRevision *int64
}

func (r *OutboxRepo) collectionStorageAdmission(ctx context.Context) (collectionStorageAdmission, error) {
	var admission collectionStorageAdmission
	err := r.db.WithContext(ctx).Raw(collectionStorageAdmissionSQL, defaultStorageUploadIntervalMS).Scan(&admission).Error
	return admission, err
}

// Use the database clock for queue eligibility. Only Collection replication
// observes the configured release window.
func (r *OutboxRepo) enqueueStorageEvent(ctx context.Context, event OutboxEvent) error {
	prepareOutboxEvent(&event, 0)
	replication := event.EventType == CollectionStorageEvent
	return r.query(ctx).Exec(`
WITH admission AS (`+collectionStorageAdmissionSQL+`)
INSERT INTO uns_collection_storage_outbox
 (event_id,event_type,aggregate_type,aggregate_id,payload,next_retry_time,release_at_ms,upload_policy_revision,created_time,updated_time)
SELECT ?,?,?,?,?::jsonb,next_retry_time,CASE WHEN ? THEN release_at_ms ELSE 0 END,
       CASE WHEN ? THEN upload_policy_revision END,at,at
FROM admission
ON CONFLICT (event_id) DO NOTHING`, defaultStorageUploadIntervalMS, event.EventID, event.EventType, event.AggregateType, event.AggregateID, string(event.Payload), replication, replication).Error
}

// ClaimOutbox atomically locks and returns a batch of pending events. The
// SELECT ... FOR UPDATE SKIP LOCKED self-join has no gorm builder equivalent,
// so it stays as raw SQL.
func (r *OutboxRepo) ClaimOutbox(ctx context.Context, worker string, limit int, lockMs int64) ([]OutboxEvent, error) {
	if limit <= 0 {
		limit = 10
	}
	now := time.Now().UTC().UnixMilli()
	var out []OutboxEvent
	err := r.query(ctx).Raw(r.sql(`
UPDATE sys_outbox_event
SET locked_by=?, locked_until_time=?, updated_time=?
WHERE id IN (
    SELECT id FROM sys_outbox_event
    WHERE status='pending'
      AND next_retry_time <= ?
      AND (locked_until_time=0 OR locked_until_time < ?)
    ORDER BY created_time, id
    LIMIT ?
    FOR UPDATE SKIP LOCKED
)
RETURNING id, event_id, event_type, aggregate_type, aggregate_id, payload, status, attempts, next_retry_time, last_error, locked_by, locked_until_time, created_time, updated_time`),
		worker, now+lockMs, repoTimeFromMilli(now), now, now, limit).Scan(&out).Error
	return out, err
}

func (r *OutboxRepo) ClaimOutboxByTypes(ctx context.Context, worker string, eventTypes []string, limit int, lockMs int64) ([]OutboxEvent, error) {
	if len(eventTypes) == 0 {
		return nil, nil
	}
	if limit <= 0 {
		limit = 10
	}
	if r.table == "uns_collection_storage_outbox" {
		return r.claimStorageBatch(ctx, eventTypes, limit, lockMs)
	}
	now := time.Now().UTC().UnixMilli()
	var out []OutboxEvent
	err := r.query(ctx).Raw(r.sql(`
UPDATE sys_outbox_event
SET locked_by=?, locked_until_time=?, updated_time=?
WHERE id IN (
    SELECT id FROM sys_outbox_event
    WHERE status='pending'
      AND event_type IN ?
      AND next_retry_time <= ?
      AND (locked_until_time=0 OR locked_until_time < ?)
    ORDER BY created_time, id
    LIMIT ?
    FOR UPDATE SKIP LOCKED
)
RETURNING id, event_id, event_type, aggregate_type, aggregate_id, payload, status, attempts, next_retry_time, last_error, locked_by, locked_until_time, created_time, updated_time`),
		worker, now+lockMs, repoTimeFromMilli(now), eventTypes, now, now, limit).Scan(&out).Error
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].CreatedTime.Equal(out[j].CreatedTime) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedTime.Before(out[j].CreatedTime)
	})
	return out, err
}

func (r *OutboxRepo) MarkOutboxDone(ctx context.Context, eventID string) error {
	return r.markOutboxDone(r.query(ctx).Where("event_id = ?", eventID))
}

func (r *OutboxRepo) MarkClaimedOutboxDone(ctx context.Context, event OutboxEvent) error {
	if r.table == "uns_collection_storage_outbox" {
		if _, _, virtual := collectionHeadLease(event); virtual {
			_, err := r.CompleteClaimedOutboxBatch(ctx, []OutboxEvent{event})
			return err
		}
	}
	if r.table == "uns_collection_storage_outbox" && event.RetentionSampleConfirmed {
		return r.MarkClaimedOutboxBatchDone(ctx, []OutboxEvent{event})
	}
	if r.table == "uns_collection_storage_outbox" {
		return r.markOutboxDoneRows(r.claimedOutboxRow(ctx, event), &OutboxEvent{}, event.EventType == ProgramCloudOutputEvent).Error
	}
	return r.markOutboxDone(r.claimedOutboxRow(ctx, event))
}

func (r *OutboxRepo) MarkClaimedOutboxBatchDone(ctx context.Context, events []OutboxEvent) error {
	_, err := r.CompleteClaimedOutboxBatch(ctx, events)
	return err
}

// CompleteClaimedOutboxBatch counts only rows with current leases and saves
// retention proof in the same transaction as their completion.
func (r *OutboxRepo) CompleteClaimedOutboxBatch(ctx context.Context, events []OutboxEvent) (int64, error) {
	if len(events) == 0 {
		return 0, nil
	}
	if r.table == "uns_collection_storage_outbox" {
		proofs := make(map[string]struct{})
		compactCloudOutput := false
		headLease := false
		for i := range events {
			event := &events[i]
			if !headLease && strings.HasPrefix(event.LockedBy, "ch/") {
				_, _, headLease = collectionHeadLease(*event)
			}
			compactCloudOutput = compactCloudOutput || event.EventType == ProgramCloudOutputEvent
			if event.RetentionSampleConfirmed && event.EventType == CollectionStorageEvent {
				proofs[event.EventID] = struct{}{}
			}
		}
		if headLease {
			if !sameCollectionStorageLease(events) {
				return 0, ErrConflict
			}
			return r.completeCollectionHeadLease(ctx, events, proofs)
		}
		if len(proofs) > 0 {
			return r.completeStorageBatchWithProofs(ctx, events, proofs, compactCloudOutput)
		}
		result := r.markOutboxDoneRows(r.claimedStorageOutboxBatch(ctx, events), &OutboxEvent{}, compactCloudOutput)
		return result.RowsAffected, result.Error
	}
	ids := make([]string, 0, len(events))
	for _, event := range events {
		ids = append(ids, event.EventID)
	}
	result := r.markOutboxDoneRows(r.query(ctx).Where("event_id IN ?", ids), &OutboxEvent{}, false)
	return result.RowsAffected, result.Error
}

// MarkClaimedCollectionStorageBatchDeferred releases events that were deferred
// behind an earlier delivery without changing their attempts or release window.
func (r *OutboxRepo) MarkClaimedCollectionStorageBatchDeferred(ctx context.Context, events []OutboxEvent) error {
	if len(events) == 0 {
		return nil
	}
	if r.table != "uns_collection_storage_outbox" {
		return ErrInvalidArgument
	}
	for _, event := range events {
		if _, _, virtual := collectionHeadLease(event); virtual {
			return ErrConflict
		}
	}
	now := time.Now().UTC().UnixMilli()
	return r.claimedStorageOutboxBatch(ctx, events).Where("event_type=?", CollectionStorageEvent).
		Model(&OutboxEvent{}).Updates(touchValues(map[string]any{
		"next_retry_time":   now,
		"last_error":        CollectionStorageWaitingForPriorDelivery,
		"locked_by":         "",
		"locked_until_time": 0,
	}, now)).Error
}

func (r *OutboxRepo) claimedStorageOutboxBatch(ctx context.Context, events []OutboxEvent) *gorm.DB {
	row := r.query(ctx).Where("status='pending' AND locked_until_time>floor(extract(epoch FROM statement_timestamp()) * 1000)::bigint")
	if len(events) == 0 {
		return row.Where("FALSE")
	}
	first := events[0]
	commonLease := true
	for _, event := range events[1:] {
		if event.LockedBy != first.LockedBy || event.LockedUntilTime != first.LockedUntilTime {
			commonLease = false
			break
		}
	}
	if commonLease {
		// One FIFO claim stamps one lease on the entire prefix. Express it once
		// instead of building thousands of OR-ed three-column tuples, while
		// retaining the exact identity, owner, expiry and live-lease guards.
		ids := make([]string, len(events))
		for i, event := range events {
			ids[i] = event.EventID
		}
		return row.Where("event_id IN (SELECT jsonb_array_elements_text(?::jsonb)) AND locked_by=? AND locked_until_time=?", outboxEventIDsJSON(ids), first.LockedBy, first.LockedUntilTime)
	}
	leases := make([][]any, 0, len(events))
	for _, event := range events {
		leases = append(leases, []any{event.EventID, event.LockedBy, event.LockedUntilTime})
	}
	return row.Where("(event_id, locked_by, locked_until_time) IN ?", leases)
}

// A relation-valued set remains a hash/index join with a generic prepared plan.
// Thousands of separate IN parameters can degrade into a linear array test for
// every outbox row once PostgreSQL stops planning with their literal values.
func outboxEventIDsJSON(ids []string) string {
	if len(ids) == 0 {
		return "[]"
	}
	encoded, _ := json.Marshal(ids) // strings have no marshaling failure mode
	return string(encoded)
}

func (r *OutboxRepo) ReleaseClaimedStorageBatch(ctx context.Context, events []OutboxEvent) error {
	if len(events) == 0 {
		return nil
	}
	if r.table != "uns_collection_storage_outbox" {
		return ErrInvalidArgument
	}
	for _, event := range events {
		if _, _, virtual := collectionHeadLease(event); virtual {
			return ErrConflict
		}
	}
	return r.claimedStorageOutboxBatch(ctx, events).Model(&OutboxEvent{}).
		Updates(map[string]any{"locked_by": "", "locked_until_time": 0}).Error
}

func (r *OutboxRepo) markOutboxDone(row *gorm.DB) error {
	return r.markOutboxDoneRows(row, &OutboxEvent{}, true).Error
}

func (r *OutboxRepo) markOutboxDoneRows(row *gorm.DB, model any, compactCloudOutput bool) *gorm.DB {
	now := time.Now().UTC().UnixMilli()
	values := map[string]any{"status": "done", "locked_by": "", "locked_until_time": 0}
	if r.table == "uns_collection_storage_outbox" && compactCloudOutput {
		// 清除已确认的直出业务数据，保留目标、运行及摘要供状态回读和幂等校验。
		values["payload"] = gorm.Expr("CASE WHEN event_type=? THEN payload #- '{delivery,value}' ELSE payload END", ProgramCloudOutputEvent)
	}
	return row.Model(model).Updates(touchValues(values, now))
}

func (r *OutboxRepo) MarkOutboxRetry(ctx context.Context, eventID string, attempts int, nextRetryTime int64, lastError string) error {
	return r.markOutboxRetry(r.query(ctx).Where("event_id = ?", eventID), attempts, nextRetryTime, lastError)
}

func (r *OutboxRepo) MarkClaimedOutboxRetry(ctx context.Context, event OutboxEvent, attempts int, nextRetryTime int64, lastError string) error {
	if _, _, virtual := collectionHeadLease(event); virtual {
		return ErrConflict
	}
	return r.markOutboxRetry(r.claimedOutboxRow(ctx, event), attempts, nextRetryTime, lastError)
}

func (r *OutboxRepo) claimedOutboxRow(ctx context.Context, event OutboxEvent) *gorm.DB {
	row := r.query(ctx).Where("event_id = ?", event.EventID)
	if r.table == "uns_collection_storage_outbox" {
		row = row.Where("status='pending' AND locked_by=? AND locked_until_time=? AND locked_until_time>floor(extract(epoch FROM statement_timestamp()) * 1000)::bigint", event.LockedBy, event.LockedUntilTime)
	}
	return row
}

func (r *OutboxRepo) markOutboxRetry(row *gorm.DB, attempts int, nextRetryTime int64, lastError string) error {
	now := time.Now().UTC().UnixMilli()
	status := "pending"
	if attempts >= 5 && r.table != "uns_collection_storage_outbox" {
		status = "dead"
	}
	return row.Model(&OutboxEvent{}).
		Updates(touchValues(map[string]any{
			"status":            gorm.Expr("CASE WHEN event_type = ? THEN 'pending' ELSE ? END", "fleet.user.sync.requested", status),
			"attempts":          attempts,
			"next_retry_time":   nextRetryTime,
			"last_error":        lastError,
			"locked_by":         "",
			"locked_until_time": 0,
		}, now)).Error
}

type OutboxRepo struct {
	claimMu              sync.Mutex
	recordHeadsOnly      bool
	pagePrefetch         int
	recordPrefetch       int
	streamPrefetch       int
	pageCenter           string
	lastCollection       string
	claimLimit           int
	collectionClaimLimit int
	claimLimitUntil      time.Time
	db                   *gorm.DB
	table                string
}

// PrefetchCollectionPages lets the replication worker drain consecutive wire
// pages under one lease. Stream output keeps its configured claim size.
func (r *OutboxRepo) PrefetchCollectionPages(centerID string, count int) {
	r.claimMu.Lock()
	defer r.claimMu.Unlock()
	if count <= 0 {
		centerID = ""
	}
	r.pageCenter, r.pagePrefetch = centerID, count
	r.recordPrefetch, r.streamPrefetch = 0, 0
}

// PrefetchStoragePages keeps the FIFO lease proportional to the actual head.
// Record pages are sequential. Lease one page so a slow target cannot reserve
// several minutes of work ahead of a different Collection or Stream.
func (r *OutboxRepo) PrefetchStoragePages(center string, samples, records, streams int) {
	r.claimMu.Lock()
	defer r.claimMu.Unlock()
	r.pageCenter = center
	r.pagePrefetch = max(1, samples)
	r.recordPrefetch = max(1, records)
	r.streamPrefetch = max(1, streams)
}

func (r *OutboxRepo) query(ctx context.Context) *gorm.DB { return r.db.WithContext(ctx).Table(r.table) }
func (r *OutboxRepo) sql(s string) string                { return strings.ReplaceAll(s, "sys_outbox_event", r.table) }
func NewStorageOutboxRepo(in any) *OutboxRepo {
	return &OutboxRepo{db: GetUnsConn(in), table: "uns_collection_storage_outbox"}
}

// NewStorageRecordOutboxRepo borrows only independent Record heads. The
// shared sender remains responsible for definitions, Sample and Stream order.
func NewStorageRecordOutboxRepo(in any) *OutboxRepo {
	r := NewStorageOutboxRepo(in)
	r.recordHeadsOnly = true
	return r
}

// 已完成事件保留重试窗口后分批清理；幂等性仍由目标表的 event_id 保证。
func (r *OutboxRepo) PruneCompletedOutbox(ctx context.Context, eventTypes []string, before time.Time, limit int) (int64, error) {
	if len(eventTypes) == 0 {
		return 0, nil
	}
	if before.IsZero() || limit <= 0 || limit > 1000 {
		return 0, ErrInvalidArgument
	}
	result := r.query(ctx).Exec(r.sql(`
DELETE FROM sys_outbox_event
WHERE id IN (
    SELECT id FROM sys_outbox_event
    WHERE status = 'done' AND event_type IN ? AND updated_time < ?
    ORDER BY updated_time, id
    LIMIT ?
    FOR UPDATE SKIP LOCKED
)`), eventTypes, before, limit)
	return result.RowsAffected, result.Error
}

func NewOutboxRepo(in any) *OutboxRepo {
	return &OutboxRepo{db: GetCommonConn(in), table: "sys_outbox_event"}
}

func (r *OutboxRepo) GetOutboxEvent(ctx context.Context, eventID string) (OutboxEvent, error) {
	var event OutboxEvent
	err := r.query(ctx).Where("event_id = ?", eventID).First(&event).Error
	return event, err
}

func (r *OutboxRepo) GetOutboxPayloads(ctx context.Context, ids []string) (map[string]json.RawMessage, error) {
	var rows []OutboxEvent
	err := r.query(ctx).Select("event_id", "payload").Where("event_id IN ?", ids).Scan(&rows).Error
	payloads := make(map[string]json.RawMessage, len(rows))
	for _, row := range rows {
		payloads[row.EventID] = row.Payload
	}
	return payloads, err
}

func (r *OutboxRepo) UpdateOutboxPayload(ctx context.Context, eventID string, payload json.RawMessage) error {
	result := r.query(ctx).Model(&OutboxEvent{}).Where("event_id = ?", eventID).Update("payload", payload)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// Claim the actual queue head before leasing its prefix. SKIP LOCKED is
// applied to heads so another worker cannot skip a locked head into its tail.
// Read one bounded prefix and stop at the first ineligible or skipped row.
// The cursor distributes ready heads across Collections.
// Old releases applied retry delays to Collection rows whose delivery was
// deferred. Ignore those delays when the rows reach the FIFO head or prefix.
func (r *OutboxRepo) claimStorageBatch(ctx context.Context, eventTypes []string, limit int, lockMs int64) ([]OutboxEvent, error) {
	r.claimMu.Lock()
	defer r.claimMu.Unlock()
	// A slow claim holds the only drain loop for every destination. Bound
	// the database operation separately from delivery and let the next poll
	// try a smaller FIFO prefix after a timeout. No ACK is inferred.
	collectionLimit := limit
	if r.pagePrefetch > 0 {
		collectionLimit = r.pagePrefetch
	}
	if time.Now().Before(r.claimLimitUntil) {
		limit = min(limit, r.claimLimit)
		collectionLimit = min(collectionLimit, r.collectionClaimLimit)
	}
	// Only the Fleet sender negotiates per-kind limits. Other claim callers
	// consume a generic FIFO prefix, including mixed events for one aggregate.
	splitPages := r.recordPrefetch > 0
	recordLimit, streamLimit := collectionLimit, limit
	if r.recordPrefetch > 0 {
		// The negotiated Sample window can be smaller than one Record
		// page. Use the worker's own claim budget for both non-Sample lanes.
		recordLimit = min(limit, r.recordPrefetch)
	}
	if r.streamPrefetch > 0 {
		streamLimit = min(streamLimit, r.streamPrefetch)
	}
	claimCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var rows []OutboxEvent
	const claimSQL = `
WITH RECURSIVE timing AS (
 SELECT statement_timestamp() AS at, floor(extract(epoch FROM statement_timestamp()) * 1000)::bigint AS ms,
  ?::text AS collection_event, ?::text AS waiting_for_prior, ?::boolean AS split_pages, ?::boolean AS records_only
), ` + storageOutboxHeads + `, chosen AS MATERIALIZED (
 SELECT h.aggregate_id, h.id, h.event_type, h.aggregate_type,
   COALESCE(h.payload->>'kind'='sample',false) AS is_sample, h.event_type=t.collection_event AND
   COALESCE(h.payload #>> '{policy,centerId}'=NULLIF(?, ''),false) AS negotiated
 FROM uns_collection_storage_outbox h JOIN heads ON h.id=heads.id CROSS JOIN timing t
 WHERE h.status='pending' AND h.event_type IN ?
   AND (NOT t.records_only OR (h.event_type=t.collection_event AND h.aggregate_type='collection'
        AND h.payload->>'kind' IN ('create','upsert','update','delete')))
   AND (h.next_retry_time<=t.ms OR (h.event_type=t.collection_event AND h.last_error=t.waiting_for_prior))
   AND h.locked_until_time<t.ms AND h.release_at_ms<=t.ms
   AND (h.event_type<>? OR h.created_time<=t.at-interval '200 milliseconds')
 ORDER BY CASE WHEN h.aggregate_id>? THEN 0 ELSE 1 END,h.aggregate_id
 LIMIT 1 FOR UPDATE OF h SKIP LOCKED
), prefix AS MATERIALIZED (
 SELECT p.id,p.event_type IN ?
  AND (NOT t.split_pages OR (p.event_type=c.event_type
    AND (p.id=c.id OR p.aggregate_type<>'collection.definition')
    AND (p.event_type<>t.collection_event OR p.is_sample=c.is_sample)))
  AND (p.next_retry_time<=t.ms OR (p.event_type=t.collection_event AND p.last_error=t.waiting_for_prior))
  AND p.locked_until_time<t.ms AND p.release_at_ms<=t.ms
  AND sum(p.payload_bytes) OVER (ORDER BY p.id) <=
    CASE WHEN t.split_pages AND c.event_type=t.collection_event AND NOT c.is_sample THEN 8388608 ELSE 16777216 END AS ready
 FROM chosen c CROSS JOIN timing t CROSS JOIN LATERAL (
  SELECT o.id,o.event_type,o.aggregate_type,o.next_retry_time,o.last_error,o.locked_until_time,o.release_at_ms,
         COALESCE(o.payload->>'kind'='sample',false) AS is_sample,
         octet_length(o.payload::text) AS payload_bytes
  FROM uns_collection_storage_outbox o
  WHERE o.aggregate_id=c.aggregate_id AND o.status='pending' AND o.id>=c.id
  ORDER BY o.id LIMIT CASE
   WHEN c.event_type<>t.collection_event THEN ?::bigint
   WHEN t.split_pages AND c.aggregate_type='collection.definition' THEN 1
   WHEN NOT c.is_sample THEN CASE WHEN t.split_pages THEN ?::bigint WHEN c.negotiated THEN ?::bigint ELSE ?::bigint END
   WHEN c.negotiated THEN ?::bigint ELSE ?::bigint END
 ) p
), first_unready AS MATERIALIZED (
 SELECT min(id) AS id FROM prefix WHERE NOT ready
), locked AS MATERIALIZED (
 SELECT o.id
 FROM uns_collection_storage_outbox o CROSS JOIN timing t
 -- Freeze the bounded candidate set before touching business rows. A cached
 -- empty-table plan must not rescan the entire table once per prefix member.
 WHERE o.id=ANY(ARRAY(
   SELECT p.id FROM prefix p CROSS JOIN first_unready b
   WHERE b.id IS NULL OR p.id<b.id
 ))
   AND o.status='pending'
   AND (o.next_retry_time<=t.ms OR (o.event_type=t.collection_event AND o.last_error=t.waiting_for_prior))
   AND o.locked_until_time<t.ms AND o.release_at_ms<=t.ms
 ORDER BY o.id FOR UPDATE OF o SKIP LOCKED
), first_skipped AS MATERIALIZED (
 -- Freshly filled queues can still have empty-table statistics. Compute
 -- this bounded set difference once; a nested-loop anti-join can otherwise
 -- rescan the locked prefix for every candidate and every update.
 SELECT min(id) AS id FROM (
   SELECT id FROM prefix EXCEPT SELECT id FROM locked
 ) skipped
), safe_ids AS MATERIALIZED (
 SELECT ARRAY(
   SELECT l.id FROM locked l CROSS JOIN first_skipped b
   WHERE b.id IS NULL OR l.id<b.id ORDER BY l.id
 ) AS ids
), options AS MATERIALIZED (
 SELECT s.ids,t.at,t.ms+?::bigint AS until_ms,
  (c.negotiated AND cardinality(s.ids)>1
   AND NOT EXISTS(SELECT 1 FROM uns_collection_storage_outbox e WHERE e.id=ANY(s.ids) AND e.event_type<>?)) AS head_only,
  (t.split_pages AND NOT t.records_only AND c.event_type=t.collection_event
   AND NOT c.is_sample AND EXISTS(SELECT 1 FROM heads OFFSET 1)) AS other_heads,
  ?::text AS token
 FROM safe_ids s CROSS JOIN timing t CROSS JOIN chosen c
), settings AS MATERIALIZED (
 SELECT o.*,cardinality(ids) AS member_count,CASE WHEN head_only THEN 'ch/'||token||'/'||ids[1]||'/'||ids[cardinality(ids)] ELSE token END AS owner FROM options o
), leased AS (
 UPDATE uns_collection_storage_outbox o SET locked_by=s.owner,locked_until_time=s.until_ms,updated_time=s.at
 FROM settings s
 WHERE o.id=ANY(s.ids) AND (NOT s.head_only OR o.id=s.ids[1])
 RETURNING o.id,o.event_id,o.event_type,o.aggregate_type,o.aggregate_id,o.payload,o.status,o.attempts,
  o.next_retry_time,o.last_error,o.locked_by,o.locked_until_time,o.created_time,o.updated_time
)
SELECT * FROM (
 SELECT l.*,s.member_count,s.other_heads FROM leased l,settings s WHERE NOT s.head_only
 UNION ALL
 SELECT o.id,o.event_id,o.event_type,o.aggregate_type,o.aggregate_id,o.payload,o.status,o.attempts,
  o.next_retry_time,o.last_error,s.owner,s.until_ms,o.created_time,s.at,s.member_count,s.other_heads
 FROM uns_collection_storage_outbox o,settings s WHERE s.head_only AND o.id=ANY(s.ids) AND EXISTS(SELECT 1 FROM leased)
) claimed ORDER BY id`
	// PostgreSQL can finish the UPDATE before the client has read every row.
	// Commit only after Scan succeeds, so a timed-out read cannot strand an
	// unseen FIFO head for the full delivery lease.
	err := r.query(claimCtx).Transaction(func(tx *gorm.DB) error {
		result, err := tx.Raw(claimSQL, CollectionStorageEvent, CollectionStorageWaitingForPriorDelivery, splitPages, r.recordHeadsOnly,
			r.pageCenter, eventTypes, ProgramCloudOutputEvent, r.lastCollection,
			eventTypes, streamLimit, recordLimit, collectionLimit, min(collectionLimit, limit), collectionLimit, limit, lockMs, CollectionStorageEvent, uuid.NewString()).Rows()
		if err != nil {
			return err
		}
		defer result.Close()
		// Preserve the full claim projection, allocating the slice only when a
		// nonempty result arrives. Avoid per-column ORM reflection on large leases.
		var event OutboxEvent
		var memberCount int
		for result.Next() {
			if err := result.Scan(&event.ID, &event.EventID, &event.EventType, &event.AggregateType, &event.AggregateID,
				&event.Payload, &event.Status, &event.Attempts, &event.NextRetryTime, &event.LastError,
				&event.LockedBy, &event.LockedUntilTime, &event.CreatedTime, &event.UpdatedTime, &memberCount, &event.OtherStorageHeads); err != nil {
				return err
			}
			if rows == nil {
				rows = make([]OutboxEvent, 0, memberCount)
			}
			rows = append(rows, event)
			event = OutboxEvent{}
		}
		return result.Err()
	})
	if err != nil && claimCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil {
		// Back off each lane from its current size. A slow negotiated read of
		// 40,960 rows must not collapse to half the ordinary 2,048-row claim.
		r.claimLimit = max(1, limit/2)
		r.collectionClaimLimit = max(1, collectionLimit/2)
		r.claimLimitUntil = time.Now().Add(time.Minute)
	}
	if err != nil {
		return nil, err
	}
	if len(rows) > 0 {
		r.lastCollection = rows[0].AggregateID
		if head, _, ok := collectionHeadLease(rows[0]); ok {
			members := make([]string, len(rows))
			for i := range rows {
				rows[i].HeadLeaseID = head
				members[i] = rows[i].EventID
			}
			for i := range rows {
				if rows[i].ID == head {
					rows[i].HeadLeaseMembers = members
					break
				}
			}
		}
	}
	return rows, err
}
