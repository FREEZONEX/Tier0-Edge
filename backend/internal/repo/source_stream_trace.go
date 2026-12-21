package repo

import (
	"context"
	"strconv"
)

// A trace returns only execution metadata. Receipt-only Source commits do not
// have a Run, and a locally accepted remote write is not a verified commit.
type StreamTraceSample struct {
	ID              string `json:"id"`
	Kind            string `json:"kind"`
	EntryID         string `json:"entryId"`
	Status          string `json:"status"`
	At              int64  `json:"at"`
	CommittedWrites *int   `json:"committedWrites,omitempty"`
}

const StreamTracePageSize = 50

func (r *SourceStreamRepo) TraceSamples(ctx context.Context, streamID, versionID, from, until int64, seen []string, limit int) ([]StreamTraceSample, error) {
	if streamID <= 0 || versionID <= 0 || from <= 0 || from >= until || limit < 1 || limit > StreamTracePageSize {
		return nil, ErrInvalidArgument
	}
	// A transaction can commit after another sample with the same or a later
	// timestamp has already been read. Exclude the small, bounded set already
	// delivered instead of advancing a timestamp past uncommitted rows.
	// Each batch contains at least one member, sorted by Run ID. Reading the
	// first page plus the excluded prefix from each batch covers the result;
	// WITH TIES keeps concurrent commits in the same millisecond ordered.
	excluded := append([]string{""}, seen...)
	const query = `SELECT * FROM (
 (SELECT r.id, 'run' AS kind, r.entry_id, r.status, r.created_at AS at,
   CASE WHEN r.status='succeeded' AND r.summary->>'phase'='uns-commit' AND
      COALESCE(r.summary->>'commitScope','') <> 'localAcceptance' AND jsonb_typeof(r.summary->'targets')='array'
      AND NOT EXISTS (SELECT 1 FROM jsonb_array_elements(CASE WHEN jsonb_typeof(r.summary->'targets')='array' THEN r.summary->'targets' ELSE '[]'::jsonb END) t WHERE COALESCE(t->>'status','') <> 'succeeded')
     THEN jsonb_array_length(r.summary->'targets') END AS committed_writes
  FROM public.uns_stream_run r
  WHERE r.stream_id=? AND r.version_id=? AND r.created_at>=? AND r.created_at<? AND r.id NOT IN ?
    AND r.status IN ('succeeded','failed','partial-failure','unknown','result-unknown','dropped','canceled','rejected')
  ORDER BY r.created_at,r.id LIMIT ?)
 UNION ALL
 (SELECT id, 'receipt' AS kind, left(data->'payload'->>'entryId',128) AS entry_id,
   CASE WHEN data->'payload'->>'localAcceptance'='true' THEN 'localAccepted' ELSE 'succeeded' END AS status, created_at AS at,
   CASE WHEN COALESCE(data->'payload'->>'localAcceptance','false') <> 'true'
     AND data->'payload'->>'writeCount' ~ '^[0-9]{1,4}$' THEN (data->'payload'->>'writeCount')::int END AS committed_writes
  FROM public.uns_stream_commit_receipt
  WHERE data->>'type'='programSourceCommit' AND COALESCE(data->'payload'->>'visibleRun','false') <> 'true'
    AND data->'payload'->>'streamId'=? AND data->'payload'->>'versionId'=?
    AND created_at>=? AND created_at<? AND id NOT IN ?
  ORDER BY created_at,id LIMIT ?)
 UNION ALL
 (SELECT ids.id, 'receipt' AS kind,b.entry_id,CASE WHEN b.outcomes[i]<0 THEN 'localAccepted' ELSE 'succeeded' END,
         b.created_at AS at, CASE WHEN b.outcomes[i]>=0 THEN b.outcomes[i]::int END
  FROM (SELECT created_at,entry_id,run_ids,outcomes,input_count FROM public.uns_stream_batch_receipt
        WHERE input_count>0 AND stream_id=? AND version_id=? AND created_at>=? AND created_at<?
        ORDER BY created_at FETCH FIRST ? ROWS WITH TIES) AS b
  CROSS JOIN LATERAL generate_series(1,least(b.input_count,?)) AS member(i)
  CROSS JOIN LATERAL (SELECT 'programSourceCommit:'||encode(substring(b.run_ids FROM 32*(i-1)+1 FOR 32),'hex') AS id) ids
  WHERE ids.id NOT IN ? ORDER BY b.created_at,ids.id LIMIT ?)
) samples ORDER BY at,id LIMIT ?`
	samples := []StreamTraceSample{}
	err := r.db.WithContext(ctx).Raw(query, streamID, versionID, from, until, excluded, limit,
		strconv.FormatInt(streamID, 10), strconv.FormatInt(versionID, 10), from, until, excluded, limit,
		streamID, versionID, from, until, len(seen)+limit, len(seen)+limit, excluded, limit, limit).Scan(&samples).Error
	return samples, err
}
