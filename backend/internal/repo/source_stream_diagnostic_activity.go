package repo

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"time"

	"gorm.io/gorm"
)

// Activity describes observations since the diagnostic counters were installed.
// A minute counts each accepted input once, including pure Source receipts.
type StreamDiagnosticActivity struct {
	From            int64                    `json:"from"`
	To              int64                    `json:"to"`
	Minutes         []StreamDiagnosticMinute `json:"minutes"`
	Incidents       []StreamDiagnosticGroup  `json:"incidents"`
	LastInputAt     int64                    `json:"lastInputAt,omitempty"`
	LastWriteAt     int64                    `json:"lastWriteAt,omitempty"`
	LastWriteWaitMS *int64                   `json:"lastWriteWaitMs,omitempty"`
}

const diagnosticIssueCondition = "status IN ('acquisition-failed','failed','partial-failure','unknown','dropped','rejected','canceled')"

type StreamDiagnosticMinute struct {
	BucketStart     int64 `json:"bucketStart"`
	Inputs          int64 `json:"inputs"`
	CommittedWrites int64 `json:"committedWrites"`
	IssueCount      int64 `json:"issueCount"`
}

type StreamDiagnosticGroup struct {
	BucketStart int64  `json:"bucketStart"`
	EntryID     string `json:"entryId"`
	Status      string `json:"status"`
	ErrorCode   string `json:"errorCode"`
	Occurrences int64  `json:"occurrences"`
	FirstAt     int64  `json:"firstAt"`
	LastAt      int64  `json:"lastAt"`
	FirstRunID  string `json:"firstRunId"`
}

func readStreamDiagnosticActivity(tx *gorm.DB, streamID, versionID int64, now time.Time) (StreamDiagnosticActivity, error) {
	const minute = int64(time.Minute / time.Millisecond)
	endBucket := now.Truncate(time.Minute).UnixMilli()
	activity := StreamDiagnosticActivity{From: endBucket - 59*minute, To: now.UnixMilli(), Minutes: []StreamDiagnosticMinute{}, Incidents: []StreamDiagnosticGroup{}}
	// Only show zero activity for time the counters actually cover. The
	// migration deliberately does not replay historical executions on upgrade.
	var availableFrom int64
	err := tx.Raw(`SELECT available_from FROM public.uns_stream_diagnostic_retention WHERE id=1`).Scan(&availableFrom).Error
	if err != nil {
		return activity, err
	}
	activity.From = max(activity.From, availableFrom)
	firstBucket := time.UnixMilli(activity.From).Truncate(time.Minute).UnixMilli()
	err = tx.Raw(`SELECT bucket_start, sum(inputs) AS inputs, sum(committed_writes) AS committed_writes,
		COALESCE(sum(occurrences) FILTER (WHERE `+diagnosticIssueCondition+`),0) AS issue_count
		FROM public.uns_stream_diagnostic_minute WHERE stream_id=? AND version_id=? AND bucket_start BETWEEN ? AND ?
		GROUP BY bucket_start ORDER BY bucket_start`, streamID, versionID, firstBucket, endBucket).
		Scan(&activity.Minutes).Error
	if err != nil {
		return activity, err
	}
	windowStart := max(availableFrom, now.Add(-24*time.Hour).Truncate(time.Minute).UnixMilli())
	var latest struct{ LastInputAt, LastWriteAt int64 }
	err = tx.Raw(`SELECT COALESCE(max(last_input_at),0) AS last_input_at, COALESCE(max(last_write_at),0) AS last_write_at
		FROM public.uns_stream_diagnostic_minute WHERE stream_id=? AND version_id=? AND bucket_start BETWEEN ? AND ?`,
		streamID, versionID, windowStart, endBucket).Scan(&latest).Error
	if err != nil {
		return activity, err
	}
	activity.LastInputAt, activity.LastWriteAt = latest.LastInputAt, latest.LastWriteAt
	// Use the existing receipt index, bounded to the most recent write group.
	// Batch timestamps precede the SQL writes. This measures the oldest input's
	// wait to start persistence, never PLC clock skew or transaction duration.
	if latest.LastWriteAt > 0 {
		var first sql.NullInt64
		err = tx.Raw(`SELECT min((data->'payload'->>'inputReceivedAt')::bigint)
  FROM public.uns_stream_commit_receipt WHERE data->>'type'='programSourceCommit'
  AND data->'payload'->>'streamId'=? AND data->'payload'->>'versionId'=? AND created_at=?
  AND (data->'payload'->>'writeCount')::int>0 AND data->'payload'->>'localAcceptance'='false'`,
			strconv.FormatInt(streamID, 10), strconv.FormatInt(versionID, 10), latest.LastWriteAt).Row().Scan(&first)
		if err != nil {
			return activity, err
		}
		if first.Valid && first.Int64 > 0 && first.Int64 <= latest.LastWriteAt {
			wait := latest.LastWriteAt - first.Int64
			activity.LastWriteWaitMS = &wait
		}
	}
	err = tx.Raw(`SELECT bucket_start, entry_id, status, error_code, occurrences, first_at, last_at, first_run_id
		FROM public.uns_stream_diagnostic_minute WHERE stream_id=? AND version_id=? AND bucket_start BETWEEN ? AND ?
		AND first_run_id IS NOT NULL ORDER BY bucket_start DESC, last_at DESC, first_run_id DESC LIMIT 20`,
		streamID, versionID, windowStart, endBucket).Scan(&activity.Incidents).Error
	return activity, err
}

type StreamDiagnosticGroupKey struct{ EntryID, Status, ErrorCode string }

type StreamDiagnosticFilter struct {
	Bucket int64
	Scope  string
	Group  *StreamDiagnosticGroupKey
}

const diagnosticGroupColumns = `bucket_start,entry_id,status,error_code,sum(occurrences) AS occurrences,
   min(first_at) AS first_at,max(last_at) AS last_at,min(first_run_id) AS first_run_id`

// DiagnosticGroups reads the registry counters, including successful batches without run IDs.
func (r *SourceStreamRepo) DiagnosticGroups(ctx context.Context, streamID, versionID int64, filter StreamDiagnosticFilter, page, size int) ([]StreamDiagnosticGroup, int64, error) {
	from := filter.Bucket
	q := r.db.WithContext(ctx).Table("public.uns_stream_diagnostic_minute").
		Where("stream_id=? AND version_id=?", streamID, versionID)
	order := "bucket_start DESC, CASE WHEN " + diagnosticIssueCondition + " THEN 0 ELSE 1 END, last_at DESC,entry_id,status,error_code"
	switch filter.Scope {
	case "issues24h":
		from -= (24 * time.Hour).Milliseconds()
		q = q.Where(diagnosticIssueCondition)
		order = "bucket_start DESC,last_at DESC,entry_id,status,error_code"
	case "failures24h":
		from -= (24 * time.Hour).Milliseconds()
		q = q.Where("status IN ('failed','partial-failure')")
	}
	groups := q.Where("bucket_start BETWEEN ? AND ?", from, filter.Bucket).
		Select(diagnosticGroupColumns).
		Group("bucket_start,entry_id,status,error_code").Having("sum(occurrences)>0")
	rows := []StreamDiagnosticGroup{}
	var total int64
	query := r.db.WithContext(ctx).Table("(?) AS groups", groups)
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	offset, limit := sourceStreamPage(page, size)
	err := query.Order(order).Offset(offset).Limit(limit).Scan(&rows).Error
	return rows, total, err
}

type DiagnosticReceipt struct {
	ID string `json:"id"`
	At int64  `json:"at"`
}

type DiagnosticReceiptPage struct {
	List  []DiagnosticReceipt
	Total int64
	Group *StreamDiagnosticGroup
}

// A counter survives receipt pruning and later state transitions. Only show receipts
// that still match the bucket, release and diagnostic category.
func (r *SourceStreamRepo) DiagnosticReceipts(ctx context.Context, streamID, versionID int64, filter StreamDiagnosticFilter, page, size int) (DiagnosticReceiptPage, error) {
	result := DiagnosticReceiptPage{List: []DiagnosticReceipt{}}
	// A running minute can change between opening the list and reading its receipts.
	// Use the same snapshot for the counters, retained count and page.
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		group := filter.Group
		var summary StreamDiagnosticGroup
		query := tx.Table("public.uns_stream_diagnostic_minute").
			Select(diagnosticGroupColumns).
			Where("stream_id=? AND version_id=? AND bucket_start=? AND entry_id=? AND status=? AND error_code=?", streamID, versionID, filter.Bucket, group.EntryID, group.Status, group.ErrorCode).
			Group("bucket_start,entry_id,status,error_code").Scan(&summary)
		if query.Error != nil {
			return query.Error
		}
		if query.RowsAffected > 0 {
			result.Group = &summary
		}
		statuses := []string{group.Status}
		if group.Status == "unknown" {
			statuses = append(statuses, "result-unknown")
		}
		q := tx.Model(&StreamRun{}).
			Where("stream_id=? AND version_id=? AND entry_id=? AND status IN ?", streamID, versionID, group.EntryID, statuses).
			Where("COALESCE(finished_at,updated_at)>=? AND COALESCE(finished_at,updated_at)<?", filter.Bucket, filter.Bucket+time.Minute.Milliseconds()).
			Where("public.stream_diagnostic_error_code(?,summary)=?", group.Status, group.ErrorCode)
		if err := q.Count(&result.Total).Error; err != nil {
			return err
		}
		offset, limit := sourceStreamPage(page, size)
		return q.Select("id,COALESCE(finished_at,updated_at) AS at").Order("at DESC,id DESC").Offset(offset).Limit(limit).Scan(&result.List).Error
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	return result, err
}

// StreamLastDataAt returns the latest observed input or committed write time
// per Stream release from the bounded diagnostic counters. Missing coverage
// stays zero so callers can distinguish "no data yet" from a stale timestamp.
func (r *SourceStreamRepo) StreamLastDataAt(ctx context.Context, targets []ProgramReleaseTarget) (map[ProgramReleaseTarget]int64, error) {
	result := make(map[ProgramReleaseTarget]int64, len(targets))
	if len(targets) == 0 {
		return result, nil
	}
	type target struct {
		StreamID  int64 `json:"streamId"`
		VersionID int64 `json:"versionId"`
	}
	items := make([]target, 0, len(targets))
	for _, item := range targets {
		if item.StreamID <= 0 || item.VersionID <= 0 {
			return nil, ErrInvalidArgument
		}
		items = append(items, target{StreamID: item.StreamID, VersionID: item.VersionID})
		result[item] = 0
	}
	payload, err := json.Marshal(items)
	if err != nil {
		return nil, ErrInvalidArgument
	}
	var rows []struct {
		StreamID   int64
		VersionID  int64
		LastDataAt int64
	}
	err = r.db.WithContext(ctx).Raw(`
		WITH targets AS MATERIALIZED (
			SELECT DISTINCT "streamId" AS stream_id,"versionId" AS version_id
			FROM jsonb_to_recordset(?::jsonb) AS t("streamId" bigint,"versionId" bigint)
		)
		SELECT m.stream_id,m.version_id,
			GREATEST(COALESCE(max(m.last_input_at),0),COALESCE(max(m.last_write_at),0)) AS last_data_at
		FROM public.uns_stream_diagnostic_minute m
		JOIN targets t ON t.stream_id=m.stream_id AND t.version_id=m.version_id
		GROUP BY m.stream_id,m.version_id`, string(payload)).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		result[ProgramReleaseTarget{StreamID: row.StreamID, VersionID: row.VersionID}] = row.LastDataAt
	}
	return result, nil
}
