package repo

import (
	"context"
	"encoding/json"

	"gorm.io/gorm"
)

type CollectionAlarmRecord struct {
	InstanceID     string
	Kind           string
	Severity       string
	State          string
	OccurredAt     int64
	EventData      json.RawMessage `gorm:"type:jsonb"`
	AcknowledgedAt int64
	AcknowledgedBy int64
	NotifyState    string `gorm:"->"`
	OpenedAt       int64  `gorm:"->"`
	ResolvedReason string `gorm:"->;-:migration"`
}

type CollectionAlarmRepo struct{ db *gorm.DB }

func NewCollectionAlarmRepo(in any) *CollectionAlarmRepo {
	return &CollectionAlarmRepo{db: GetCommonConn(in)}
}

type CollectionAlarmFilter struct {
	Acknowledged *bool
	Search       string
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
}

func (r *CollectionAlarmRepo) ListRecords(ctx context.Context, filter CollectionAlarmFilter) ([]CollectionAlarmRecord, int64, error) {
	if filter.StreamID == "" {
		return nil, 0, ErrInvalidArgument
	}
	q := r.localRecords(ctx, filter.StreamID)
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
