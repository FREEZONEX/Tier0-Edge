package repo

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// StorageRepairRow exposes the frozen event and its quarantine scope to the
// local administrator. Repair never edits its payload, destination or identity.
type StorageRepairRow struct {
	OutboxEvent
	BlockingScope string `json:"blockingScope"`
}

type StorageRepairAudit struct {
	RepairID    string          `json:"repairId"`
	RootEventID string          `json:"rootEventId"`
	EventID     string          `json:"eventId"`
	Operator    string          `json:"operator"`
	Reason      string          `json:"reason"`
	PriorStatus string          `json:"priorStatus"`
	PriorError  string          `json:"priorError"`
	PriorScope  string          `json:"priorScope"`
	RootScope   string          `json:"rootScope"`
	Payload     json.RawMessage `gorm:"type:jsonb" json:"payload"`
	CreatedTime int64           `json:"createdTime"`
}

func (StorageRepairAudit) TableName() string { return "uns_collection_storage_repair_audit" }

type StorageRepairInspection struct {
	Event         StorageRepairRow `json:"event"`
	OutboxPresent bool             `json:"outboxPresent"`
	// Bounded lists; inspect individual IDs to investigate a longer chain.
	Blockers []StorageRepairRow   `json:"blockers"`
	Audit    []StorageRepairAudit `json:"audit"`
}

func storageRepairBinding(db *gorm.DB, policy CollectionStoragePolicy) *gorm.DB {
	return db.Table("uns_collection_storage_outbox").Where("event_type=? AND payload #>> '{policy,centerId}'=? AND payload #>> '{policy,collectionId}'=? AND payload #>> '{policy,targetCollectionId}'=?",
		CollectionStorageEvent, policy.CenterID, policy.CollectionID, policy.TargetCollectionID)
}

func storageRepairDelivery(row StorageRepairRow) (CollectionStorageDelivery, error) {
	var d CollectionStorageDelivery
	if row.EventType != CollectionStorageEvent || json.Unmarshal(row.Payload, &d) != nil || d.EventID != row.EventID ||
		d.Policy.CenterID == "" || d.Policy.CollectionID == "" || d.Policy.TargetCollectionID == "" {
		return d, ErrInvalidArgument
	}
	return d, nil
}

func storageRepairRecord(payload json.RawMessage) string {
	var d struct {
		Value struct {
			RecordID string `json:"recordId"`
		} `json:"value"`
	}
	_ = json.Unmarshal(payload, &d)
	return d.Value.RecordID
}

func InspectCollectionStorageRepair(ctx context.Context, db *gorm.DB, eventID string) (StorageRepairInspection, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var out StorageRepairInspection
	err := db.WithContext(ctx).Where("event_id=?", eventID).Order("created_time DESC,repair_id").Limit(20).Find(&out.Audit).Error
	if err != nil {
		return out, err
	}
	err = db.WithContext(ctx).Table("uns_collection_storage_outbox").Where("event_id=?", eventID).Take(&out.Event).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		for _, audit := range out.Audit {
			if audit.EventID == eventID {
				out.Event = StorageRepairRow{OutboxEvent: OutboxEvent{EventID: eventID, EventType: CollectionStorageEvent, Payload: audit.Payload, Status: "notPresent", LastError: audit.PriorError}, BlockingScope: audit.PriorScope}
				return out, nil
			}
		}
	}
	if err != nil {
		return out, err
	}
	out.OutboxPresent = true
	d, err := storageRepairDelivery(out.Event)
	if err != nil {
		return out, err
	}
	err = storageRepairBinding(db.WithContext(ctx), d.Policy).Where("id<? AND status IN ('rejected','blocked') AND (blocking_scope='collection' OR (blocking_scope='record' AND payload #>> '{value,recordId}'=?))", out.Event.ID, storageRepairRecord(out.Event.Payload)).Order("id").Limit(20).Find(&out.Blockers).Error
	if err != nil {
		return out, err
	}
	return out, err
}

type StorageRepairStep struct {
	State     string `json:"state"` // released, waiting, done, blocked, rejected
	EventID   string `json:"eventId"`
	BlockerID string `json:"blockerId,omitempty"`
}

// ReplayCollectionStorageStep releases at most one original row. Calling again
// waits for its ordinary trusted ACK before advancing to its dependents. It is
// safe to resume after interruption and never manufactures retention proof.
func ReplayCollectionStorageStep(ctx context.Context, db *gorm.DB, rootID string, expected CollectionStoragePolicy, operator, reason string, retryRejected bool) (StorageRepairStep, error) {
	out := StorageRepairStep{State: "waiting", EventID: rootID}
	if rootID == "" || strings.TrimSpace(operator) == "" || strings.TrimSpace(reason) == "" || len(operator) > 128 || len(reason) > 1024 {
		return out, ErrInvalidArgument
	}
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SET LOCAL statement_timeout='2s'").Error; err != nil {
			return err
		}
		if err := tx.Exec("SET LOCAL lock_timeout='100ms'").Error; err != nil {
			return err
		}
		var root StorageRepairRow
		if err := tx.Table("uns_collection_storage_outbox").Clauses(clause.Locking{Strength: "UPDATE", Options: "NOWAIT"}).Where("event_id=?", rootID).Take(&root).Error; err != nil {
			return err
		}
		d, err := storageRepairDelivery(root)
		if err != nil {
			return err
		}
		if d.Policy.CenterID != expected.CenterID || d.Policy.CollectionID != expected.CollectionID || d.Policy.TargetCollectionID != expected.TargetCollectionID {
			return ErrConflict
		}
		var first StorageRepairAudit
		err = tx.Where("root_event_id=? AND event_id=?", rootID, rootID).Order("CASE root_scope WHEN 'collection' THEN 0 WHEN 'record' THEN 1 ELSE 2 END,created_time,repair_id").Take(&first).Error
		hasAudit := err == nil
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		scope := root.BlockingScope
		if hasAudit {
			scope = first.RootScope
		}
		if root.BlockingScope == "collection" {
			scope = "collection"
		}
		row := root
		switch root.Status {
		case "pending":
			if !hasAudit {
				return ErrConflict
			}
			return nil
		case "rejected":
			if hasAudit && !retryRejected {
				out.State = "rejected"
				return nil
			}
		case "done":
			if !hasAudit {
				return ErrConflict
			}
			// An in-flight child from a prior invocation must finish first.
			var active StorageRepairRow
			err = tx.Table("uns_collection_storage_outbox AS o").Select("o.*").Joins("JOIN uns_collection_storage_repair_audit a ON a.event_id=o.event_id AND a.root_event_id=?", rootID).Where("o.status<>'done'").Order("o.id").Take(&active).Error
			if err == nil {
				out.EventID = active.EventID
				if active.Status == "rejected" || active.Status == "blocked" {
					out.State = active.Status
				}
				return nil
			}
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
			if scope == "" {
				out.State = "done"
				return nil
			}
			q := storageRepairBinding(tx, d.Policy).Where("id>? AND status='blocked'", root.ID)
			if scope == "record" {
				q = q.Where("payload #>> '{value,recordId}'=?", storageRepairRecord(root.Payload))
			}
			row = StorageRepairRow{}
			err = q.Order("id").Clauses(clause.Locking{Strength: "UPDATE", Options: "NOWAIT"}).Take(&row).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				out.State = "done"
				return nil
			}
			if err != nil {
				return err
			}
		default:
			return ErrConflict
		}
		if scope != "" && scope != "record" && scope != "collection" {
			return ErrInvalidArgument
		}
		// Do not step across another rejected parent, parked predecessor, or a
		// live/retrying predecessor on the same destination. No backlog reset.
		var prior StorageRepairRow
		err = storageRepairBinding(tx, d.Policy).Where("id<? AND (status='pending' OR (status IN ('rejected','blocked') AND (blocking_scope='collection' OR (blocking_scope='record' AND payload #>> '{value,recordId}'=?))))", row.ID, storageRepairRecord(row.Payload)).Order("id").Take(&prior).Error
		if err == nil {
			out.EventID = row.EventID
			out.BlockerID = prior.EventID
			if prior.Status != "pending" {
				out.State = "blocked"
			}
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		var leased bool
		if err = tx.Raw("SELECT ? >= floor(extract(epoch FROM statement_timestamp())*1000)::bigint", row.LockedUntilTime).Scan(&leased).Error; err != nil {
			return err
		}
		if leased {
			return nil
		}
		if err = CheckCollectionStorageAdmission(tx, int64(len(row.Payload))); err != nil {
			return err
		}
		audit := StorageRepairAudit{RepairID: uuid.NewString(), RootEventID: rootID, EventID: row.EventID, Operator: operator, Reason: reason, PriorStatus: row.Status, PriorError: row.LastError, PriorScope: row.BlockingScope, RootScope: scope, Payload: row.Payload}
		if err = tx.Raw("SELECT floor(extract(epoch FROM statement_timestamp())*1000)::bigint").Scan(&audit.CreatedTime).Error; err != nil {
			return err
		}
		if err = tx.Create(&audit).Error; err != nil {
			return err
		}
		result := tx.Table("uns_collection_storage_outbox").Where("id=? AND status=? AND locked_until_time=?", row.ID, row.Status, row.LockedUntilTime).Updates(map[string]any{"status": "pending", "next_retry_time": audit.CreatedTime, "locked_by": "", "locked_until_time": 0, "updated_time": gorm.Expr("statement_timestamp()")})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrConflict
		}
		out.State = "released"
		out.EventID = row.EventID
		return nil
	})
	return out, err
}
