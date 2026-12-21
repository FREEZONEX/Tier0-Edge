package repo

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"backend/internal/domain/sourcehealth"
	"gorm.io/gorm"
)

type StreamRecentRun struct {
	Status    string `json:"status"`
	At        int64  `json:"at"`
	RunID     string `json:"runId,omitempty"`
	Succeeded int64  `json:"succeeded,omitempty"`
	Failed    int64  `json:"failed,omitempty"`
	Unknown   int64  `json:"unknown,omitempty"`
}

type StreamRecentSummary struct {
	WindowEndBucket             int64             `json:"windowEndBucket"`
	Granularity                 string            `json:"granularity"`
	AcquisitionFailures24h      int64             `json:"acquisitionFailures24h"`
	LastAcquisitionFailure      string            `json:"lastAcquisitionFailure,omitempty"`
	AcquisitionFailuresByReason map[string]int64  `json:"acquisitionFailuresByReason,omitempty"`
	FailedRuns24h               int64             `json:"failedRuns24h"`
	RecentRuns                  []StreamRecentRun `json:"recentRuns"`
}

type StreamSummaryTarget struct {
	StreamID   int64
	VersionID  int64
	Continuous bool
}

const recentStreamRunLimit = 12

func normalizeRecentRunStatus(status string) string {
	switch status {
	case "succeeded":
		return "succeeded"
	case "failed", "partial-failure":
		return "failed"
	case "unknown", "result-unknown":
		return "unknown"
	case "dropped":
		return "dropped"
	case "processing", "accepted", "pending", "computed", "partial":
		return "pending"
	default:
		return status
	}
}

func resolveMinuteBucketStatus(succeeded, failed, unknown, dropped int64) string {
	switch {
	case failed > 0:
		return "failed"
	case unknown > 0:
		return "unknown"
	case succeeded > 0:
		return "succeeded"
	case dropped > 0:
		return "dropped"
	default:
		return "succeeded"
	}
}

func formatBigIntPGArray(values []int64) string {
	if len(values) == 0 {
		return "{}"
	}
	var b strings.Builder
	b.WriteByte('{')
	for i, v := range values {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatInt(v, 10))
	}
	b.WriteByte('}')
	return b.String()
}

// A shared watch may serve several entries of the same release. Count the
// unsuccessful attempt once per affected release, without creating a Run.
func (r *SourceStreamRepo) RecordAcquisitionFailure(ctx context.Context, ids, versions []int64, reason string, at time.Time) error {
	return r.db.WithContext(ctx).Exec(`SELECT public.add_stream_diagnostic_minute(
		stream_id,version_id,'','acquisition-failed',?,0,1,0,0,?,?,NULL,NULL,NULL)
		FROM (SELECT DISTINCT stream_id,version_id FROM unnest(?::bigint[],?::bigint[]) AS target(stream_id,version_id)) t`,
		reason, at.UnixMilli(), at.UnixMilli(), formatBigIntPGArray(ids), formatBigIntPGArray(versions)).Error
}

// SummarizeStreams24h 仅读取预聚合分钟表与有界索引，不扫描高频原始回执表，避免影响采集写入性能。
// 持续采集/订阅型 Stream 按最近 12 个活跃分钟聚合展示，离散触发型 Stream 按最近 12 次运行展示。
func (r *SourceStreamRepo) SummarizeStreams24h(ctx context.Context, targets []StreamSummaryTarget, now time.Time) (map[int64]StreamRecentSummary, error) {
	out := make(map[int64]StreamRecentSummary, len(targets))
	allStreamIDs := make([]int64, 0, len(targets))
	allVersionIDs := make([]int64, 0, len(targets))
	contStreamIDs := make([]int64, 0, len(targets))
	contVersionIDs := make([]int64, 0, len(targets))
	discStreamIDs := make([]int64, 0, len(targets))
	discVersionIDs := make([]int64, 0, len(targets))

	for _, target := range targets {
		granularity := "run"
		if target.Continuous {
			granularity = "minute"
		}
		out[target.StreamID] = StreamRecentSummary{
			Granularity:     granularity,
			WindowEndBucket: now.Truncate(time.Minute).UnixMilli(),
			RecentRuns:      []StreamRecentRun{},
		}
		if target.VersionID <= 0 {
			continue
		}
		allStreamIDs = append(allStreamIDs, target.StreamID)
		allVersionIDs = append(allVersionIDs, target.VersionID)
		if target.Continuous {
			contStreamIDs = append(contStreamIDs, target.StreamID)
			contVersionIDs = append(contVersionIDs, target.VersionID)
		} else {
			discStreamIDs = append(discStreamIDs, target.StreamID)
			discVersionIDs = append(discVersionIDs, target.VersionID)
		}
	}
	if len(allStreamIDs) == 0 {
		return out, nil
	}

	fromMs, toMs := now.Add(-24*time.Hour).UnixMilli(), now.UnixMilli()
	fromBucket := now.Add(-24 * time.Hour).Truncate(time.Minute).UnixMilli()
	toBucket := now.Truncate(time.Minute).UnixMilli()

	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// 1. 24h 失败总数：统一读预聚合分钟表（命中 idx_stream_diagnostic_release_minute），最多扫 1440 桶。
		var failedRows []struct {
			StreamID    int64
			Reason      *string
			Occurrences int64
		}
		failedSQL := `SELECT m.stream_id, CASE WHEN m.status = 'acquisition-failed' THEN m.error_code END AS reason,
 sum(m.occurrences) AS occurrences FROM public.uns_stream_diagnostic_minute m
 JOIN unnest(?::bigint[], ?::bigint[]) AS t(stream_id, version_id)
   ON m.stream_id = t.stream_id AND m.version_id = t.version_id
 WHERE m.bucket_start >= ? AND m.bucket_start <= ?
   AND m.status IN ('failed', 'partial-failure', 'acquisition-failed')
 GROUP BY m.stream_id, reason
 ORDER BY m.stream_id, max(m.last_at) DESC, reason`
		if err := tx.Raw(
			failedSQL,
			formatBigIntPGArray(allStreamIDs),
			formatBigIntPGArray(allVersionIDs),
			fromBucket,
			toBucket,
		).Scan(&failedRows).Error; err != nil {
			return err
		}
		for _, row := range failedRows {
			summary := out[row.StreamID]
			if row.Reason == nil {
				summary.FailedRuns24h = row.Occurrences
			} else {
				if summary.AcquisitionFailuresByReason == nil {
					summary.AcquisitionFailuresByReason = make(map[string]int64)
					summary.LastAcquisitionFailure = *row.Reason
				}
				summary.AcquisitionFailuresByReason[*row.Reason] = row.Occurrences
				summary.AcquisitionFailures24h += row.Occurrences
			}
			out[row.StreamID] = summary
		}

		// 2a. 持续读取/订阅型 Stream：从预聚合分钟表取最近 12 个活跃分钟，不碰原始 batch/commit receipt 表。
		if len(contStreamIDs) > 0 {
			var bucketRows []struct {
				StreamID   int64  `gorm:"column:stream_id"`
				At         int64  `gorm:"column:at"`
				Succeeded  int64  `gorm:"column:succeeded"`
				Failed     int64  `gorm:"column:failed"`
				Unknown    int64  `gorm:"column:unknown"`
				Dropped    int64  `gorm:"column:dropped"`
				FirstRunID string `gorm:"column:first_run_id"`
			}
			minuteSQL := `WITH targets AS (
 SELECT * FROM unnest(?::bigint[], ?::bigint[]) AS t(stream_id, version_id)
)
SELECT t.stream_id, b.bucket_start AS at, b.succeeded, b.failed, b.unknown, b.dropped, b.first_run_id
FROM targets t
CROSS JOIN LATERAL (
 SELECT bucket_start,
        COALESCE(sum(occurrences) FILTER (WHERE status = 'succeeded'), 0) AS succeeded,
        COALESCE(sum(occurrences) FILTER (WHERE status IN ('failed', 'partial-failure')), 0) AS failed,
        COALESCE(sum(occurrences) FILTER (WHERE status = 'unknown'), 0) AS unknown,
        COALESCE(sum(occurrences) FILTER (WHERE status = 'dropped'), 0) AS dropped,
        COALESCE(min(first_run_id) FILTER (WHERE status IN ('failed', 'partial-failure', 'unknown') AND first_run_id IS NOT NULL), '') AS first_run_id
 FROM public.uns_stream_diagnostic_minute m
 WHERE m.stream_id = t.stream_id AND m.version_id = t.version_id
   AND m.bucket_start >= ? AND m.bucket_start <= ?
   AND m.status NOT IN ('admitted','acquisition-failed')
 GROUP BY bucket_start
 HAVING sum(occurrences) > 0
 ORDER BY bucket_start DESC
 LIMIT ?
) b`
			if err := tx.Raw(
				minuteSQL,
				formatBigIntPGArray(contStreamIDs),
				formatBigIntPGArray(contVersionIDs),
				fromBucket,
				toBucket,
				recentStreamRunLimit,
			).Scan(&bucketRows).Error; err != nil {
				return err
			}
			for _, row := range bucketRows {
				summary := out[row.StreamID]
				summary.RecentRuns = append(summary.RecentRuns, StreamRecentRun{
					Status:    resolveMinuteBucketStatus(row.Succeeded, row.Failed, row.Unknown, row.Dropped),
					At:        row.At,
					RunID:     row.FirstRunID,
					Succeeded: row.Succeeded,
					Failed:    row.Failed,
					Unknown:   row.Unknown,
				})
				out[row.StreamID] = summary
			}
		}

		// 2b. 离散触发型 Stream（定时/手动/HTTP/UNS事件）：取最近 12 条 Run 索引记录。
		if len(discStreamIDs) > 0 {
			var recentRows []struct {
				StreamID int64  `gorm:"column:stream_id"`
				Status   string `gorm:"column:status"`
				At       int64  `gorm:"column:at"`
				RunID    string `gorm:"column:run_id"`
			}
			runSQL := `WITH targets AS (
 SELECT * FROM unnest(?::bigint[], ?::bigint[]) AS t(stream_id, version_id)
)
SELECT t.stream_id, ev.status, ev.at, ev.run_id
FROM targets t
CROSS JOIN LATERAL (
 SELECT r.status, r.created_at AS at, r.id AS run_id
 FROM public.uns_stream_run r
 WHERE r.stream_id = t.stream_id AND r.version_id = t.version_id
   AND r.created_at >= ? AND r.created_at < ?
 ORDER BY r.created_at DESC, r.id DESC
 LIMIT ?
) ev`
			if err := tx.Raw(
				runSQL,
				formatBigIntPGArray(discStreamIDs),
				formatBigIntPGArray(discVersionIDs),
				fromMs,
				toMs,
				recentStreamRunLimit,
			).Scan(&recentRows).Error; err != nil {
				return err
			}
			for _, row := range recentRows {
				summary := out[row.StreamID]
				summary.RecentRuns = append(summary.RecentRuns, StreamRecentRun{
					Status: normalizeRecentRunStatus(row.Status),
					At:     row.At,
					RunID:  row.RunID,
				})
				out[row.StreamID] = summary
			}
		}

		// 列表展示顺序为从较早到最新（左 -> 右）。
		for id, summary := range out {
			for i, j := 0, len(summary.RecentRuns)-1; i < j; i, j = i+1, j-1 {
				summary.RecentRuns[i], summary.RecentRuns[j] = summary.RecentRuns[j], summary.RecentRuns[i]
			}
			out[id] = summary
		}
		return nil
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	return out, err
}

// CountFailedStreams24h 从预聚合分钟表统计近 24 小时内至少出现过一次失败的 Stream 数量。
func (r *SourceStreamRepo) CountFailedStreams24h(ctx context.Context, f StreamFilter, now time.Time) (int64, error) {
	fromBucket := now.Add(-24 * time.Hour).Truncate(time.Minute).UnixMilli()
	toBucket := now.Truncate(time.Minute).UnixMilli()
	q := applyStreamFilter(streamQuery(r.db.WithContext(ctx)), f).
		Where("stream.key ~ '^[0-9]+$' AND COALESCE(stream.value->>'activeVersion','') ~ '^[1-9][0-9]*$'").
		Where(
			`EXISTS (SELECT 1 FROM public.uns_stream_diagnostic_minute m
			 WHERE m.stream_id = stream.key::bigint
			   AND m.version_id = (stream.value->>'activeVersion')::bigint
			   AND m.bucket_start >= ? AND m.bucket_start <= ?
			   AND m.status IN ('failed', 'partial-failure', 'acquisition-failed')
			   AND m.occurrences > 0)`,
			fromBucket, toBucket,
		)
	var count int64
	err := q.Count(&count).Error
	return count, err
}

type StreamEvidence struct {
	AcquisitionFailures int64 `json:"acquisitionFailures"`
	AdmittedRuns        int64 `json:"admittedRuns"`
	CompletedRuns       int64 `json:"completedRuns"`
	FailedRuns          int64 `json:"failedRuns"`
	PendingRuns         int64 `json:"pendingRuns"`
	UnknownRuns         int64 `json:"unknownRuns"`
	DroppedRuns         int64 `json:"droppedRuns"`
	CommitEvidenceRuns  int64 `json:"commitEvidenceRuns"`
	ZeroOutputRuns      int64 `json:"zeroOutputRuns"`
	CommittedWrites     int64 `json:"committedWrites"`
	LocalAcceptedRuns   int64 `json:"localAcceptedRuns"`
}

type StreamObservation struct {
	OPCUAAcquisition      []sourcehealth.OPCUAAcquisition
	Stream                Stream
	Activity              StreamDiagnosticActivity
	Evidence              StreamEvidence
	Latest                *StreamRun
	From, To              int64
	SourceCommittedAt     int64
	SourceWriteCount      int64
	SourceLocalAcceptance bool
}

// 当前版本、窗口计数与最近运行来自同一只读快照，不查询设备或执行脚本。
func (r *SourceStreamRepo) ObserveStream(ctx context.Context, id int64, now time.Time) (out StreamObservation, err error) {
	out.From, out.To = now.Add(-24*time.Hour).UnixMilli(), now.UnixMilli()
	err = r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var e error
		out.Stream, e = NewSourceStreamRepo(tx).Stream(ctx, id)
		if e != nil {
			return e
		}
		release := out.Stream.ActiveVersion
		if release == 0 {
			release = out.Stream.PendingVersion
		}
		if release != 0 {
			out.OPCUAAcquisition, e = readStreamOPCUAAcquisition(tx, id, release)
			if e != nil {
				return e
			}
		}
		if out.Stream.ActiveVersion <= 0 {
			return nil
		}
		out.Activity, e = readStreamDiagnosticActivity(tx, id, out.Stream.ActiveVersion, now)
		if e != nil {
			return e
		}
		query := `WITH runs AS (
 SELECT *, CASE WHEN jsonb_typeof(summary->'targets')='array' THEN summary->'targets' ELSE '[]'::jsonb END AS targets,
 status='succeeded' AND summary->>'phase'='uns-commit' AND jsonb_typeof(summary->'targets')='array'
 AND COALESCE(summary->>'commitScope','')<>'localAcceptance'
 AND NOT EXISTS (SELECT 1 FROM jsonb_array_elements(CASE WHEN jsonb_typeof(summary->'targets')='array' THEN summary->'targets' ELSE '[]'::jsonb END) t WHERE COALESCE(t->>'status','')<>'succeeded') AS verified
 FROM public.uns_stream_run WHERE stream_id=? AND version_id=? AND created_at>=? AND created_at<?
 ) SELECT (SELECT COALESCE(sum(occurrences), 0) FROM public.uns_stream_diagnostic_minute
 WHERE stream_id=? AND version_id=? AND status='acquisition-failed' AND bucket_start BETWEEN ? AND ?) AS acquisition_failures,
 count(*) AS admitted_runs,
 count(*) FILTER (WHERE status='succeeded') AS completed_runs,
 count(*) FILTER (WHERE status IN ('failed','partial-failure')) AS failed_runs,
 count(*) FILTER (WHERE status IN ('processing','accepted','pending','computed','partial')) AS pending_runs,
 count(*) FILTER (WHERE status IN ('unknown','result-unknown')) AS unknown_runs,
 count(*) FILTER (WHERE status='dropped') AS dropped_runs,
 count(*) FILTER (WHERE verified) AS commit_evidence_runs,
 count(*) FILTER (WHERE verified AND jsonb_array_length(targets)=0) AS zero_output_runs,
 COALESCE(sum(jsonb_array_length(targets)) FILTER (WHERE verified),0) AS committed_writes,
 count(*) FILTER (WHERE status='succeeded' AND summary->>'commitScope'='localAcceptance') AS local_accepted_runs FROM runs`
		if e = tx.Raw(query, id, out.Stream.ActiveVersion, out.From, out.To, id, out.Stream.ActiveVersion,
			now.Add(-24*time.Hour).Truncate(time.Minute).UnixMilli(), now.Truncate(time.Minute).UnixMilli()).Scan(&out.Evidence).Error; e != nil {
			return e
		}
		// Run counters remain facts about persisted Runs. Successful pure
		// computations contribute receipt-based commit/zero-output evidence.
		sourceQuery := `WITH singles AS NOT MATERIALIZED (
 SELECT created_at,id,COALESCE(data->'payload'->>'localAcceptance','false')='true' AS local,
 CASE WHEN data->'payload'->>'writeCount' ~ '^[0-9]{1,4}$' THEN (data->'payload'->>'writeCount')::int ELSE 0 END AS writes
 FROM public.uns_stream_commit_receipt WHERE data->>'type'='programSourceCommit'
 AND COALESCE(data->'payload'->>'visibleRun','false')<>'true'
 AND data->'payload'->>'streamId'=? AND data->'payload'->>'versionId'=? AND created_at>=? AND created_at<?),
 receipts AS NOT MATERIALIZED (
 SELECT created_at,id,local,writes,(NOT local)::int AS commits,(NOT local AND writes=0)::int AS empty,
        CASE WHEN local THEN 0 ELSE writes END AS committed_writes,local::int AS local_inputs FROM singles
 UNION ALL
 SELECT created_at,'programSourceCommit:'||encode(substring(run_ids FROM 32*(input_count-1)+1 FOR 32),'hex'),
        outcomes[input_count]<0,CASE WHEN outcomes[input_count]<0 THEN -1-outcomes[input_count] ELSE outcomes[input_count] END,
        input_count-local_inputs,zero_outputs,committed_writes,local_inputs
 FROM public.uns_stream_batch_receipt WHERE input_count>0 AND stream_id=? AND version_id=? AND created_at>=? AND created_at<?),
 latest AS (SELECT created_at,writes,local FROM receipts ORDER BY created_at DESC,id DESC LIMIT 1)
 SELECT coalesce(sum(commits),0) AS commits,coalesce(sum(empty),0) AS empty,
        coalesce(sum(committed_writes),0) AS writes,coalesce(sum(local_inputs),0) AS local,
 COALESCE((SELECT created_at FROM latest),0) AS latest,
 COALESCE((SELECT writes FROM latest),0) AS latest_writes,
 COALESCE((SELECT local FROM latest),false) AS latest_local FROM receipts`
		var source struct {
			Commits, Empty, Writes, Local, Latest, LatestWrites int64
			LatestLocal                                         bool
		}
		if e = tx.Raw(sourceQuery, fmt.Sprint(id), fmt.Sprint(out.Stream.ActiveVersion), out.From, out.To, id, out.Stream.ActiveVersion, out.From, out.To).Scan(&source).Error; e != nil {
			return e
		}
		out.Evidence.CommitEvidenceRuns += source.Commits
		out.Evidence.ZeroOutputRuns += source.Empty
		out.Evidence.CommittedWrites += source.Writes
		out.Evidence.LocalAcceptedRuns += source.Local
		out.SourceCommittedAt, out.SourceWriteCount, out.SourceLocalAcceptance = source.Latest, source.LatestWrites, source.LatestLocal
		var latest StreamRun
		e = tx.Select(streamRunDiagnosticColumns).Where("stream_id=? AND version_id=? AND created_at>=? AND created_at<?", id, out.Stream.ActiveVersion, out.From, out.To).Order("created_at DESC,id DESC").Take(&latest).Error
		if errors.Is(e, gorm.ErrRecordNotFound) {
			return nil
		}
		if e == nil {
			out.Latest = &latest
		}
		return e
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	return out, err
}
