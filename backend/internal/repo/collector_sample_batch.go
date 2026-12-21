package repo

import (
	"database/sql"
	"encoding/json"
	"time"

	"gorm.io/gorm"
)

const collectorSampleBatchMin = 128

type collectorSampleBatchRow struct {
	ID           string          `json:"id"`
	Millis       int64           `json:"ms"`
	BindingID    string          `json:"bindingId,omitempty"`
	SourceID     *string         `json:"sourceId,omitempty"`
	StreamID     string          `json:"streamId,omitempty"`
	Epoch        string          `json:"epoch,omitempty"`
	Seq          int64           `json:"seq,omitempty"`
	ProducerID   string          `json:"producerId,omitempty"`
	CollectionID string          `json:"collectionId"`
	Time         time.Time       `json:"time"`
	ReceivedAt   time.Time       `json:"receivedAt"`
	Data         json.RawMessage `json:"data"`
	Quality      string          `json:"quality,omitempty"`
}

type collectorSampleBatchResultRow struct {
	Handled    bool           `gorm:"column:handled"`
	RecordID   sql.NullString `gorm:"column:record_id"`
	SampleTime sql.NullTime   `gorm:"column:sample_time"`
	BindingID  sql.NullString `gorm:"column:binding_id"`
	Generation sql.NullString `gorm:"column:generation"`
}

func insertCollectorSampleBatch(tx *gorm.DB, samples []UnsSample, bindingID string) ([]CollectorSampleBatchInserted, bool, error) {
	connection, pinned := tx.Statement.Context.Value(sampleConnectionKey{}).(sampleConnection)
	collection := samples[0].CollectionID
	if !pinned || connection.tx != tx.Statement.ConnPool || len(samples) < collectorSampleBatchMin ||
		len(samples) > MaxProgramSourceSampleBatch || bindingID == "" {
		return nil, false, nil
	}
	rows := make([]collectorSampleBatchRow, len(samples))
	for i, sample := range samples {
		millis := sample.Time.UnixMilli()
		if sample.CollectionID != collection || sample.SourceID != nil || millis <= 0 || millis > 253402300799999 {
			return nil, false, nil
		}
		rows[i] = collectorSampleBatchRow{
			ID: sample.RecordID, Millis: millis, BindingID: sample.BindingID, SourceID: sample.SourceID,
			StreamID: sample.StreamID, Epoch: sample.Epoch, Seq: sample.Seq, ProducerID: sample.ProducerID,
			CollectionID: sample.CollectionID, Time: sample.Time, ReceivedAt: sample.ReceivedAt,
			Data: sample.Data, Quality: sample.Quality,
		}
	}
	encoded, err := json.Marshal(rows)
	if err != nil {
		return nil, false, err
	}
	var results []collectorSampleBatchResultRow
	if err := tx.Raw(`SELECT out_handled AS handled,out_record_id AS record_id,out_sample_time AS sample_time,
		out_binding_id AS binding_id,out_generation AS generation
		FROM public.collector_sample_batch_insert(?,?,?::jsonb)`,
		collection, bindingID, string(encoded)).Scan(&results).Error; err != nil {
		return nil, false, err
	}
	if len(results) == 0 || !results[0].Handled {
		return nil, false, nil
	}
	inserted := make([]CollectorSampleBatchInserted, 0, len(results))
	for _, row := range results {
		if !row.RecordID.Valid || !row.SampleTime.Valid {
			continue
		}
		inserted = append(inserted, CollectorSampleBatchInserted{
			RecordID: row.RecordID.String, Millis: row.SampleTime.Time.UnixMilli(),
			BindingID: row.BindingID.String, Generation: row.Generation.String,
		})
	}
	return inserted, true, nil
}
