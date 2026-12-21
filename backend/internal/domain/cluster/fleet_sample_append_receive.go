package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"backend/internal/domain/unsmeta"
	"backend/internal/domain/unsv2"
	"backend/internal/repo"
	"backend/internal/streamexec"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/zeromicro/go-zero/core/logx"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const storageSampleAppendTimeout = 60 * time.Second

var storageSampleAppendSlots = make(chan struct{}, storageWindowMax)

type storageSampleAppendFlight struct {
	hash string
	done chan struct{}
}

var storageSampleAppendPending = struct {
	sync.Mutex
	flights map[string]storageSampleAppendFlight
}{flights: make(map[string]storageSampleAppendFlight)}

type storageSampleAppendReceipt struct {
	NodeID              string
	TargetCollectionID  string
	SourceCollectionID  string
	BatchID             string
	PayloadHash         string
	ItemCount           int
	Failures            json.RawMessage
	Notifications       json.RawMessage
	NotificationVersion string `gorm:"column:notification_version;->"`
}

func (storageSampleAppendReceipt) TableName() string {
	return "public.uns_collection_sample_batch_receipt"
}

type storageSampleAppendPoint struct {
	index  int
	row    storageSampleAppendRow
	sample repo.UnsSample
}

func validStorageSampleBatchID(id string) bool {
	return id != "" && len(id) <= 128 && utf8.ValidString(id) && strings.TrimSpace(id) == id
}
func sampleAppendReceipt(db *gorm.DB, claims FleetServiceClaims, id string) *gorm.DB {
	return db.Where("node_id=? AND target_collection_id=? AND batch_id=?", claims.Subject, claims.ResourceID, id)
}

// Admission is deliberately not an acknowledgement. Edge keeps its immutable
// batch until the independently queried, committed receipt covers that payload.
func (s *Service) acceptStorageSampleAppend(ctx context.Context, claims FleetServiceClaims, batch *storageSampleAppendBatch) (any, error) {
	if claims.Scope != "storage.target" {
		return nil, ErrUnauthorized
	}
	if batch == nil || !validStorageSampleBatchID(batch.BatchID) || !unsmeta.ValidID(batch.SourceCollectionID) ||
		len(batch.Samples) > s.storageBatches().MaxRequestBytes || storageSampleAppendHash(batch.Samples) != batch.Hash {
		return nil, ErrInvalid
	}
	var raw []json.RawMessage
	if json.Unmarshal(batch.Samples, &raw) != nil || len(raw) == 0 || len(raw) > s.storageBatches().Sample {
		return nil, ErrInvalid
	}
	db := repo.GetUnsConn(ctx)
	if _, inside := db.Statement.ConnPool.(gorm.TxCommitter); inside {
		return nil, ErrInvalid // an HTTP admission cannot retain a caller-owned transaction
	}
	var admission struct {
		BatchID, PayloadHash, SourceCollectionID string
		Bound                                    bool
	}
	err := db.WithContext(ctx).Raw(`SELECT r.batch_id,r.payload_hash,r.source_collection_id,
 EXISTS(SELECT 1 FROM public.uns_storage_inbound_collection i
 WHERE i.node_id=? AND i.collection_id=? AND i.target_collection_id=?) AS bound
 FROM (SELECT 1) one LEFT JOIN public.uns_collection_sample_batch_receipt r
 ON r.node_id=? AND r.target_collection_id=? AND r.batch_id=?`, claims.Subject, batch.SourceCollectionID, claims.ResourceID, claims.Subject, claims.ResourceID, batch.BatchID).Scan(&admission).Error
	if err != nil {
		return nil, err
	}
	if admission.BatchID != "" {
		if admission.PayloadHash != batch.Hash || admission.SourceCollectionID != batch.SourceCollectionID {
			return nil, repo.ErrConflict
		}
		return storageSampleAppendAdmission{Accepted: true}, nil
	}
	if !admission.Bound {
		return nil, ErrUnauthorized
	}
	key := claims.Subject + "\x00" + claims.ResourceID + "\x00" + batch.BatchID
	storageSampleAppendPending.Lock()
	if flight, ok := storageSampleAppendPending.flights[key]; ok {
		storageSampleAppendPending.Unlock()
		if flight.hash != batch.SourceCollectionID+"\x00"+batch.Hash {
			return nil, repo.ErrConflict
		}
		return storageSampleAppendAdmission{Accepted: true}, nil
	}
	select {
	case storageSampleAppendSlots <- struct{}{}:
	default:
		storageSampleAppendPending.Unlock()
		return nil, &unsv2.Fault{Code: "FLEET_STORAGE_BUSY", Message: "Sample append capacity is busy"}
	}
	flight := storageSampleAppendFlight{hash: batch.SourceCollectionID + "\x00" + batch.Hash, done: make(chan struct{})}
	storageSampleAppendPending.flights[key] = flight
	storageSampleAppendPending.Unlock()
	frozen := *batch
	frozen.items = raw
	// Capture only the selected database, not the HTTP deadline or an outer
	// request transaction. A hard process loss leaves no receipt and Edge retries.
	background := context.Background()
	selected := db.Session(&gorm.Session{NewDB: true}).WithContext(background)
	workerCtx := repo.WithUnsTransaction(background, selected)
	go func() {
		defer func() {
			<-storageSampleAppendSlots
			storageSampleAppendPending.Lock()
			delete(storageSampleAppendPending.flights, key)
			close(flight.done)
			storageSampleAppendPending.Unlock()
			if recover() != nil {
				logx.Error("Fleet Sample append interrupted; original batch remains retryable")
			}
		}()
		bounded, cancel := context.WithTimeout(workerCtx, storageSampleAppendTimeout)
		defer cancel()
		if err := s.commitStorageSampleAppend(bounded, claims, &frozen); err != nil {
			logx.WithContext(bounded).Errorf("Fleet Sample append failed; original batch remains retryable batch=%s", frozen.BatchID)
		} else {
			select {
			case storageSampleAppendNotificationWake <- struct{}{}:
			default:
			}
		}
	}()
	return storageSampleAppendAdmission{Accepted: true}, nil
}

func (s *Service) readStorageSampleAppendAcks(ctx context.Context, claims FleetServiceClaims, ids []string) (any, error) {
	if claims.Scope != "storage.target" {
		return nil, ErrUnauthorized
	}
	if len(ids) == 0 || len(ids) > storageWindowMax {
		return nil, ErrInvalid
	}
	for _, id := range ids {
		if !validStorageSampleBatchID(id) {
			return nil, ErrInvalid
		}
	}
	// The receipt is the only acknowledgement. This bounded process-local wake
	// merely avoids repeatedly polling SQL/TLS while that same write is active.
	storageSampleAppendPending.Lock()
	var pending []<-chan struct{}
	for _, id := range ids {
		key := claims.Subject + "\x00" + claims.ResourceID + "\x00" + id
		if flight, ok := storageSampleAppendPending.flights[key]; ok {
			pending = append(pending, flight.done)
		}
	}
	storageSampleAppendPending.Unlock()
	if len(pending) > 0 {
		wait := 150 * time.Millisecond
		if _, direct := ctx.Value(dataBindingKey{}).(dataBinding); direct {
			wait = storageSampleAppendTimeout // the socket call has a shorter deadline
		}
		timer := time.NewTimer(wait)
		defer timer.Stop()
	waiting:
		for _, done := range pending {
			select {
			case <-done:
			case <-timer.C:
				break waiting
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}
	response := storageSampleAppendAcks{Acks: make([]storageSampleAppendAck, 0, len(ids))}
	var receipts []storageSampleAppendReceipt
	err := repo.GetUnsConn(ctx).WithContext(ctx).Select("batch_id,payload_hash,item_count,failures").Where("node_id=? AND target_collection_id=? AND batch_id IN ?", claims.Subject, claims.ResourceID, ids).Find(&receipts).Error
	if err != nil {
		return nil, err
	}
	for _, receipt := range receipts {
		ack := storageSampleAppendAck{BatchID: receipt.BatchID, Hash: receipt.PayloadHash, Count: receipt.ItemCount}
		if json.Unmarshal(receipt.Failures, &ack.Failures) != nil {
			return nil, repo.ErrConflict
		}
		response.Acks = append(response.Acks, ack)
	}
	return response, nil
}

func (s *Service) commitStorageSampleAppend(ctx context.Context, claims FleetServiceClaims, batch *storageSampleAppendBatch) error {
	raw := batch.items
	if raw == nil {
		if err := json.Unmarshal(batch.Samples, &raw); err != nil {
			return err
		}
	}
	failures := make([]storageSampleAppendFailure, 0)
	points := make([]storageSampleAppendPoint, 0, len(raw))
	now := time.Now().UTC()
	for i, item := range raw {
		var row storageSampleAppendRow
		if json.Unmarshal(item, &row) != nil || !unsmeta.ValidID(row.RecordID) || row.Time <= 0 || row.Time > 253402300799999 ||
			len(row.Quality) > 64 || !utf8.ValidString(row.Quality) || len(row.Sample) > repo.MaxCollectionStorageValueBytes ||
			len(row.Sample) == 0 || row.Sample[0] != '{' ||
			(row.LegacyEventID == "") != (row.LegacyHash == "") ||
			(row.LegacyEventID != "" && (!unsmeta.ValidID(row.LegacyEventID) || len(row.LegacyHash) != 64 || strings.Trim(row.LegacyHash, "0123456789abcdef") != "")) {
			failures = append(failures, storageSampleAppendFailure{Index: i, Code: "INVALID_REQUEST"})
			continue
		}
		points = append(points, storageSampleAppendPoint{index: i, row: row, sample: repo.UnsSample{
			CollectionID: claims.ResourceID, RecordID: row.RecordID, Time: time.UnixMilli(row.Time).UTC(), ReceivedAt: now, Data: row.Sample, Quality: row.Quality,
		}})
	}
	return repo.NewUnsMetaRepo(ctx).SampleWriteTransaction(ctx, func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?,814206120))", claims.Subject+"/"+claims.ResourceID+"/"+batch.BatchID).Error; err != nil {
			return err
		}
		var previous storageSampleAppendReceipt
		err := sampleAppendReceipt(tx, claims, batch.BatchID).Select("payload_hash,source_collection_id").Take(&previous).Error
		if err == nil {
			if previous.PayloadHash != batch.Hash || previous.SourceCollectionID != batch.SourceCollectionID {
				return repo.ErrConflict
			}
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		var scope bool
		if err := tx.Raw("SELECT public.begin_fleet_replica_sample_insert(?,?)", claims.ResourceID, claims.Subject).Scan(&scope).Error; err != nil {
			return err
		}
		if !scope {
			return &unsv2.Fault{Code: "FLEET_SAMPLE_APPEND_UNSUPPORTED", Message: "The Collection cannot use scoped Sample append"}
		}
		var binding repo.StorageInboundCollection
		if err := tx.Clauses(clause.Locking{Strength: "SHARE"}).Where("node_id=? AND collection_id=? AND target_collection_id=?", claims.Subject, batch.SourceCollectionID, claims.ResourceID).Take(&binding).Error; err != nil {
			return err
		}
		points, err = filterStorageSampleAppendTombstones(tx, claims.ResourceID, points, &failures)
		if err != nil {
			return err
		}
		times := make([]time.Time, 0, len(points))
		legacy := make([]string, 0)
		for _, point := range points {
			times = append(times, point.sample.Time)
			if point.row.LegacyEventID != "" {
				legacy = append(legacy, claims.Subject+"/"+point.row.LegacyEventID,
					repo.FleetBatchSampleReceiptID(claims.Subject, point.row.LegacyEventID))
			}
		}
		if err := repo.PrepareFleetSampleWrites(tx, times...); err != nil {
			return err
		}
		known := map[string]string{}
		if len(legacy) > 0 {
			var rows []struct {
				EventID     string
				PayloadHash string
			}
			if err := tx.Table("public.uns_collection_storage_receipt").Select("event_id,payload_hash").Where("event_id IN ?", legacy).Scan(&rows).Error; err != nil {
				return err
			}
			for _, row := range rows {
				known[row.EventID] = row.PayloadHash
			}
		}
		pending := make([]storageSampleAppendPoint, 0, len(points))
		priors := make([]storageSampleAppendPoint, 0)
		seen := make(map[string]bool, len(legacy))
		for _, point := range points {
			if point.row.LegacyEventID != "" {
				id := point.row.LegacyEventID
				if seen[id] {
					failures = append(failures, storageSampleAppendFailure{Index: point.index, Code: "CONFLICT"})
					continue
				}
				seen[id] = true
				old, oldOK := known[claims.Subject+"/"+id]
				proof, proofOK := known[repo.FleetBatchSampleReceiptID(claims.Subject, id)]
				if oldOK && old != point.row.LegacyHash || proofOK && proof != point.row.LegacyHash {
					failures = append(failures, storageSampleAppendFailure{Index: point.index, Code: "CONFLICT"})
					continue
				}
				if oldOK || proofOK {
					priors = append(priors, point)
					continue
				}
			}
			pending = append(pending, point)
		}
		attempts := 0
		classified := false
		fresh, err := insertStorageSampleAppendPoints(tx, pending, &failures, &attempts, 2*len(pending)+2, &classified)
		if err != nil {
			return err
		}
		if len(priors) > 0 {
			if err := verifyStorageSampleAppendPoints(tx, claims.ResourceID, priors, &failures); err != nil {
				return err
			}
		}
		sort.Slice(failures, func(i, j int) bool { return failures[i].Index < failures[j].Index })
		failed := make(map[int]bool, len(failures))
		for _, failure := range failures {
			failed[failure.Index] = true
		}
		proofs := make([]repo.FleetSampleReceipt, 0)
		for _, point := range points {
			if point.row.LegacyEventID == "" || failed[point.index] {
				continue
			}
			id := repo.FleetBatchSampleReceiptID(claims.Subject, point.row.LegacyEventID)
			if _, exists := known[id]; exists {
				continue
			}
			collectionID, recordID, sampleTime := claims.ResourceID, point.row.RecordID, point.sample.Time
			proofs = append(proofs, repo.FleetSampleReceipt{EventID: id, PayloadHash: point.row.LegacyHash,
				CommittedAt: now.UnixMilli(), SampleCollectionID: &collectionID, SampleRecordID: &recordID, SampleTime: &sampleTime})
		}
		if err := repo.InsertFleetSampleReceipts(tx, proofs); err != nil {
			return err
		}
		failureJSON, _ := json.Marshal(failures)
		var notificationJSON any
		if len(fresh) > 0 {
			topics, err := repo.ReplicaSampleNotificationTopics(tx, claims.ResourceID)
			if err != nil {
				return err
			}
			var encoded []byte
			if len(legacy) > 0 {
				// Transition payloads contain per-event hashes which are not part
				// of a notification. Do not retain those high-entropy copies.
				notifications := make([]repo.ReplicaSampleNotification, 0, len(fresh))
				for _, point := range fresh {
					if !failed[point.index] {
						notifications = append(notifications, repo.ReplicaSampleNotification{RecordID: point.row.RecordID, Time: point.row.Time, Quality: point.row.Quality, Sample: point.row.Sample, ReceivedAt: now.UnixMilli()})
					}
				}
				encoded, err = json.Marshal(repo.ReplicaSampleNotificationIntent{Topics: topics, Samples: notifications})
			} else {
				body := batch.Samples
				if len(fresh) != len(raw) || len(failures) > 0 || len(body) == 0 {
					notifications := make([]json.RawMessage, 0, len(fresh))
					for _, point := range fresh {
						if !failed[point.index] {
							notifications = append(notifications, raw[point.index])
						}
					}
					body, err = json.Marshal(notifications)
					if err != nil {
						return err
					}
				}
				encoded, err = repo.EncodeReplicaSampleNotificationIntent(topics, now.UnixMilli(), body)
			}
			if err != nil {
				return err
			}
			notificationJSON = string(encoded)
		}
		return tx.Exec("INSERT INTO public.uns_collection_sample_batch_receipt(node_id,target_collection_id,source_collection_id,batch_id,payload_hash,item_count,failures,notifications) VALUES(?,?,?,?,?,?,?::jsonb,?::jsonb)",
			claims.Subject, claims.ResourceID, batch.SourceCollectionID, batch.BatchID, batch.Hash, len(raw), string(failureJSON), notificationJSON).Error
	})
}

func filterStorageSampleAppendTombstones(tx *gorm.DB, target string, points []storageSampleAppendPoint, failures *[]storageSampleAppendFailure) ([]storageSampleAppendPoint, error) {
	if len(points) == 0 {
		return points, nil
	}
	var hasTombstones bool
	if err := tx.Raw(`SELECT EXISTS (SELECT 1 FROM public.uns_edge_sample_retention_delivery
		WHERE collection_id=? AND removed_at IS NOT NULL)`, target).Scan(&hasTombstones).Error; err != nil {
		return nil, err
	}
	if !hasTombstones {
		return points, nil
	}
	type sampleKey struct {
		Index int       `json:"index"`
		ID    string    `json:"record_id"`
		Time  time.Time `json:"time"`
	}
	keys := make([]sampleKey, len(points))
	for i, point := range points {
		keys[i] = sampleKey{Index: point.index, ID: point.sample.RecordID, Time: point.sample.Time}
	}
	encoded, err := json.Marshal(keys)
	if err != nil {
		return nil, err
	}
	var removed []int
	if err := tx.Raw(`SELECT k.index FROM jsonb_to_recordset(?::jsonb) AS k(index int,record_id text,time timestamptz)
		WHERE EXISTS (SELECT 1 FROM public.uns_edge_sample_retention_delivery d
			WHERE d.collection_id=? AND d.record_id=k.record_id AND d.sample_time=k.time AND d.removed_at IS NOT NULL)`,
		string(encoded), target).Scan(&removed).Error; err != nil {
		return nil, err
	}
	matched := make(map[int]bool, len(removed))
	for _, index := range removed {
		matched[index] = true
		*failures = append(*failures, storageSampleAppendFailure{Index: index, Code: "SAMPLE_REMOVED"})
	}
	filtered := points[:0]
	for _, point := range points {
		if !matched[point.index] {
			filtered = append(filtered, point)
		}
	}
	return filtered, nil
}

// Known row errors are isolated with savepoints. Infrastructure errors, ambiguous
// outcomes and the attempt bound roll back the entire batch for an exact retry.
func insertStorageSampleAppendPoints(tx *gorm.DB, points []storageSampleAppendPoint, failures *[]storageSampleAppendFailure, attempts *int, limit int, classified *bool) ([]storageSampleAppendPoint, error) {
	if len(points) == 0 {
		return nil, nil
	}
	*attempts++
	if *attempts > limit {
		return nil, repo.ErrConflict
	}
	if err := tx.Exec("SAVEPOINT " + repo.ReplicaSampleCopySavepoint).Error; err != nil {
		return nil, err
	}
	samples := make([]repo.UnsSample, len(points))
	for i, point := range points {
		samples[i] = point.sample
	}
	started := time.Now()
	keys, err := repo.InsertReplicaSamplesInSavepoint(tx, samples)
	streamexec.ObservePhase(tx.Statement.Context, "fleet-center-sample-copy", started, len(points))
	if err != nil {
		if rollback := tx.Exec("ROLLBACK TO SAVEPOINT " + repo.ReplicaSampleCopySavepoint).Error; rollback != nil {
			return nil, rollback
		}
		if release := tx.Exec("RELEASE SAVEPOINT " + repo.ReplicaSampleCopySavepoint).Error; release != nil {
			return nil, release
		}
		var pg *pgconn.PgError
		if !errors.As(err, &pg) || pg.Code != "23514" && pg.Code != "22003" && pg.Code != "22021" && pg.Code != "22P02" && pg.Code != "22P05" {
			return nil, err
		}
		if pg.Code == "23514" && !*classified {
			*classified = true
			valid := make([]storageSampleAppendPoint, 0, len(points))
			for _, point := range points {
				var shape map[string]json.RawMessage
				decodeErr := json.Unmarshal(point.row.Sample, &shape)
				_, idReserved := shape["_id"]
				_, metaReserved := shape["_meta"]
				if decodeErr != nil || shape == nil || idReserved || metaReserved {
					*failures = append(*failures, storageSampleAppendFailure{Index: point.index, Code: "INVALID_REQUEST"})
				} else {
					valid = append(valid, point)
				}
			}
			if len(valid) != len(points) {
				return insertStorageSampleAppendPoints(tx, valid, failures, attempts, limit, classified)
			}
		}
		if len(points) == 1 {
			*failures = append(*failures, storageSampleAppendFailure{Index: points[0].index, Code: "INVALID_REQUEST"})
			return nil, nil
		}
		middle := len(points) / 2
		first, err := insertStorageSampleAppendPoints(tx, points[:middle], failures, attempts, limit, classified)
		if err != nil {
			return nil, err
		}
		last, err := insertStorageSampleAppendPoints(tx, points[middle:], failures, attempts, limit, classified)
		return append(first, last...), err
	}
	if err := tx.Exec("RELEASE SAVEPOINT " + repo.ReplicaSampleCopySavepoint).Error; err != nil {
		return nil, err
	}
	if keys == nil {
		return points, nil
	}
	if err := verifyStorageSampleAppendPoints(tx, samples[0].CollectionID, points, failures); err != nil {
		return nil, err
	}
	fresh := make([]storageSampleAppendPoint, 0, len(keys))
	for _, point := range points {
		key := point.sample.Key()
		if keys[key] {
			fresh = append(fresh, point)
			delete(keys, key)
		}
	}
	return fresh, nil
}

func verifyStorageSampleAppendPoints(tx *gorm.DB, target string, points []storageSampleAppendPoint, failures *[]storageSampleAppendFailure) error {
	type expected struct {
		Index    int             `json:"index"`
		RecordID string          `json:"recordId"`
		Time     time.Time       `json:"time"`
		Quality  string          `json:"quality"`
		Sample   json.RawMessage `json:"sample"`
	}
	input := make([]expected, len(points))
	for i, point := range points {
		input[i] = expected{point.index, point.row.RecordID, point.sample.Time, point.row.Quality, point.row.Sample}
	}
	payload, err := json.Marshal(input)
	if err != nil {
		return err
	}
	var missing []struct{ Index int }
	if err := tx.Raw(`SELECT e.index FROM jsonb_to_recordset(?::jsonb) AS e(index integer,"recordId" text,time timestamptz,quality text,sample jsonb)
 LEFT JOIN public.uns_sample s ON s.collection_id=? AND s.record_id=e."recordId" AND s.time=e.time
 WHERE s.collection_id IS NULL OR s.quality IS DISTINCT FROM e.quality OR s.data IS DISTINCT FROM e.sample`, string(payload), target).Scan(&missing).Error; err != nil {
		return err
	}
	for _, point := range missing {
		*failures = append(*failures, storageSampleAppendFailure{Index: point.Index, Code: "CONFLICT"})
	}
	return nil
}

var storageSampleAppendNotifying = struct {
	sync.Mutex
	active map[string]bool
}{active: make(map[string]bool)}
var storageSampleAppendNotificationWake = make(chan struct{}, 1)

// The only durable recovery state is attached to the committed batch receipt.
// There is no second incoming-data queue. Lost or failed broker confirmations
// leave this intent in place; replay preserves each original metadata Msg-Id.
func (s *Service) runStorageSampleAppendNotifications(ctx context.Context) {
	timer := time.NewTicker(time.Second)
	defer timer.Stop()
	for ctx.Err() == nil {
		var pending []storageSampleAppendReceipt
		err := repo.GetUnsConn(ctx).WithContext(ctx).Select("node_id,target_collection_id,batch_id").
			Where("notifications IS NOT NULL").Order("committed_at").Limit(4).Find(&pending).Error
		if err == nil {
			for _, receipt := range pending {
				if ctx.Err() != nil {
					return
				}
				s.flushStorageSampleAppendNotification(ctx, receipt.NodeID, receipt.TargetCollectionID, receipt.BatchID)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-storageSampleAppendNotificationWake:
		}
	}
}

func (s *Service) flushStorageSampleAppendNotification(ctx context.Context, node, target, id string) {
	key := node + "\x00" + target + "\x00" + id
	storageSampleAppendNotifying.Lock()
	if storageSampleAppendNotifying.active[key] {
		storageSampleAppendNotifying.Unlock()
		return
	}
	storageSampleAppendNotifying.active[key] = true
	storageSampleAppendNotifying.Unlock()
	defer func() {
		storageSampleAppendNotifying.Lock()
		delete(storageSampleAppendNotifying.active, key)
		storageSampleAppendNotifying.Unlock()
		if recover() != nil {
			logx.Error("Fleet Sample notification interrupted; committed intent retained")
		}
	}()
	bounded, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	db := repo.GetUnsConn(bounded)
	var receipt storageSampleAppendReceipt
	err := db.WithContext(bounded).Select("notifications,xmin::text AS notification_version").Where("node_id=? AND target_collection_id=? AND batch_id=? AND notifications IS NOT NULL", node, target, id).Take(&receipt).Error
	if err != nil {
		return
	}
	var intent repo.ReplicaSampleNotificationIntent
	if json.Unmarshal(receipt.Notifications, &intent) != nil {
		return
	}
	if err := repo.PublishReplicaSampleNotifications(bounded, db, target, node+"/"+id, intent); err != nil {
		logx.WithContext(bounded).Error("Fleet Sample notification unconfirmed; committed intent retained")
		return
	}
	// The tuple version fences a concurrent repair without sending the entire
	// JSONB envelope back through PostgreSQL just to compare it a second time.
	_ = db.WithContext(bounded).Model(&storageSampleAppendReceipt{}).
		Where("node_id=? AND target_collection_id=? AND batch_id=? AND xmin::text=? AND notifications IS NOT NULL", node, target, id, receipt.NotificationVersion).
		Update("notifications", nil).Error
}
