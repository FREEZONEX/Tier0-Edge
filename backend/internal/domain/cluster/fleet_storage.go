package cluster

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"backend/internal/domain/license"
	"backend/internal/domain/unsmeta"
	"backend/internal/domain/unsv2"
	"backend/internal/fleetlink"
	"backend/internal/infra/outbox"
	"backend/internal/nativedesktop"
	"backend/internal/repo"
	"github.com/google/uuid"
	"github.com/zeromicro/go-zero/core/logx"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	legacyStorageBatchSize   = 16
	storageCommitUnconfirmed = "CENTER_COMMIT_NOT_CONFIRMED"
)

type FleetStorageRequest struct {
	NodeID             string `json:"nodeId,omitempty"`
	TargetCollectionID string `json:"targetCollectionId,omitempty"`
}

// NativeSyncStatus reports delivery separately from a healthy cloud connection.
// Counts are scoped by FleetStorage to the active authenticated destination.
func (s *Service) NativeSyncStatus(ctx context.Context) nativedesktop.SyncStatus {
	result := nativedesktop.SyncStatus{State: "unknown"}
	raw, err := s.FleetStorage(ctx, "get", FleetStorageRequest{})
	if err != nil {
		return result
	}
	state, ok := raw.(map[string]any)
	if !ok {
		return result
	}
	definitions, ok := state["definitions"].(map[string]any)
	if !ok {
		return result
	}
	delivery, ok := state["delivery"].(storageDeliveryCounts)
	if !ok {
		return result
	}
	result.DefinitionsFailed, _ = definitions["failed"].(int64)
	pending, _ := definitions["pending"].(int64)
	result.DeliveriesFailed, result.Pending = delivery.Failed, delivery.Pending+pending
	result.State = "upToDate"
	if policy, ok := state["policy"].(repo.GlobalStoragePolicy); ok && policy.Mode == "local" {
		result.State = "localOnly"
	}
	if total, _ := definitions["total"].(int64); total == 0 && delivery.Received == 0 && result.State == "upToDate" {
		result.State = "idle"
	}
	if result.Pending > 0 {
		result.State = "pending"
	}
	if result.DefinitionsFailed > 0 || result.DeliveriesFailed > 0 {
		result.State = "partialFailure"
	}
	return result
}

type storageDeliveryCounts struct {
	Received          int64  `json:"received"`
	Pending           int64  `json:"pending"`
	Committed         int64  `json:"committed"`
	Failed            int64  `json:"failed"`
	Rejected          int64  `json:"rejected,omitempty"`
	Blocked           int64  `json:"blocked,omitempty"`
	BackfillPending   int64  `json:"backfillPending,omitempty"`
	BackfillMissing   int64  `json:"backfillMissing,omitempty"`
	BackfillOversized int64  `json:"backfillOversized,omitempty"`
	OldestPendingAt   int64  `json:"oldestPendingAt,omitempty"`
	LastConfirmedAt   int64  `json:"lastConfirmedAt,omitempty"`
	LastFailure       string `json:"lastFailure,omitempty"`
}
type storageHistoricalDelivery struct {
	Pending int64 `json:"pending"`
	Failed  int64 `json:"failed"`
	Centers int64 `json:"centers"`
}
type storageConnection struct {
	Channels             fleetlink.Plan `json:"channels,omitzero"`
	ManagementTransport  string         `json:"managementTransport,omitempty"`
	RegisteredAt         int64          `json:"registeredAt,omitempty"`
	CenterType           string         `json:"centerType,omitempty"`
	LoginServer          string         `json:"loginServer,omitempty"`
	NetworkMode          string         `json:"networkMode,omitempty"`
	NodeID               string         `json:"nodeId"`
	CenterID             string         `json:"centerId"`
	CenterURL            string         `json:"centerUrl"`
	BusinessEndpoint     string         `json:"businessEndpoint,omitempty"`
	CenterTLSFingerprint string         `json:"centerTlsFingerprint,omitempty"`
}

func (c storageConnection) endpoint() string {
	endpoint := c.CenterURL
	if c.BusinessEndpoint != "" {
		endpoint = c.BusinessEndpoint
	}
	return endpoint
}

func (s *Service) storageConnection() (storageConnection, error) {
	var c storageConnection
	// A former Edge connection must not remain usable after promotion to center.
	if license.Default().IsHost() {
		return c, ErrHostCannotConnect
	}
	raw, e := os.ReadFile(filepath.Join(s.cfg.IdentityDir, "connection.json"))
	if e == nil {
		e = json.Unmarshal(raw, &c)
	}
	if e != nil || c.CenterID == "" || c.NodeID == "" || !validStorageChannels(c) {
		return c, ErrUnauthorized
	}
	unsmeta.SetCollectionStorageWindowCenter(c.CenterID)
	return c, nil
}
func storageGrant(node, target string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("collection-storage/"+node+"/"+target)).String()
}
func (s *Service) callStorageCenter(ctx context.Context, scope, resource string, payload any) (json.RawMessage, error) {
	c, err := s.storageConnection()
	if err != nil {
		return nil, err
	}
	return s.callStorageConnection(ctx, c, scope, resource, payload)
}
func (s *Service) callStorageConnection(ctx context.Context, c storageConnection, scope, resource string, payload any) (json.RawMessage, error) {
	return s.callStorageConsumer(ctx, c, scope, resource, "", payload)
}

func (s *Service) callStorageConsumer(ctx context.Context, c storageConnection, scope, resource, consumer string, payload any) (json.RawMessage, error) {
	transport := enterpriseFleet.storageRequest(c, s.cfg.DataTransport, scope)
	if transport.send == nil {
		return nil, ErrUnauthorized
	}
	ctx = context.WithValue(ctx, fleetTLSTargetKey{}, fleetTLSTarget{origin: c.endpoint(), pin: c.CenterTLSFingerprint})
	// A fresh registration at the same URL must not reuse a previous grant.
	token, cache, err := s.fleetPeerToken(ctx, c.endpoint(), c.NodeID, scope, resource, consumer, c.RegisteredAt)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(map[string]any{"resourceId": resource, "payload": payload})
	if err != nil || scope == "storage.target" && len(body) > maxStorageRequestBytes {
		return nil, ErrInvalid
	}
	responseLimit := fleetResponseBytes
	if scope == "storage.target" {
		request, _ := payload.(map[string]any)
		if batch, ok := request["deliveries"].([]repo.CollectionStorageDelivery); ok && len(batch) > 0 &&
			request["action"] == "commitBatch" && (c.CenterType != "cloud" || request["receiptMode"] != nil) {
			responseLimit = collectionReceiptResponseBytes
		}
	}
	result, err := transport.send(s, ctx, c, scope, token, body, responseLimit)
	// Busy responses and transport failures do not invalidate a signed token.
	// Keep it until expiry or a peer authorization rejection, which also avoids
	// extra proof exchanges when several storage batches are retried together.
	if errors.Is(err, ErrUnauthorized) || errors.Is(err, ErrFleetAuthorizationRevoked) {
		s.mu.Lock()
		if s.fleetTokens[cache].Token == token {
			delete(s.fleetTokens, cache)
		}
		s.mu.Unlock()
	}
	return result, err
}

// FleetStorage reports replication status for the local or selected Edge.
func (s *Service) FleetStorage(ctx context.Context, action string, req FleetStorageRequest) (any, error) {
	if action != "get" || req.TargetCollectionID != "" && !unsmeta.ValidID(req.TargetCollectionID) {
		return nil, ErrInvalid
	}
	if req.NodeID != "" {
		node := req.NodeID
		req.NodeID = ""
		return s.CallFleetNode(ctx, node, "storage.get", "node", req)
	}
	c, connectionErr := s.storageConnection()
	p, err := repo.GlobalStorage(ctx)
	if err != nil {
		return nil, err
	}
	// Delivery belongs to the immutable destination captured at enqueue time.
	// Use only the saved, authenticated connection identity, never a candidate
	// center from a pending registration or the current storage policy.
	centerID := ""
	if connectionErr == nil {
		centerID = c.CenterID
	}
	// Report queue and overflow identities in the same database snapshot. A
	// successful replay moves a member between the two tables atomically.
	const storageRows = `(
		SELECT id,status,last_error,created_time,updated_time,1 AS items,
			COALESCE(payload->'policy'->>'centerId',payload->'target'->>'centerId','') AS center,
			COALESCE(payload->'policy'->>'targetCollectionId',payload->'target'->>'collectionId') AS target
		FROM uns_collection_storage_outbox WHERE event_type IN ?
		UNION ALL
		SELECT 0,CASE WHEN k.status='pending' THEN 'backfill' ELSE k.status END,k.last_error,k.registered_at,k.last_scan_at,1,
			b.policy->>'centerId',b.policy->>'targetCollectionId'
		FROM uns_collection_storage_sample_backfill k
		JOIN uns_collection_storage_sample_binding b ON b.id=k.binding_id
		UNION ALL
		SELECT k.id,CASE WHEN k.status='pending' THEN 'backfill' ELSE k.status END,
			k.last_error,k.registered_at,k.last_scan_at,jsonb_array_length(k.identities),
			b.policy->>'centerId',b.policy->>'targetCollectionId'
		FROM uns_collection_storage_sample_backfill_batch k
		JOIN uns_collection_storage_sample_binding b ON b.id=k.binding_id
		UNION ALL
		SELECT r.id,CASE WHEN r.failure='' THEN 'pending' ELSE 'rejected' END,
			r.failure,r.created_at,r.created_at,1,r.center_id,NULLIF(r.target_collection_id,'')
		FROM public.uns_collection_storage_record_backfill r
		UNION ALL
		SELECT w.id,p.status,
			CASE WHEN p.status='rejected' THEN 'SAMPLE_APPEND_MEMBERS_REJECTED' ELSE '' END,
			w.created_time,COALESCE(page.confirmed_at,w.updated_time),p.items,
			w.payload #>> '{policy,centerId}',w.payload #>> '{policy,targetCollectionId}'
		FROM public.uns_collection_storage_window_page page
		JOIN public.uns_collection_storage_window w ON w.id=page.window_id
		CROSS JOIN LATERAL (VALUES
			('done',page.sample_count-COALESCE(jsonb_array_length(page.result->'failures'),0)),
			('rejected',COALESCE(jsonb_array_length(page.result->'failures'),0))
		) AS p(status,items)
		WHERE page.status IN ('done','rejected') AND p.items>0
		UNION ALL
		SELECT w.id,CASE WHEN w.status='pending' AND COALESCE(w.payload->>'sourceBinding','')<>'' THEN 'backfill' ELSE w.status END,
			w.last_error,w.created_time,w.updated_time,
			jsonb_array_length(w.payload->'samples')-completed.items,
			w.payload #>> '{policy,centerId}',w.payload #>> '{policy,targetCollectionId}'
		FROM public.uns_collection_storage_window w
		CROSS JOIN LATERAL (
			SELECT COALESCE(sum(page.sample_count),0) AS items
			FROM public.uns_collection_storage_window_page page
			WHERE page.window_id=w.id AND page.status IN ('done','rejected')
		) completed
		WHERE w.status IN ('pending','rejected') AND jsonb_typeof(w.payload->'samples')='array'
		  AND jsonb_array_length(w.payload->'samples')>completed.items
	) AS deliveries`
	rows := func() *gorm.DB {
		return repo.GetUnsConn(ctx).WithContext(ctx).Table(storageRows, []string{repo.CollectionStorageEvent, repo.ProgramCloudOutputEvent})
	}
	var counts storageDeliveryCounts
	if centerID != "" {
		delivery := rows().Where("center=?", centerID)
		if req.TargetCollectionID != "" {
			delivery = delivery.Where("target=?", req.TargetCollectionID)
		}
		const failed = "(status IN ('rejected','blocked','missing','oversized') OR (status='pending' AND last_error NOT IN ('','WAITING_FOR_PRIOR_DELIVERY')))"
		err = delivery.Session(&gorm.Session{}).Select(`
 COALESCE(sum(items),0) AS received,
 COALESCE(sum(items) FILTER(WHERE status IN ('pending','backfill')),0) AS pending,
 COALESCE(sum(items) FILTER(WHERE status='done'),0) AS committed,
 COALESCE(sum(items) FILTER(WHERE status='rejected'),0) AS rejected,
 COALESCE(sum(items) FILTER(WHERE status='blocked'),0) AS blocked,
 COALESCE(sum(items) FILTER(WHERE status='backfill'),0) AS backfill_pending,
 COALESCE(sum(items) FILTER(WHERE status='missing'),0) AS backfill_missing,
 COALESCE(sum(items) FILTER(WHERE status='oversized'),0) AS backfill_oversized,
 COALESCE(sum(items) FILTER(WHERE ` + failed + `),0) AS failed,
 COALESCE(floor(extract(epoch FROM min(created_time) FILTER(WHERE status IN ('pending','backfill'))) * 1000)::bigint,0) AS oldest_pending_at,
 COALESCE(floor(extract(epoch FROM max(updated_time) FILTER(WHERE status='done')) * 1000)::bigint,0) AS last_confirmed_at`).Scan(&counts).Error
		if err != nil {
			return nil, err
		}
		if counts.Failed > 0 {
			err = delivery.Where(failed).Order("updated_time DESC,id DESC").Limit(1).Pluck("last_error", &counts.LastFailure).Error
			if err != nil {
				return nil, err
			}
			counts.LastFailure = storageFailureReason(counts.LastFailure)
		}
	}
	var historical storageHistoricalDelivery
	err = rows().Where("status IN ('pending','rejected','blocked','backfill','missing','oversized') AND (? = '' OR center <> ?)", centerID, centerID).
		Select("COALESCE(sum(items) FILTER(WHERE status IN ('pending','backfill')),0) AS pending,COALESCE(sum(items) FILTER(WHERE last_error NOT IN ('','WAITING_FOR_PRIOR_DELIVERY')),0) AS failed,count(DISTINCT center) AS centers").Scan(&historical).Error
	if err != nil {
		return nil, err
	}
	var total, ready, failed int64
	if err := repo.StorageSyncCollections(ctx).Count(&total).Error; err != nil {
		return nil, err
	}
	if err := repo.StorageSyncCollections(ctx).Where("EXISTS (SELECT 1 FROM uns_storage_collection_mapping m WHERE m.collection_id=uns_meta.id AND m.center_id=? AND m.source_revision=uns_meta.revision AND m.target_collection_id<>'')", centerID).Count(&ready).Error; err != nil {
		return nil, err
	}
	if err := repo.StorageSyncCollections(ctx).Where("EXISTS (SELECT 1 FROM uns_storage_collection_mapping m WHERE m.collection_id=uns_meta.id AND m.center_id=? AND m.last_error<>'')", centerID).Count(&failed).Error; err != nil {
		return nil, err
	}
	p.Mode = "local"
	if centerID != "" && p.CenterID == centerID && total > 0 {
		p.Mode = "both"
	}
	return map[string]any{"policy": p, "effectiveRevision": p.Revision, "state": "effective", "connected": connectionErr == nil, "definitions": map[string]any{"total": total, "synced": ready, "pending": total - ready, "failed": failed}, "deliveryCenterId": centerID, "deliveryTargetCollectionId": req.TargetCollectionID, "delivery": counts, "historicalDelivery": historical}, nil
}

// Historical queue rows can carry arbitrary error detail. Keep the Fleet status
// response limited to known delivery reasons.
func storageFailureReason(reason string) string {
	switch reason {
	case "", "WAITING_FOR_PRIOR_DELIVERY_OR_CONNECTION", "CENTER_COMMIT_NOT_CONFIRMED", "CENTER_INVALID_BATCH_RECEIPTS":
		return reason
	case "INVALID_REQUEST", "SCHEMA_MISMATCH", "CONFLICT", "DEPENDENCY_REJECTED", "SOURCE_SAMPLE_MISSING", "SOURCE_SAMPLE_EXCEEDS_REPLAY_LIMIT",
		"SAMPLE_APPEND_MEMBERS_REJECTED", "SOURCE_SAMPLE_MISSING_OR_OVERSIZED", "SOURCE_SAMPLE_EXCEEDS_APPEND_LIMIT", "RECORD_EXCEEDS_DELIVERY_LIMIT":
		return reason
	case "CLOUD_OUTPUT_UNAVAILABLE", "STREAM_OUTPUT_INVALID_REQUEST", "STREAM_OUTPUT_NODE_DENIED", "STREAM_OUTPUT_TARGET_DENIED", "STREAM_OUTPUT_EVENT_CONFLICT", "STREAM_OUTPUT_RECORD_CONFLICT", "STREAM_OUTPUT_CONFLICT", "STREAM_OUTPUT_TARGET_UNAVAILABLE", "STREAM_OUTPUT_SCHEMA_MISMATCH", "STREAM_OUTPUT_UNAVAILABLE":
		return reason
	default:
		return "COLLECTION_DELIVERY_FAILED"
	}
}

func storageJSON(v any) []byte { b, _ := json.Marshal(v); return b }
func (s *Service) ReadCollectionStorage(ctx context.Context, p repo.CollectionStoragePolicy, op string, body json.RawMessage) (json.RawMessage, error) {
	c, err := s.storageConnection()
	if err != nil || c.CenterID != p.CenterID || storageMetadataID(c.NodeID, p.CollectionID) != p.TargetCollectionID {
		return nil, repo.ErrStorageUnavailable
	}
	raw, err := s.callStorageConnection(ctx, c, "storage.target", p.TargetCollectionID, map[string]any{"action": "read", "sourceCollectionId": p.CollectionID, "operation": op, "body": body})
	if err != nil {
		if errors.Is(err, repo.ErrStorageOperation) {
			return nil, err
		}
		return nil, repo.ErrStorageUnavailable
	}
	return raw, nil
}
func (s *Service) collectionStorageWorker(ctx context.Context) *outbox.Worker {
	limits := s.storageBatches()
	store := repo.NewStorageOutboxRepo(ctx)
	// A running Edge can already know this Center's member protocol when
	// its worker starts. Only its frozen Center ID qualifies a queue head.
	if conn, err := s.storageConnection(); err == nil {
		s.mu.Lock()
		peer := s.storagePeers[conn]
		s.mu.Unlock()
		now := time.Now()
		if now.Before(peer.expires) {
			store.PrefetchCollectionPages(conn.CenterID, storageCollectionPrefetch(s.storageSendLimits(conn), s.storagePrefetchWindow(conn)))
		}
	}
	worker := outbox.NewWorker(ctx,
		outbox.WithStore(store),
		outbox.WithBatchSize(max(limits.unnegotiatedSampleSize(), limits.Record, limits.Stream)),
		outbox.WithPollInterval(100*time.Millisecond))
	worker.RegisterBatch(repo.CollectionStorageEvent, s.DeliverCollectionStorageBatch)
	worker.RegisterBatch(repo.ProgramCloudOutputEvent, s.DeliverProgramCloudOutputBatch)
	return worker
}

func (s *Service) storagePrefetchWindow(conn storageConnection) int {
	if conn.CenterTLSFingerprint == "" {
		return storageWindowMax
	}
	return s.storageWindow.Limit(storageSampleWindowKey(conn), time.Now())
}

func storageCollectionPrefetch(limits storageBatchLimits, window int) int {
	// Read one page beyond the current window to measure saturated progress.
	// A cold Center can finish its first probe before fetching a full window's
	// worth of additional data. The lease retains the 16 MiB queue bound.
	pages := min(window+1, storageWindowMax)
	return pages * max(limits.Sample, limits.Record)
}

const (
	collectionStorageBackfillWorkers    = 8
	collectionStorageBackfillWorkersMax = 32
)

func collectionStorageBackfillWorkerCount() int {
	workers := collectionStorageBackfillWorkers
	if raw := strings.TrimSpace(os.Getenv("FLEET_STORAGE_BACKFILL_WORKERS")); raw != "" {
		if value, err := strconv.Atoi(raw); err == nil && value >= 1 && value <= collectionStorageBackfillWorkersMax {
			workers = value
		} else {
			logx.Errorf("FLEET_STORAGE_BACKFILL_WORKERS must be between 1 and %d; using %d", collectionStorageBackfillWorkersMax, workers)
		}
	}
	return workers
}

func (s *Service) StartCollectionStorage() {
	if s == nil {
		return
	}
	s.storageMu.Lock()
	if s.storageClosed || s.storageStarted {
		s.storageMu.Unlock()
		return
	}
	s.storageStarted = true
	ctx, cancel := context.WithCancel(context.Background())
	s.storageCtx = ctx
	s.storageCancel = cancel
	worker := s.collectionStorageWorker(ctx)
	s.storageWorker = worker
	worker.Start(ctx)
	// The expander delivers independent windows concurrently while claim ordering
	// keeps later Samples for the same point behind their predecessors.
	workers := collectionStorageBackfillWorkerCount()
	repo.SetCollectionStorageBatchAdmissionSlots(workers)
	tasks := make([]func(), 0, 1+workers+4)
	tasks = append(tasks,
		func() { s.runCollectionStorageWindowExpander(ctx) },
		func() { s.runFleetSharedWorker(ctx, s.runCollectionStorageRecordBackfill, time.Second) },
		func() { s.runStorageSampleAppendNotifications(ctx) },
		func() { s.runFleetSharedWorker(ctx, s.reconcileStorageSampleRetention, time.Second) },
		func() { s.runCollectionStorageWindowRetention(ctx) },
	)
	for range workers {
		tasks = append(tasks, func() { s.runCollectionStorageBackfill(ctx) })
	}
	s.storageWg.Add(len(tasks))
	s.storageMu.Unlock()

	for _, task := range tasks {
		go func(fn func()) {
			defer s.storageWg.Done()
			fn()
		}(task)
	}
}

func (s *Service) reconcileStorageSampleRetention(ctx context.Context) {
	if _, err := repo.ReconcileCollectionLegacySampleBatchAcks(ctx, 8); err != nil && ctx.Err() == nil {
		storageBackfillLog.Errorf(ctx, "Fleet Sample legacy retention recovery failed: %v", err)
	}
}

func (s *Service) runCollectionStorageWindowRetention(ctx context.Context) {
	var cursor repo.EdgeSampleWindowGCCursor
	s.runFleetSharedWorker(ctx, func(ctx context.Context) {
		before := time.Now().UTC().Add(-collectionStorageRetention)
		next, _, err := repo.RetireGoneEdgeSampleWindows(ctx, before, cursor, repo.EdgeSampleWindowRetentionRecoveryLimit)
		cursor = next
		if err != nil && ctx.Err() == nil {
			storageBackfillLog.Errorf(ctx, "Collection storage window evidence cleanup failed: %v", err)
		}
		if ctx.Err() != nil {
			return
		}
		if _, err := repo.PruneCollectionStorageWindows(ctx, before, 1000); err != nil && ctx.Err() == nil {
			storageBackfillLog.Errorf(ctx, "Collection storage window retention failed: %v", err)
		}
	}, time.Minute)
}

func (s *Service) runCollectionStorageBackfill(ctx context.Context) {
	const (
		backfillIdleWaitMin  = 10 * time.Millisecond
		backfillIdleWaitMax  = time.Second
		backfillErrorWaitMin = 100 * time.Millisecond
		backfillErrorWaitMax = 2 * time.Second
	)
	idleWait := backfillIdleWaitMin
	errorWait := backfillErrorWaitMin
	for ctx.Err() == nil {
		count, err := s.stageCollectionStorageBackfillAppend(ctx)
		if ctx.Err() != nil {
			return
		}
		// A completed page releases all locks and rotates its binding before the
		// next bounded attempt. Keep the idle and failure backoffs independent.
		wait := time.Millisecond
		if errors.Is(err, repo.ErrStorageBackfillBusy) {
			// A metadata mutation is briefly holding the shared gate. Retry at
			// the minimum interval without logging or backing off as idle.
			wait = backfillIdleWaitMin
		} else if err != nil {
			storageBackfillLog.Errorf(ctx, "collection storage backfill failed: %v", err)
			wait = errorWait
			errorWait = min(errorWait*2, backfillErrorWaitMax)
			idleWait = backfillIdleWaitMin
		} else {
			errorWait = backfillErrorWaitMin
			if count == 0 {
				wait = idleWait
				idleWait = min(idleWait*2, backfillIdleWaitMax)
			} else {
				idleWait = backfillIdleWaitMin
			}
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
func (s *Service) DeliverCollectionStorage(ctx context.Context, event repo.OutboxEvent) error {
	bounded, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	ctx = bounded
	var d repo.CollectionStorageDelivery
	if json.Unmarshal(event.Payload, &d) != nil || d.EventID != event.EventID {
		return ErrInvalid
	}
	// 后续事件不越过同一 Collection 已排队的旧事件。
	earlier, err := repo.EarlierCollectionStorageDelivery(ctx, event.AggregateID, event.ID, d.Policy)
	if err != nil {
		return err
	}
	if earlier {
		return errors.New(repo.CollectionStorageWaitingForPriorDelivery)
	}
	c, err := s.deliveryConnection(d.Policy.CenterID, d.Policy.TargetCollectionID, d.Policy.CollectionID)
	if err != nil {
		return errors.New("CENTER_IDENTITY_UNAVAILABLE")
	}
	if event.AggregateType == repo.CollectionStorageDefinitionAggregate {
		var def FleetStorageDefinition
		if d.Kind != "definition" || json.Unmarshal(d.Value, &def) != nil || def.CollectionID != d.Policy.CollectionID || def.Revision < 1 {
			return ErrInvalid
		}
		// The periodic reconciler may already have confirmed a newer definition.
		var confirmed int64
		if err := repo.GetUnsConn(ctx).Model(&repo.StorageCollectionMapping{}).Where("collection_id=? AND center_id=? AND target_collection_id=? AND source_revision>=? AND target_revision>0", def.CollectionID, c.CenterID, d.Policy.TargetCollectionID, def.Revision).Count(&confirmed).Error; err != nil || confirmed > 0 {
			return err
		}
		_, err := s.confirmStorageDefinition(ctx, c, def)
		return err
	}
	if carriesStorageSample(d) {
		return s.DeliverCollectionStorageBatch(ctx, []repo.OutboxEvent{event})[event.EventID]
	}
	raw, err := s.callStorageConnection(ctx, c, "storage.target", d.Policy.TargetCollectionID, map[string]any{"action": "commit", "delivery": d})
	if err != nil {
		return errors.New("CENTER_UNAVAILABLE_OR_REJECTED")
	}
	var receipt struct {
		EventID   string `json:"eventId"`
		Committed bool   `json:"committed"`
	}
	if json.Unmarshal(raw, &receipt) != nil || !receipt.Committed || receipt.EventID != d.EventID {
		return errors.New("CENTER_COMMIT_NOT_CONFIRMED")
	}
	return nil
}

const (
	maxStorageRequestBytes = storageRequestBytes
)

type FleetStorageTargetRequest struct {
	AppendBatch        *storageSampleAppendBatch        `json:"appendBatch,omitempty"`
	BatchIDs           []string                         `json:"batchIds,omitempty"`
	RecordProjection   *storageRecordProjection         `json:"recordProjection,omitempty"`
	ReceiptMode        string                           `json:"receiptMode,omitempty"`
	Deliveries         []repo.CollectionStorageDelivery `json:"deliveries,omitempty"`
	Action             string                           `json:"action"`
	RecordSchema       *unsmeta.Schema                  `json:"recordSchema,omitempty"`
	SampleSchemaMode   string                           `json:"sampleSchemaMode,omitempty"`
	SampleSchema       *unsmeta.Schema                  `json:"sampleSchema,omitempty"`
	SourceCollectionID string                           `json:"sourceCollectionId,omitempty"`
	SourceRevision     int64                            `json:"sourceRevision,omitempty"`
	Operation          string                           `json:"operation,omitempty"`
	Body               json.RawMessage                  `json:"body,omitempty"`
	Delivery           repo.CollectionStorageDelivery   `json:"delivery,omitempty"`
}

func (s *Service) AcceptCollectionStorage(ctx context.Context, claims FleetServiceClaims, req FleetStorageTargetRequest, uns *unsv2.Service) (any, error) {
	if claims.Scope != "storage.target" {
		return nil, ErrUnauthorized
	}
	switch req.Action {
	case "capabilities":
		return storagePeerCapabilities{Limits: s.storageBatches(), SupportedReceiptMode: storageMemberMode}, nil
	case storageSampleAppendAction:
		admission, err := s.acceptStorageSampleAppend(ctx, claims, req.AppendBatch)
		if _, direct := ctx.Value(dataBindingKey{}).(dataBinding); err != nil || !direct {
			return admission, err
		}
		// Wait for the same transaction as HTTPS. A closed socket or a
		// missing receipt never turns admission into a completed batch.
		return s.readStorageSampleAppendAcks(ctx, claims, []string{req.AppendBatch.BatchID})
	case storageSampleAppendAckAction:
		return s.readStorageSampleAppendAcks(ctx, claims, req.BatchIDs)
	}
	// Refuse an obsolete Sample write before any member can be committed.
	if req.Action == "commit" && carriesStorageSample(req.Delivery) {
		return nil, errSampleBatchRequired
	}
	if req.Action == "commitBatch" {
		for _, delivery := range req.Deliveries {
			if carriesStorageSample(delivery) {
				return nil, errSampleBatchRequired
			}
		}
	}
	target := claims.ResourceID
	if err := repo.RequireLocalCollectionStorage(ctx, target); err != nil {
		return nil, err
	}
	row, err := repo.NewUnsMetaRepo(ctx).Get(ctx, target, false, "collection")
	if err != nil || row.MountID != nil {
		return nil, ErrInvalid
	}
	var doc unsmeta.Document
	_ = json.Unmarshal(row.Data, &doc)
	if req.Action == "validate" {
		if req.SourceCollectionID != "" || req.SourceRevision != 0 {
			if !unsmeta.ValidID(req.SourceCollectionID) || req.SourceRevision <= 0 {
				return nil, ErrInvalid
			}
			var linked repo.StorageInboundCollection
			err := repo.GetUnsConn(ctx).WithContext(ctx).
				Where("node_id=? AND collection_id=? AND target_collection_id=?", claims.Subject, req.SourceCollectionID, target).
				Take(&linked).Error
			if errors.Is(err, gorm.ErrRecordNotFound) || err == nil &&
				(linked.SourceRevision != req.SourceRevision || linked.TargetRevision != row.Revision) {
				return nil, &unsv2.Fault{Code: "COLLECTION_MAPPING_STALE", Message: "The authenticated Collection binding changed"}
			}
			if err != nil {
				return nil, err
			}
		}
		if req.SampleSchemaMode != doc.SampleSchemaMode || !unsmeta.StorageSchemaCompatible(req.RecordSchema, doc.RecordSchema) || !unsmeta.StorageSchemaCompatible(req.SampleSchema, doc.SampleSchema) {
			return nil, &unsv2.Fault{Code: "SCHEMA_MISMATCH", Message: "Target Collection fields are incompatible"}
		}
		return map[string]any{"compatible": true, "targetRevision": row.Revision}, nil
	}
	if req.Action == "read" {
		if !unsmeta.ValidID(req.SourceCollectionID) {
			return nil, ErrUnauthorized
		}
		var result any
		err := repo.GetUnsConn(ctx).Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec("SELECT pg_advisory_xact_lock_shared(814206108)").Error; err != nil {
				return err
			}
			var origin repo.StorageInboundCollection
			err := tx.Clauses(clause.Locking{Strength: "SHARE"}).
				Where("node_id=? AND collection_id=? AND target_collection_id=?", claims.Subject, req.SourceCollectionID, target).
				Take(&origin).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrUnauthorized
			}
			if err != nil {
				return err
			}
			result, err = uns.CollectionStorageRead(repo.WithUnsTransaction(ctx, tx), target, req.Operation, req.Body)
			return err
		})
		return result, err
	}
	if req.Action == storageRecordProjectionAction {
		return s.acceptStorageRecordProjection(ctx, claims, req.RecordProjection)
	}
	if req.Action == "commitBatch" {
		switch req.ReceiptMode {
		case storageMemberMode:
			return s.acceptCollectionStorageMembers(ctx, claims, req.Deliveries)
		case "":
			result, err := s.acceptCollectionStorageBatch(ctx, claims, req.Deliveries)
			if reply, ok := result.(map[string]any); ok {
				reply["supportedReceiptMode"] = storageMemberMode
			}
			return result, err
		default:
			return nil, ErrInvalid
		}
	}
	d := req.Delivery
	identity, err := s.fleetIdentity()
	if err != nil {
		return nil, err
	}
	if req.Action != "commit" || !validStorageDelivery(d, target, identity.InstallationID) {
		return nil, ErrInvalid
	}
	var value unsmeta.IngestValue
	if unsv2.Decode(d.Value, &value) != nil {
		return nil, ErrInvalid
	}
	if !unsmeta.ValidID(value.RecordID) || d.Kind != "create" && d.Kind != "upsert" || value.Sample != nil {
		return nil, ErrInvalid
	}
	hash := storageDeliveryHash(d)
	key := claims.Subject + "/" + d.EventID
	err = repo.MetadataEventTransaction(ctx, repo.GetUnsConn(ctx), func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT pg_advisory_xact_lock_shared(814206108)").Error; err != nil {
			return err
		}
		if err := repo.RequireLocalCollectionStorage(tx, target); err != nil {
			return err
		}
		if err := repo.LockUnsRecords(tx, repo.UnsRecordLock{CollectionID: target, RecordID: value.RecordID}); err != nil {
			return err
		}
		var prior struct{ PayloadHash string }
		e := tx.Table("uns_collection_storage_receipt").Where("event_id=?", key).Take(&prior).Error
		if e == nil {
			if prior.PayloadHash != hash {
				return repo.ErrConflict
			}
			return nil
		}
		if !errors.Is(e, gorm.ErrRecordNotFound) {
			return e
		}
		// Definition synchronization holds the exclusive form of this advisory
		// lock. Check the current binding inside the commit transaction, and lock
		// its row so concurrent removal cannot authorize a new Sample. A previous
		// receipt was handled above, allowing lost-ACK replay without a new write.
		// Do not compare source revisions: already queued events keep their frozen
		// destination when a compatible definition revision is synchronized.
		var origin repo.StorageInboundCollection
		e = tx.Clauses(clause.Locking{Strength: "SHARE"}).
			Where("node_id=? AND collection_id=? AND target_collection_id=?", claims.Subject, d.Policy.CollectionID, target).
			Take(&origin).Error
		if errors.Is(e, gorm.ErrRecordNotFound) {
			return ErrUnauthorized
		}
		if e != nil {
			return e
		}
		tctx := repo.WithCollectionReplicaWriter(repo.WithUnsTransaction(ctx, tx), origin)
		service := unsmeta.New()
		revision := int64(0)
		var old repo.UnsRecord
		e = tx.Where("collection_id=? AND id=?", target, value.RecordID).Take(&old).Error
		if e != nil && !errors.Is(e, gorm.ErrRecordNotFound) {
			return e
		}
		if e == nil {
			if d.Kind == "create" {
				return repo.ErrConflict
			}
			revision = old.Revision
		}
		if _, e := service.SaveRecord(tctx, target, value.RecordID, revision, value.Record); e != nil {
			return e
		}
		receipt := map[string]any{"event_id": key, "payload_hash": hash, "committed_at": time.Now().UnixMilli()}
		return tx.Table("uns_collection_storage_receipt").Create(receipt).Error
	})
	receipt := map[string]any{"eventId": d.EventID, "committed": err == nil}
	return receipt, err
}

func validStorageDelivery(d repo.CollectionStorageDelivery, target, center string) bool {
	return unsmeta.ValidID(d.EventID) && unsmeta.ValidID(d.Policy.CollectionID) && d.Policy.Revision >= 1 &&
		(d.Policy.Mode == "center" || d.Policy.Mode == "both") && d.Policy.TargetCollectionID == target &&
		d.Policy.CenterID == center && len(d.Value) <= repo.MaxCollectionStorageValueBytes
}

func storageDeliveryHash(d repo.CollectionStorageDelivery) string {
	sum := sha256.Sum256(storageJSON(d))
	return hex.EncodeToString(sum[:])
}

// Consecutive events for a Collection retain their original destination and order.
// Each receipt confirms a center transaction; a lost response is safely replayed.
func (s *Service) DeliverCollectionStorageBatch(ctx context.Context, events []repo.OutboxEvent) map[string]error {
	results := make(map[string]error, len(events))
	if len(events) == 0 {
		return results
	}
	singleTarget := true
	for i := range events {
		// Evidence belongs to this attempt, never to a previously leased copy.
		events[i].RetentionSampleConfirmed = false
		results[events[i].EventID] = outbox.ErrYieldStorageBatch
		singleTarget = singleTarget && events[i].AggregateID == events[0].AggregateID
	}
	// The persisted FIFO leases one aggregate. Process its original slice so
	// the worker can use each proof without copying the entire lease twice.
	if singleTarget {
		s.deliverStorageGroup(ctx, events, results)
		return results
	}
	groups := map[string][]int{}
	order := []string{}
	for i, e := range events {
		if _, ok := groups[e.AggregateID]; !ok {
			order = append(order, e.AggregateID)
		}
		groups[e.AggregateID] = append(groups[e.AggregateID], i)
	}
	for _, cid := range order {
		indices := groups[cid]
		group := make([]repo.OutboxEvent, len(indices))
		for i, index := range indices {
			group[i] = events[index]
		}
		s.deliverStorageGroup(ctx, group, results)
		for i, index := range indices {
			events[index].RetentionSampleConfirmed = group[i].RetentionSampleConfirmed
		}
	}
	return results
}

func (s *Service) deliverStorageGroup(ctx context.Context, group []repo.OutboxEvent, results map[string]error) {
	var first repo.CollectionStorageDelivery
	if json.Unmarshal(group[0].Payload, &first) != nil {
		results[group[0].EventID] = ErrInvalid
		return
	}
	// A definition is acknowledged individually before any later Record can
	// leave the FIFO. A failed or interrupted attempt remains safe to replay.
	for i, event := range group {
		if event.AggregateType == repo.CollectionStorageDefinitionAggregate {
			if i == 0 {
				results[event.EventID] = s.DeliverCollectionStorage(ctx, event)
				return
			}
			group = group[:i]
			break
		}
	}
	conn, connectionErr := s.deliveryConnection(first.Policy.CenterID, first.Policy.TargetCollectionID, first.Policy.CollectionID)
	if connectionErr != nil {
		results[group[0].EventID] = connectionErr
		return
	}
	s.deliverSeparatedCollectionStorage(ctx, conn, group, first.Policy, results)
}

func recordStorageBatchResults(results map[string]error, events []repo.OutboxEvent, confirmed map[string]bool, submitErr error) {
	failed := false
	for _, event := range events {
		if confirmed[event.EventID] {
			results[event.EventID] = nil
			continue
		}
		switch {
		case failed:
			// The head's retry fences the suffix, including after a lost reply.
			results[event.EventID] = outbox.ErrYieldStorageBatch
		case errors.Is(submitErr, errStorageBatchReceipt):
			results[event.EventID] = errStorageBatchReceipt
		default:
			results[event.EventID] = errors.New(storageCommitUnconfirmed)
		}
		failed = true
	}
}

func nextStorageBatch(events []repo.OutboxEvent, centerID string, limits storageBatchLimits) []repo.CollectionStorageDelivery {
	return buildStorageBatch(events, centerID, limits, false)
}

// Build a Record page bounded by the frozen destination and the encoded wire size.
// Record events with attached Samples are split before the page is submitted.
func buildStorageBatch(events []repo.OutboxEvent, centerID string, limits storageBatchLimits, memberMode bool) []repo.CollectionStorageDelivery {
	limit := limits.Record
	var batch []repo.CollectionStorageDelivery
	var size int
	for _, event := range events {
		var d repo.CollectionStorageDelivery
		if len(batch) >= limit || json.Unmarshal(event.Payload, &d) != nil || d.EventID != event.EventID || d.Policy.CenterID != centerID || d.Kind != "create" && d.Kind != "upsert" {
			break
		}
		if len(batch) == 0 {
			size = storageRequestSize(d.Policy.TargetCollectionID, "commitBatch")
			if memberMode {
				size += storageMemberModeBytes
			}
			if event.LastError == storageCommitUnconfirmed {
				limit = 1
			}
			batch = make([]repo.CollectionStorageDelivery, 0, min(len(events), limit))
		} else {
			if d.Policy != batch[0].Policy {
				break
			}
			size++ // JSON array comma
		}
		size += len(storageJSON(d))
		if size > limits.MaxRequestBytes {
			break
		}
		batch = append(batch, d)
	}
	return batch
}

var errStorageBatchReceipt = errors.New("CENTER_INVALID_BATCH_RECEIPTS")

// Only a contiguous submitted prefix can have committed. Do not acknowledge
// unknown, duplicated, missing, or out-of-sequence success receipts.
func parseStorageBatchReceipts(batch []repo.CollectionStorageDelivery, raw []byte) (map[string]bool, error) {
	ids := make([]string, len(batch))
	for i, d := range batch {
		ids[i] = d.EventID
	}
	return parseStorageDeliveryReceipts(ids, raw)
}

// Both delivery lanes validate exact event membership and the committed prefix.
// Replication retains its per-event receipts; Stream output additionally requires
// every event in its atomic batch to have a committed receipt.
func parseStorageDeliveryReceipts(ids []string, raw []byte) (map[string]bool, error) {
	var response struct {
		Receipts []struct {
			EventID   string `json:"eventId"`
			Committed *bool  `json:"committed"`
		} `json:"receipts"`
	}
	if err := json.Unmarshal(raw, &response); err != nil || response.Receipts == nil {
		return nil, errStorageBatchReceipt
	}
	members := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		members[id] = struct{}{}
	}
	confirmed := make(map[string]bool, len(response.Receipts))
	for _, receipt := range response.Receipts {
		_, exists := members[receipt.EventID]
		_, repeated := confirmed[receipt.EventID]
		if !exists || repeated || receipt.Committed == nil {
			return nil, errStorageBatchReceipt
		}
		confirmed[receipt.EventID] = *receipt.Committed
	}
	blocked := false
	for _, id := range ids {
		if !confirmed[id] {
			blocked = true
		} else if blocked {
			return nil, errStorageBatchReceipt
		}
	}
	return confirmed, nil
}

// Shared bounded transport for replication and direct Stream batches. The same
// outbox worker owns durable retry/lease state for both event types.
func (s *Service) submitStorageDeliveries(ctx context.Context, conn storageConnection, target, consumer, action string, deliveries any, ids []string) (map[string]bool, error) {
	payload := storageTargetPayload(action, deliveries)
	bounded, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	raw, err := s.callStorageConsumer(bounded, conn, "storage.target", target, consumer, payload)
	if err != nil {
		s.resetStoragePeerLimits(conn, err)
		return nil, err
	}
	receipts, err := parseStorageDeliveryReceipts(ids, raw)
	if err == nil {
		s.observeStoragePeerLimits(conn, raw)
	}
	return receipts, err
}

func (s *Service) submitCollectionStorageBatch(ctx context.Context, conn storageConnection, batch []repo.CollectionStorageDelivery) (map[string]bool, error) {
	bounded, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	raw, err := s.callStorageConsumer(bounded, conn, "storage.target", batch[0].Policy.TargetCollectionID, "", storageTargetPayload("commitBatch", batch))
	if err != nil {
		s.resetStoragePeerLimits(conn, err)
		return nil, err
	}
	confirmed, err := parseStorageBatchReceipts(batch, raw)
	if err == nil {
		s.observeStoragePeerLimits(conn, raw)
	}
	return confirmed, err
}

const (
	collectionStorageWindowBatchSize = 2
	collectionStorageWindowLock      = 2 * time.Minute
	collectionStorageSlowClaim       = 200 * time.Millisecond
	collectionStorageClaimCooldown   = 30 * time.Second
	// Completed intents stay long enough to absorb a replay, then are pruned.
	collectionStorageRetention = 24 * time.Hour
)

type storageWindowClaimPrefetch struct {
	key       string
	slowUntil time.Time
	minEvents int64
}

func (p *storageWindowClaimPrefetch) limit(key string, now time.Time, slots, sampleLimit int) int {
	if p.key != key {
		*p = storageWindowClaimPrefetch{key: key}
	}
	// Until we have seen a mergeable backlog, lease just the available
	// slots. Looking for more independent points can scan the entire queue.
	if sampleLimit <= 0 || p.minEvents <= 0 || now.Before(p.slowUntil) {
		return slots
	}
	perSlot := max(1, min(int64(sampleLimit)/p.minEvents, repo.MaxCollectionStorageWindowMerge))
	return slots * int(perSlot)
}

func (p *storageWindowClaimPrefetch) observe(now time.Time, elapsed time.Duration, slots, fetchedLimit int, windows []repo.CollectionStorageWindow) {
	if fetchedLimit > slots && elapsed >= collectionStorageSlowClaim {
		p.slowUntil = now.Add(collectionStorageClaimCooldown)
	}
	// These are queue accounting hints. The planner still validates the
	// actual identities, batch size and byte budget before merging.
	p.minEvents = 0
	for _, w := range windows {
		if w.Attempts == 0 && w.QueuedEvents > 0 && (p.minEvents == 0 || w.QueuedEvents < p.minEvents) {
			p.minEvents = w.QueuedEvents
		}
	}
}

func (s *Service) runCollectionStorageWindowExpander(ctx context.Context) {
	worker := fmt.Sprintf("window-expander-%d", os.Getpid())
	interval := 50 * time.Millisecond
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	waitInterval := func() bool {
		if ctx.Err() != nil {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
			return ctx.Err() == nil
		}
	}
	var loaded storageWindowSample
	var loadedKey string
	var loadedPages int
	var loadedDelay time.Duration
	var prefetch storageWindowClaimPrefetch
	for {
		if ctx.Err() != nil {
			return
		}
		claimLimit, appendCenter, windowKey, mergeLimits := s.collectionStorageWindowClaimLimit()
		started := time.Now()
		fetchLimit := prefetch.limit(windowKey, started, claimLimit, mergeLimits.Sample)
		windows, err := repo.ClaimCollectionStorageAppendWindows(ctx, worker, fetchLimit, collectionStorageWindowLock.Milliseconds(), appendCenter)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			logx.WithContext(ctx).Errorf("collection storage window claim failed: %v", err)
			if !waitInterval() {
				return
			}
			continue
		}
		prefetch.observe(time.Now(), time.Since(started), claimLimit, fetchLimit, windows)
		if len(windows) == 0 {
			loaded, loadedPages, loadedDelay = storageWindowSample{}, 0, 0
			if !waitInterval() {
				return
			}
			continue
		}
		work := planCollectionStorageWindows(ctx, windows, claimLimit, mergeLimits.Sample, mergeLimits.MaxRequestBytes)
		// Legacy intents retain Collection order; Sample windows for independent
		// points can progress concurrently even while another point retries.
		type outcome struct {
			measure storageAppendWindowMeasure
			err     error
		}
		outcomes := make(chan outcome, len(work))
		for _, group := range work {
			go func(group collectionStorageWindowWork) {
				result := outcome{measure: storageAppendWindowMeasure{centerID: appendCenter}}
				workCtx := context.WithValue(ctx, storageAppendWindowMeasureKey{}, &result.measure)
				result.err = s.deliverCollectionStorageWindowWork(workCtx, group)
				outcomes <- result
			}(group)
		}
		failed := false
		var total storageAppendWindowMeasure
		for range work {
			result := <-outcomes
			failed = failed || result.err != nil
			total.items += result.measure.items
			total.bytes += result.measure.bytes
			total.pages += result.measure.pages
			total.receiptDelay += result.measure.receiptDelay
			if signal := storageDeliveryCongestion(ctx, result.err); signal != 0 {
				s.storageWindow.Observe(windowKey, storageWindowSample{At: time.Now(), Congestion: signal})
			}
		}
		if !failed && total.pages != 0 && windowKey != "" && len(work) == claimLimit {
			now := time.Now()
			// Small input windows can finish below the control loop's timing
			// floor. Combine consecutive loaded waves at the same limit.
			if loaded.Window != claimLimit || loadedKey != windowKey {
				loaded = storageWindowSample{StartedAt: started, Window: claimLimit, Saturated: true, Backlogged: true}
				loadedKey, loadedPages, loadedDelay = windowKey, 0, 0
			}
			loaded.LoadedFor += now.Sub(started)
			loaded.AckedItems += total.items
			loaded.AckedBytes += total.bytes
			loadedPages += total.pages
			loadedDelay += total.receiptDelay
			if loaded.LoadedFor >= storageWindowMinLoaded {
				loaded.At = now
				loaded.MeanReceiptDelay = loadedDelay / time.Duration(loadedPages)
				s.storageWindow.Observe(windowKey, loaded)
				loaded, loadedPages, loadedDelay = storageWindowSample{}, 0, 0
			}
		} else {
			loaded, loadedPages, loadedDelay = storageWindowSample{}, 0, 0
		}
		if failed {
			if !waitInterval() {
				return
			}
		}
	}
}

func (s *Service) collectionStorageWindowClaimLimit() (int, string, string, storageBatchLimits) {
	conn, err := s.storageConnection()
	if err != nil {
		return collectionStorageWindowBatchSize, "", "", storageBatchLimits{}
	}
	now := time.Now()
	key := storageSampleWindowKey(conn)
	return s.storageWindow.Limit(key, now), conn.CenterID, key, s.storageSampleSendLimits(conn)
}

func (s *Service) expandCollectionStorageWindow(ctx context.Context, window repo.CollectionStorageWindow) error {
	var intent unsmeta.CollectionStorageWindow
	err := json.Unmarshal(window.Payload, &intent)
	if err == nil {
		err = s.appendCollectionStorageWindow(ctx, window, intent, false)
	}
	return retryCollectionStorageWindow(ctx, window, err)
}

func retryCollectionStorageWindow(ctx context.Context, window repo.CollectionStorageWindow, err error) error {
	if err == nil {
		return nil
	}
	attempts := window.Attempts + 1
	next := outbox.NextRetryTime(attempts, time.Now().UTC())
	if retryErr := repo.RetryCollectionStorageWindow(ctx, window, attempts, next, err.Error()); retryErr != nil {
		logx.WithContext(ctx).Errorf("collection storage window retry update failed window=%s err=%v", window.WindowID, retryErr)
	}
	logx.WithContext(ctx).Errorf("collection storage window expansion failed window=%s attempts=%d err=%v", window.WindowID, attempts, err)
	return err
}
