package repo

import (
	"context"
	"encoding/json"
	"errors"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const collectionAlarmInstanceLock = 6257805

type CollectionAlarmRecord struct {
	NodeID          string `gorm:"primaryKey"`
	InstanceID      string `gorm:"primaryKey"`
	RuleID          string
	Kind            string
	Severity        string
	State           string
	Sequence        uint64
	OccurredAt      int64
	EventID         string
	EventData       json.RawMessage `gorm:"type:jsonb"`
	AcknowledgedAt  int64
	AcknowledgedBy  int64
	NotifyState     string `gorm:"->"`
	NotifyMessageID int64  `gorm:"->"`
	OpenedAt        int64  `gorm:"->"`
	ResolvedReason  string `gorm:"->;-:migration"`
}

func (CollectionAlarmRecord) TableName() string { return "fleet_collection_alarm_record" }

type CollectionAlarmEvent struct {
	NodeID          string `gorm:"primaryKey"`
	EventID         string `gorm:"primaryKey"`
	InstanceID      string
	Sequence        uint64
	Digest          string
	EventData       json.RawMessage `gorm:"type:jsonb"`
	ReceivedAt      int64
	NotifyState     string
	NotifyMessageID int64
	NotifyAttempts  int
	NotifyAfter     int64
}

func (CollectionAlarmEvent) TableName() string { return "fleet_collection_alarm_event" }

type CollectionAlarmNotification struct {
	NodeID   string `gorm:"primaryKey"`
	Revision int64
	Config   json.RawMessage `gorm:"type:jsonb"`
}

func (CollectionAlarmNotification) TableName() string { return "fleet_collection_alarm_notification" }

type CollectionAlarmRepo struct{ db *gorm.DB }

func NewCollectionAlarmRepo(in any) *CollectionAlarmRepo {
	return &CollectionAlarmRepo{db: GetCommonConn(in)}
}

func (r *CollectionAlarmRepo) Transaction(ctx context.Context, use func(*gorm.DB) error) error {
	return r.db.WithContext(ctx).Transaction(use)
}

func (r *CollectionAlarmRepo) LockInstance(ctx context.Context, nodeID, instanceID string) error {
	return r.db.WithContext(ctx).Exec("SELECT pg_advisory_xact_lock(?, hashtext(?))", collectionAlarmInstanceLock, nodeID+"/"+instanceID).Error
}

func (r *CollectionAlarmRepo) InsertEvent(ctx context.Context, row CollectionAlarmEvent) (bool, error) {
	res := r.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&row)
	return res.RowsAffected == 1, res.Error
}

func (r *CollectionAlarmRepo) FindEvent(ctx context.Context, nodeID, eventID string) (CollectionAlarmEvent, error) {
	var row CollectionAlarmEvent
	err := r.db.WithContext(ctx).Where("node_id = ? AND event_id = ?", nodeID, eventID).Take(&row).Error
	return row, collectionAlarmError(err)
}

func (r *CollectionAlarmRepo) SaveRecord(ctx context.Context, row CollectionAlarmRecord) error {
	return r.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "node_id"}, {Name: "instance_id"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"state", "sequence", "occurred_at", "event_id", "event_data",
		}),
	}).Create(&row).Error
}

type CollectionAlarmAccess struct {
	Streams         bool
	Sources         bool
	HiddenStreamIDs []string
}

type CollectionAlarmFilter struct {
	Acknowledged *bool
	Search       string
	NodeID       string
	InstanceID   string
	State        string
	Kind         string
	Severity     string
	SourceID     string
	StreamID     string
	CollectionID string
	RecordID     string
	Field        string
	From         int64
	To           int64
	Offset       int
	Limit        int
	Access       *CollectionAlarmAccess
}

const (
	alarmRecordStreamIDExpr = "COALESCE(NULLIF(a.event_data #>> '{rule,binding,streamId}', ''), '0')"
	alarmRecordSourceIDExpr = "COALESCE(NULLIF(a.event_data #>> '{rule,binding,sourceId}', ''), '0')"
	alarmRecordStreamOwned  = "(a.kind <> 'sourceWatch' AND " + alarmRecordStreamIDExpr + " <> '0')"
	alarmRecordSourceOwned  = "((a.kind = 'sourceWatch' OR " + alarmRecordStreamIDExpr + " = '0') AND " + alarmRecordSourceIDExpr + " <> '0')"
)

func (r *CollectionAlarmRepo) records(ctx context.Context, nodeID string) *gorm.DB {
	return r.db.WithContext(ctx).Table("fleet_collection_alarm_record AS a").
		Select(`a.*,
			CASE WHEN latest.notify_state = 'skipped' THEN COALESCE(opening.notify_state, latest.notify_state)
				ELSE latest.notify_state END AS notify_state,
			CASE WHEN latest.notify_state = 'skipped' THEN COALESCE(opening.notify_message_id, latest.notify_message_id)
				ELSE latest.notify_message_id END AS notify_message_id,
			COALESCE((opening.event_data ->> 'occurredAt')::bigint, 0) AS opened_at`).
		Joins("JOIN fleet_collection_alarm_event latest ON latest.node_id = a.node_id AND latest.event_id = a.event_id").
		Joins("LEFT JOIN fleet_collection_alarm_event opening ON opening.node_id = a.node_id AND opening.event_id = a.instance_id").
		Where("a.node_id = ?", nodeID)
}

func (r *CollectionAlarmRepo) Record(ctx context.Context, nodeID, instanceID string) (CollectionAlarmRecord, error) {
	var row CollectionAlarmRecord
	err := r.records(ctx, nodeID).Where("a.instance_id = ?", instanceID).Take(&row).Error
	return row, collectionAlarmError(err)
}

func (r *CollectionAlarmRepo) ListRecords(ctx context.Context, filter CollectionAlarmFilter) ([]CollectionAlarmRecord, int64, error) {
	var q *gorm.DB
	if filter.NodeID == "" {
		if filter.StreamID == "" {
			return nil, 0, ErrInvalidArgument
		}
		q = r.localRecords(ctx, filter.StreamID)
	} else {
		q = r.records(ctx, filter.NodeID)
	}
	for _, field := range []struct{ predicate, value string }{
		{"a.instance_id = ?", filter.InstanceID}, {"a.state = ?", filter.State},
		{"a.kind = ?", filter.Kind}, {"a.severity = ?", filter.Severity},
		{"a.event_data #>> '{rule,binding,sourceId}' = ?", filter.SourceID},
		{"a.event_data #>> '{rule,binding,streamId}' = ?", filter.StreamID},
		{"a.event_data #>> '{rule,binding,collectionId}' = ?", filter.CollectionID},
		{"a.event_data #>> '{rule,binding,recordId}' = ?", filter.RecordID},
		{"a.event_data #>> '{rule,binding,field}' = ?", filter.Field},
	} {
		if field.value != "" {
			q = q.Where(field.predicate, field.value)
		}
	}
	if filter.Acknowledged != nil {
		q = q.Where("(a.acknowledged_at > 0) = ?", *filter.Acknowledged)
	}
	if filter.Search != "" {
		q = q.Where(`strpos(lower(concat_ws(' / ',
			a.event_data ->> 'objectName', a.event_data #>> '{rule,binding,recordId}', a.event_data #>> '{rule,binding,field}',
			a.event_data #>> '{rule,binding,resourceRef}', a.event_data #>> '{rule,binding,streamId}',
			a.event_data #>> '{rule,binding,sourceId}')), lower(?)) > 0`, filter.Search)
	}
	if filter.From != 0 {
		q = q.Where("a.occurred_at >= ?", filter.From)
	}
	if filter.To != 0 {
		q = q.Where("a.occurred_at <= ?", filter.To)
	}
	if access := filter.Access; access != nil {
		switch {
		case !access.Streams && !access.Sources:
			return []CollectionAlarmRecord{}, 0, nil
		case access.Streams && !access.Sources:
			q = q.Where(alarmRecordStreamOwned)
			if len(access.HiddenStreamIDs) > 0 {
				q = q.Where(alarmRecordStreamIDExpr+" NOT IN ?", access.HiddenStreamIDs)
			}
		case !access.Streams && access.Sources:
			q = q.Where(alarmRecordSourceOwned)
		default:
			if len(access.HiddenStreamIDs) > 0 {
				q = q.Where("("+alarmRecordStreamOwned+" AND "+alarmRecordStreamIDExpr+" NOT IN ?) OR "+alarmRecordSourceOwned, access.HiddenStreamIDs)
			} else {
				q = q.Where(alarmRecordStreamOwned + " OR " + alarmRecordSourceOwned)
			}
		}
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []CollectionAlarmRecord
	if filter.State == "open" {
		q = q.Order("CASE WHEN a.severity = 'critical' THEN 0 ELSE 1 END")
	}
	err := q.Order("a.occurred_at DESC, a.instance_id").Limit(filter.Limit).Offset(filter.Offset).Find(&rows).Error
	return rows, total, err
}

func (r *CollectionAlarmRepo) Acknowledge(ctx context.Context, nodeID, instanceID string, userID, now int64) (CollectionAlarmRecord, error) {
	if err := r.db.WithContext(ctx).Model(&CollectionAlarmRecord{}).
		Where("node_id = ? AND instance_id = ? AND acknowledged_at = 0", nodeID, instanceID).
		Updates(map[string]any{"acknowledged_at": now, "acknowledged_by": userID}).Error; err != nil {
		return CollectionAlarmRecord{}, err
	}
	return r.Record(ctx, nodeID, instanceID)
}

// 节点 ID 始终非空。空键保存平台配置，并与历史逐节点配置隔离。
const platformAlarmNotificationKey = ""

func (r *CollectionAlarmRepo) PlatformNotification(ctx context.Context) (CollectionAlarmNotification, error) {
	var row CollectionAlarmNotification
	err := r.db.WithContext(ctx).Where("node_id = ?", platformAlarmNotificationKey).Take(&row).Error
	return row, collectionAlarmError(err)
}

func (r *CollectionAlarmRepo) SavePlatformNotification(ctx context.Context, revision int64, config json.RawMessage, expected int64) (bool, error) {
	if expected == 0 {
		row := CollectionAlarmNotification{NodeID: platformAlarmNotificationKey, Revision: revision, Config: config}
		res := r.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&row)
		return res.RowsAffected == 1, res.Error
	}
	res := r.db.WithContext(ctx).Model(&CollectionAlarmNotification{}).
		Where("node_id = ? AND revision = ?", platformAlarmNotificationKey, expected).
		Updates(map[string]any{"revision": revision, "config": config})
	return res.RowsAffected == 1, res.Error
}

func (r *CollectionAlarmRepo) PendingNotifications(ctx context.Context, now int64, limit int) ([]CollectionAlarmEvent, error) {
	var rows []CollectionAlarmEvent
	err := r.db.WithContext(ctx).Table("fleet_collection_alarm_event AS e").
		Where("e.notify_state = 'pending' AND e.notify_after <= ?", now).
		Where(`NOT EXISTS (SELECT 1 FROM fleet_collection_alarm_event earlier
			WHERE earlier.node_id = e.node_id AND earlier.instance_id = e.instance_id
			AND earlier.sequence < e.sequence AND earlier.notify_state = 'pending')`).
		Order("e.notify_after, e.received_at, e.node_id, e.event_id").Limit(limit).Find(&rows).Error
	return rows, err
}

func (r *CollectionAlarmRepo) LockNotification(ctx context.Context, nodeID, eventID string) (CollectionAlarmEvent, error) {
	var row CollectionAlarmEvent
	err := r.db.WithContext(ctx).Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("node_id = ? AND event_id = ? AND notify_state = 'pending'", nodeID, eventID).Take(&row).Error
	return row, collectionAlarmError(err)
}

func (r *CollectionAlarmRepo) FinishNotification(ctx context.Context, nodeID, eventID, state string, messageID int64) error {
	return r.db.WithContext(ctx).Model(&CollectionAlarmEvent{}).
		Where("node_id = ? AND event_id = ? AND notify_state = 'pending'", nodeID, eventID).
		Updates(map[string]any{"notify_state": state, "notify_message_id": messageID}).Error
}

func (r *CollectionAlarmRepo) DeferNotification(ctx context.Context, row CollectionAlarmEvent, retryAt int64) error {
	return r.db.WithContext(ctx).Model(&CollectionAlarmEvent{}).
		Where("node_id = ? AND event_id = ? AND notify_state = 'pending' AND notify_attempts = ?", row.NodeID, row.EventID, row.NotifyAttempts).
		Updates(map[string]any{"notify_attempts": row.NotifyAttempts + 1, "notify_after": retryAt}).Error
}

func collectionAlarmError(err error) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return ErrNotFound
	}
	return err
}
