package repo

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

type StreamSampleSummary struct {
	ActiveVersion string `json:"activeVersion"`
	Reported      int    `json:"reported"`
	Abnormal      int    `json:"abnormal"`
	Missing       int    `json:"missing"`
	NotGood       int    `json:"notGood"`
}

type ExpectedStreamPoint struct {
	CollectionID string `json:"collectionId"`
	RecordID     string `json:"recordId"`
	Address      string `json:"address"`
}

// The alarm view includes historical members and rule targets. The overview
// only includes explicit bindings and writes from this Stream's active version.
// Keep the counts and page on a single snapshot, loading payloads only for the page.
const streamSamplePageSQL = `
WITH expected AS (
 SELECT x."collectionId" AS collection_id, x."recordId" AS id, x.address
 FROM jsonb_to_recordset(CAST(@points AS jsonb)) AS x("collectionId" text,"recordId" text,address text)
 UNION ALL
 SELECT collection_id,record_id,resource_ref FROM public.uns_stream_rollout_binding
 WHERE active AND stream_id=@stream AND version_id=@version
), targets AS (
 SELECT collection_id,id,min(address) AS address FROM expected
 WHERE collection_id IN @collections GROUP BY collection_id,id
), matched AS MATERIALIZED (
 SELECT coalesce(r.collection_id,t.collection_id) AS collection_id,coalesce(r.id,t.id) AS id,t.address,
        s.time, lower(trim(coalesce(s.quality,''))) AS quality
 FROM (SELECT collection_id,id,data FROM public.uns_record WHERE collection_id IN @collections AND deleted_at IS NULL) r
 FULL JOIN targets t USING (collection_id,id)
 LEFT JOIN LATERAL (
   SELECT time,quality FROM public.uns_sample
   WHERE collection_id=r.collection_id AND record_id=r.id AND stream_id=@sid AND epoch=@epoch
   ORDER BY time DESC LIMIT 1
 ) s ON true
 WHERE (s.time IS NOT NULL OR t.id IS NOT NULL)
 AND (@term = '' OR strpos(lower(concat_ws(chr(31),coalesce(r.id,t.id),t.address,r.data->>'name',r.data->>'title',
 r.data->>'displayName',r.data->>'tagCode',r.data->>'alias',r.data->>'address',r.data->>'nodeId')),lower(@term))>0)
), filtered AS (
 SELECT * FROM matched WHERE @status IN ('','all') OR (@status = 'missing' AND time IS NULL)
 OR (@status = 'abnormal' AND quality <> '' AND quality NOT LIKE 'good%')
 OR (@status = 'notGood' AND quality NOT LIKE 'good%')
), page AS (
 SELECT * FROM filtered ORDER BY collection_id,id LIMIT @limit OFFSET @offset
)
SELECT count(time) AS reported, count(*) FILTER (WHERE quality <> '' AND quality NOT LIKE 'good%') AS abnormal,
 count(*) FILTER (WHERE quality NOT LIKE 'good%') AS not_good,
 count(*)-count(time) AS missing, (SELECT count(*) FROM filtered) AS total,
 (SELECT jsonb_agg(jsonb_build_object('id',p.id,'collectionId',p.collection_id,
 'data',coalesce(r.data,jsonb_build_object('address',p.address))) ||
 CASE WHEN s.time IS NULL THEN '{}'::jsonb ELSE jsonb_build_object('latestSample',jsonb_build_object('data',s.data,'quality',s.quality,
 'time',floor(extract(epoch FROM s.time)*1000)::bigint)) END ORDER BY p.collection_id,p.id)
 FROM page p LEFT JOIN public.uns_record r ON r.collection_id=p.collection_id AND r.id=p.id AND r.deleted_at IS NULL
 LEFT JOIN public.uns_sample s ON s.collection_id=p.collection_id AND s.record_id=p.id AND s.time=p.time AND s.stream_id=@sid AND s.epoch=@epoch
 ) AS rows FROM matched`

func (r *UnsMetaRepo) StreamSamplePage(ctx context.Context, stream, version int64, collections []string, points []ExpectedStreamPoint, search, status string, page, size int) (*AlarmPointPage, error) {
	epoch := strconv.FormatInt(version, 10)
	result := &AlarmPointPage{List: []AlarmPoint{}, Page: page, Size: size, Summary: &StreamSampleSummary{ActiveVersion: epoch}}
	if len(collections) == 0 {
		return result, nil
	}
	if points == nil {
		points = []ExpectedStreamPoint{}
	}
	encoded, err := json.Marshal(points)
	if err != nil {
		return nil, err
	}
	var row struct {
		Reported, Abnormal, Missing, NotGood int
		Total                                int64
		Rows                                 json.RawMessage `gorm:"type:jsonb"`
	}
	bounded, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	err = r.db.WithContext(bounded).Raw(streamSamplePageSQL, map[string]any{
		"points": string(encoded), "stream": stream, "version": version, "collections": collections,
		"sid": strconv.FormatInt(stream, 10), "epoch": epoch, "term": strings.TrimSpace(search), "status": status, "limit": size, "offset": (page - 1) * size,
	}).Scan(&row).Error
	if err != nil {
		return nil, err
	}
	result.Total = row.Total
	result.Summary.NotGood = row.NotGood
	result.Summary.Reported, result.Summary.Abnormal, result.Summary.Missing = row.Reported, row.Abnormal, row.Missing
	if len(row.Rows) > 0 {
		if err = json.Unmarshal(row.Rows, &result.List); err != nil {
			return nil, err
		}
	}
	return result, nil
}
