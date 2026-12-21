package repo

import (
	"context"
	"encoding/json"
	"time"

	"gorm.io/gorm"
)

// OutboxEventStatus is the delivery progress of one outbox event.
type OutboxEventStatus struct {
	EventID     string    `gorm:"column:event_id"`
	Status      string    `gorm:"column:status"`
	Attempts    int       `gorm:"column:attempts"`
	LastError   string    `gorm:"column:last_error"`
	UpdatedTime time.Time `gorm:"column:updated_time"`
}

// EventStatuses reads delivery progress by event ID through the unique index;
// unknown IDs are absent from the result.
func (r *OutboxRepo) EventStatuses(ctx context.Context, eventIDs []string) (map[string]OutboxEventStatus, error) {
	result := make(map[string]OutboxEventStatus, len(eventIDs))
	for start := 0; start < len(eventIDs); start += 500 {
		end := min(start+500, len(eventIDs))
		var rows []OutboxEventStatus
		if err := r.query(ctx).Select("event_id, status, attempts, last_error, updated_time").
			Where("event_id IN ?", eventIDs[start:end]).Scan(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			result[row.EventID] = row
		}
	}
	return result, nil
}

// LineageDefinition is one live uns_meta row the lineage export reads.
type LineageDefinition struct {
	ID       string          `gorm:"column:id"`
	Kind     string          `gorm:"column:kind"`
	Data     json.RawMessage `gorm:"column:data"`
	Revision int64           `gorm:"column:revision"`
}

type LineageRepo struct{ db *gorm.DB }

func NewLineageRepo(in any) *LineageRepo { return &LineageRepo{db: GetUnsConn(in)} }

// Definitions returns live collections, directories, topics, Sources and
// Apps. Deleted, archived and purging objects are left out; nothing is locked.
func (r *LineageRepo) Definitions(ctx context.Context) ([]LineageDefinition, error) {
	var rows []LineageDefinition
	err := r.db.WithContext(ctx).Raw(`SELECT id, kind, data, revision FROM public.uns_meta
WHERE kind IN ('collection','directory','topic','source','app') AND COALESCE(deleted_at, 0) = 0
  AND NOT (kind = 'app' AND native_purge_jobs IS NOT NULL)
ORDER BY kind, id`).Scan(&rows).Error
	return rows, err
}
