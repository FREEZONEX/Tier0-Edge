package repo

import (
	"context"
	"database/sql"
	"encoding/json"

	"gorm.io/gorm"
)

type AlarmPoint struct {
	LatestSample json.RawMessage `gorm:"type:jsonb" json:"latestSample,omitempty"`
	ID           string          `json:"id"`
	CollectionID string          `json:"collectionId"`
	Data         json.RawMessage `json:"data"`
}

type AlarmPointPage struct {
	Summary *StreamSampleSummary `json:"summary,omitempty"`
	List    []AlarmPoint         `json:"list"`
	Total   int64                `json:"total"`
	Page    int                  `json:"page"`
	Size    int                  `json:"size"`
}

// AlarmPoints reads a stable page, locating a linked record in the same filtered result.
func (r *UnsMetaRepo) AlarmPoints(ctx context.Context, stream string, collections []string, bound [][]any, hasRules *bool, search, locate, locateCollection string, page, size int) (*AlarmPointPage, error) {
	result := &AlarmPointPage{List: []AlarmPoint{}, Page: page, Size: size}
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		base := alarmPointRows(tx, stream, collections, bound, hasRules, search)
		base = base.Session(&gorm.Session{})
		if err := base.Count(&result.Total).Error; err != nil {
			return err
		}
		if lastPage := max(1, (int(result.Total)+size-1)/size); result.Page > lastPage {
			result.Page = lastPage
		}
		if locate != "" {
			var rank struct {
				Before int64
				Found  bool
			}
			if err := base.Select("count(*) FILTER (WHERE (r.id,r.collection_id) < (?,?)) AS before, coalesce(bool_or((r.id,r.collection_id) = (?,?)),false) AS found", locate, locateCollection, locate, locateCollection).Scan(&rank).Error; err != nil {
				return err
			}
			if rank.Found {
				result.Page = int(rank.Before)/size + 1
			}
		}
		// Evaluate the correlated lookup only for the returned page. A shared record
		// can have a newer sample produced by a different Stream.
		pageRows := base.Select("r.id,r.collection_id,r.data").Order("r.id,r.collection_id").Offset((result.Page - 1) * size).Limit(size)
		return tx.Table("(?) AS r", pageRows).Select(`r.id, r.collection_id, r.data,
          (SELECT jsonb_build_object('data', s.data, 'quality', s.quality, 'time', floor(extract(epoch FROM s.time)*1000)::bigint)
           FROM public.uns_sample s
           WHERE s.collection_id=r.collection_id AND s.record_id=r.id AND s.stream_id=?
           ORDER BY s.time DESC LIMIT 1) AS latest_sample`, stream).Order("r.id,r.collection_id").Scan(&result.List).Error
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	return result, err
}

const alarmPointPairs = "(SELECT pair->>0, pair->>1 FROM jsonb_array_elements(?::jsonb) AS pair)"

func alarmPointRows(tx *gorm.DB, stream string, collections []string, bound [][]any, hasRules *bool, search string) *gorm.DB {
	membership := tx.Where("EXISTS (SELECT 1 FROM public.uns_sample s WHERE s.collection_id = r.collection_id AND s.record_id = r.id AND s.stream_id = ?)", stream).
		Or("EXISTS (SELECT 1 FROM "+(StreamRolloutBinding{}).TableName()+" b WHERE b.active AND b.stream_id = ? AND b.collection_id = r.collection_id AND b.record_id = r.id)", stream)
	var keys string
	if len(bound) > 0 {
		// Use a single relation instead of thousands of OR expressions in PostgreSQL.
		raw, _ := json.Marshal(bound)
		keys = string(raw)
		membership = membership.Or("(r.collection_id,r.id) IN "+alarmPointPairs, keys)
	}
	base := tx.Table("public.uns_record AS r").Where("r.collection_id IN ? AND r.deleted_at IS NULL", collections).Where(membership)
	if hasRules != nil {
		if *hasRules {
			if len(bound) == 0 {
				return base.Where("FALSE")
			}
			base = base.Where("(r.collection_id,r.id) IN "+alarmPointPairs, keys)
		} else if len(bound) > 0 {
			base = base.Where("(r.collection_id,r.id) NOT IN "+alarmPointPairs, keys)
		}
	}
	if search != "" {
		base = base.Where("strpos(lower(concat_ws(chr(31), r.id, r.data->>'name', r.data->>'title', r.data->>'displayName', r.data->>'tagCode', r.data->>'alias', r.data->>'address', r.data->>'nodeId')), lower(?)) > 0", search)
	}

	return base
}

// AlarmBatchPoints uses the same membership and filters as the visible table.
// Only sample schema and unit are needed, never per-record sample histories.
func (r *UnsMetaRepo) AlarmBatchPoints(ctx context.Context, stream string, collections []string, bound [][]any, hasRules *bool, search string, all bool, keys [][2]string, limit int) ([]AlarmPoint, error) {
	base := alarmPointRows(r.db.WithContext(ctx), stream, collections, bound, hasRules, search)
	if !all || len(keys) > 0 {
		pairs, _ := json.Marshal(keys)
		condition := "(r.collection_id,r.id) IN " + alarmPointPairs
		if all {
			condition = "NOT " + condition
		}
		base = base.Where(condition, string(pairs))
	}
	var rows []AlarmPoint
	err := base.Select("r.id,r.collection_id, (CASE WHEN jsonb_exists(r.data,'sampleSchema') THEN jsonb_build_object('sampleSchema', r.data->'sampleSchema') ELSE '{}'::jsonb END || jsonb_build_object('unit',r.data->'unit')) AS data").Order("r.collection_id,r.id").Limit(limit).Scan(&rows).Error
	return rows, err
}
