package repo

import (
	"context"
	"encoding/json"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type PointAlarmAudience struct {
	ID         string `gorm:"primaryKey"`
	Scope      string
	Recipients json.RawMessage `gorm:"type:jsonb"`
}

func (PointAlarmAudience) TableName() string { return "point_alarm_audience" }

func SavePointAlarmAudience(ctx context.Context, row PointAlarmAudience) error {
	return GetCommonConn(ctx).WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&row).Error
}

func (r *CollectionAlarmRepo) PointAlarmAudiences(ctx context.Context, keys []string) (map[string]PointAlarmAudience, error) {
	var rows []PointAlarmAudience
	if len(keys) > 0 {
		if err := r.db.WithContext(ctx).Where("id IN ?", keys).Find(&rows).Error; err != nil {
			return nil, err
		}
	}
	result := make(map[string]PointAlarmAudience, len(rows))
	for _, r := range rows {
		result[r.ID] = r
	}
	return result, nil
}

// Reserve the event and insert user inbox rows in the same transaction.
func DeliverLocalPointAlarm(ctx context.Context, row CollectionAlarmRecord, streamID int64, deliver func(*gorm.DB) error) error {
	return GetCommonConn(ctx).WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		r := tx.Exec(`INSERT INTO point_alarm_local_receipt(event_id, stream_id, opened_at, event_data, notify_state)
 VALUES (?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`, row.InstanceID, streamID, row.OpenedAt, row.EventData, row.NotifyState)
		if r.Error != nil || r.RowsAffected == 0 {
			return r.Error
		}
		return deliver(tx)
	})
}

func ResolveLocalPointAlarm(ctx context.Context, streamID int64, instanceID string, at int64, reason string, deliver func(*gorm.DB) error) error {
	return GetCommonConn(ctx).WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Table("point_alarm_local_receipt").
			Where("stream_id = ? AND event_id = ? AND resolved_at = 0", streamID, instanceID).
			Updates(map[string]any{"resolved_at": at, "resolved_reason": reason})
		if res.Error != nil || res.RowsAffected == 0 {
			return res.Error
		}
		return deliver(tx)
	})
}

func (r *CollectionAlarmRepo) AcknowledgeLocalPoint(ctx context.Context, streamID int64, instanceID string, userID, now int64) error {
	return r.db.WithContext(ctx).Table("point_alarm_local_receipt").
		Where("stream_id = ? AND event_id = ? AND acknowledged_at = 0", streamID, instanceID).
		Updates(map[string]any{"acknowledged_at": now, "acknowledged_by": userID}).Error
}

func (r *CollectionAlarmRepo) localRecords(ctx context.Context, streamID string) *gorm.DB {
	db := r.db.WithContext(ctx)
	rows := db.Table("point_alarm_local_receipt").Where("stream_id = ?", streamID).
		Select(`event_id AS instance_id, opened_at, event_data, notify_state, acknowledged_at, acknowledged_by, resolved_reason,
 event_data #>> '{rule,kind}' AS kind, event_data #>> '{rule,severity}' AS severity,
 CASE WHEN resolved_at > 0 THEN 'resolved' ELSE 'open' END AS state,
 COALESCE(NULLIF(resolved_at, 0),opened_at) AS occurred_at`)
	return db.Table("(?) AS a", rows)
}
