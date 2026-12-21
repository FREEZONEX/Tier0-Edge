package unsmeta

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strconv"
	"sync/atomic"
	"time"

	"backend/internal/repo"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// SOURCE_STREAM_MIRROR_WINDOW is an explicit override. Normally only a
// Collection with a locally registered Center uses durable windows.
const mirrorWindowEnv = "SOURCE_STREAM_MIRROR_WINDOW"

var mirrorWindowCenter atomic.Value

func SetCollectionStorageWindowCenter(centerID string) {
	mirrorWindowCenter.Store(centerID)
}

func mirrorWindowEnabled(centerID string) bool {
	switch os.Getenv(mirrorWindowEnv) {
	case "0", "false":
		return false
	case "1", "true":
		return true
	default:
		registered, _ := mirrorWindowCenter.Load().(string)
		return registered != "" && registered == centerID
	}
}

// CollectionStorageWindowSample identifies one mirrored Sample inside a window
// intent. Only the identity travels; the Sample body is read back from the
// committed local row so the intent stays small.
type CollectionStorageWindowSample struct {
	RecordID   string `json:"recordId"`
	Time       int64  `json:"time"`
	Quality    string `json:"quality,omitempty"`
	Generation string `json:"generation,omitempty"`
}

// CollectionStorageWindow is the durable intent staged inside the ingest window.
// Its Sample pages are frozen for batch delivery after the window commits.
type CollectionStorageWindow struct {
	Policy        repo.CollectionStoragePolicy    `json:"policy"`
	Samples       []CollectionStorageWindowSample `json:"samples"`
	Generation    string                          `json:"generation,omitempty"`
	SourceBinding string                          `json:"sourceBinding,omitempty"`
}

func (w CollectionStorageWindow) validate() error {
	p := w.Policy
	if p.CollectionID == "" || p.TargetCollectionID == "" || p.CenterID == "" || p.Revision < 1 {
		return repo.ErrStorageDefinitionPending
	}
	if p.Mode != "both" && p.Mode != "center" {
		return ErrInvalid
	}
	if len(w.Samples) == 0 || len(w.Samples) > int(repo.MaxCollectionStorageWindowSamples) {
		return ErrInvalid
	}
	for _, sample := range w.Samples {
		if !ValidID(sample.RecordID) || sample.Time <= 0 {
			return ErrInvalid
		}
	}
	return nil
}

// stageCollectionStorageWindow writes the whole mirrored window as one intent in
// the caller's transaction; the expander creates any per-Sample queue rows.
func stageCollectionStorageWindow(ctx context.Context, tx *gorm.DB, p repo.CollectionStoragePolicy, samples []SampleInput) error {
	body := make([]byte, 0, len(samples)*48+len(p.CollectionID)+256)
	policy, err := json.Marshal(p)
	if err != nil {
		return err
	}
	body = append(body, `{"policy":`...)
	body = append(body, policy...)
	var generation string
	if err := tx.Raw(`SELECT pg_current_xact_id()::text`).Scan(&generation).Error; err != nil {
		return err
	}
	body = append(body, `,"generation":`...)
	encodedGeneration, err := json.Marshal(generation)
	if err != nil {
		return err
	}
	body = append(body, encodedGeneration...)
	body = append(body, `,"samples":[`...)
	for i, sample := range samples {
		if i > 0 {
			body = append(body, ',')
		}
		body = append(body, `{"recordId":`...)
		id, err := json.Marshal(sample.RecordID)
		if err != nil {
			return err
		}
		body = append(body, id...)
		body = append(body, `,"time":`...)
		body = strconv.AppendInt(body, sample.Time, 10)
		if sample.Quality != "" {
			quality, err := json.Marshal(sample.Quality)
			if err != nil {
				return err
			}
			body = append(body, `,"quality":`...)
			body = append(body, quality...)
		}
		body = append(body, '}')
	}
	body = append(body, `]}`...)
	// Read only the freshly committed-to-this-transaction keys. PostgreSQL's
	// normalized number/whitespace expansion can greatly exceed the input JSON;
	// pending queue accounting itself never revisits any JSON payload or Sample.
	var sampleBytes int64
	if err := tx.Raw(`SELECT COALESCE(sum(CASE WHEN octet_length(s.data::text)<=? THEN octet_length(s.data::text) ELSE 0 END),0)
	 FROM jsonb_to_recordset(?::jsonb->'samples') AS k("recordId" text,"time" bigint)
	 JOIN public.uns_sample s ON s.collection_id=? AND s.record_id=k."recordId"
	 AND s.time=TIMESTAMPTZ 'epoch'+k."time"*interval '1 millisecond'
	 AND s.edge_retention_generation::text=?`, 2*repo.MaxCollectionStorageValueBytes, string(body), p.CollectionID, generation).Scan(&sampleBytes).Error; err != nil {
		return err
	}
	usage := repo.FleetQueueUsage{
		Events: int64(len(samples)),
		Bytes:  int64(len(body)) + sampleBytes + int64(len(samples))*repo.CollectionStorageWindowSampleAllowance,
	}
	return repo.EnqueueCollectionStorageUploadWindow(ctx, tx, p.CollectionID, uuid.NewString(), body, usage)
}

// ExpandCollectionStorageWindow writes the per-Sample deliveries of one committed
// window. Both the deliveries and their identities come from the local Sample rows,
// so a replay after a crash reuses the same event identities and never duplicates
// or drops a Sample.
func ExpandCollectionStorageWindow(ctx context.Context, w CollectionStorageWindow) error {
	if err := w.validate(); err != nil {
		return err
	}
	encoded, err := windowSampleData(ctx, w)
	if err != nil {
		return err
	}
	events := make([]repo.OutboxEvent, 0, len(w.Samples))
	seen := make(map[repo.SampleKey]struct{}, len(w.Samples))
	for i, sample := range w.Samples {
		key := repo.SampleKey{CollectionID: w.Policy.CollectionID, RecordID: sample.RecordID, Millis: sample.Time}
		if _, duplicate := seen[key]; duplicate {
			continue
		}
		seen[key] = struct{}{}
		event, err := collectionStorageSampleEventPrepared(w.Policy, sample, encoded[i])
		if err != nil {
			return err
		}
		events = append(events, event)
	}
	return repo.NewUnsMetaRepo(ctx).SampleWriteTransaction(ctx, func(tx *gorm.DB) error {
		if err := enqueueCollectionStorageEvents(ctx, tx, w.Policy, events, false); err != nil {
			return err
		}
		ids := make([]string, 0, len(events))
		for _, event := range events {
			ids = append(ids, event.EventID)
		}
		return repo.BindStoredEdgeSampleRetentionDeliveries(ctx, tx, ids, w.Generation)
	})
}

// collectionStorageSampleEventPrepared mirrors IngestValue's wire shape while
// embedding the Sample body read back from storage, so a large sample number is
// never re-encoded through a float64.
func collectionStorageSampleEventPrepared(p repo.CollectionStoragePolicy, sample CollectionStorageWindowSample, encoded []byte) (repo.OutboxEvent, error) {
	// JSONB adds at most one space after each comma/colon. A body beyond twice
	// the wire limit cannot fit even after removing those spaces. Keep this
	// cheap bound before constructing a rare expanded value.
	if len(encoded) == 0 || len(encoded) > 2*repo.MaxCollectionStorageValueBytes {
		return repo.OutboxEvent{}, ErrData
	}
	key := "sample/" + sample.RecordID + "/" + strconv.FormatInt(sample.Time, 10)
	eventID := collectionStorageEventID(p.CollectionID, key)
	value := make([]byte, 0, len(encoded)+96)
	value = append(value, `{"recordId":`...)
	id, err := json.Marshal(sample.RecordID)
	if err != nil {
		return repo.OutboxEvent{}, err
	}
	value = append(value, id...)
	value = append(value, `,"record":null,"sample":`...)
	value = append(value, encoded...)
	value = append(value, `,"time":`...)
	value = strconv.AppendInt(value, sample.Time, 10)
	if sample.Quality != "" {
		quality, err := json.Marshal(sample.Quality)
		if err != nil {
			return repo.OutboxEvent{}, err
		}
		value = append(value, `,"quality":`...)
		value = append(value, quality...)
	}
	value = append(value, '}')
	if len(value) > repo.MaxCollectionStorageValueBytes {
		// Only a boundary value pays for compaction. Normal mirrored Samples
		// keep the existing encoding path and exact numeric representation.
		var compact bytes.Buffer
		if err := json.Compact(&compact, value); err != nil {
			return repo.OutboxEvent{}, ErrData
		}
		value = compact.Bytes()
		if len(value) > repo.MaxCollectionStorageValueBytes {
			return repo.OutboxEvent{}, ErrData
		}
	}
	payload, err := json.Marshal(repo.CollectionStorageDelivery{EventID: eventID, Policy: p, Kind: "sample", Value: value})
	if err != nil {
		return repo.OutboxEvent{}, err
	}
	return repo.OutboxEvent{
		EventID:       eventID,
		EventType:     repo.CollectionStorageEvent,
		AggregateType: "collection",
		AggregateID:   collectionStorageOrderID(p),
		Payload:       payload,
	}, nil
}

type windowSampleRow struct {
	RecordID string          `gorm:"column:record_id"`
	Time     time.Time       `gorm:"column:time"`
	Data     json.RawMessage `gorm:"column:data"`
}

var errWindowSampleMissing = errors.New("mirrored window Sample is no longer stored locally")

var ErrCollectionStorageWindowSampleMissing = errWindowSampleMissing

func windowSampleData(ctx context.Context, w CollectionStorageWindow) ([][]byte, error) {
	return windowSampleDataBounded(ctx, w, 0)
}

func windowSampleDataBounded(ctx context.Context, w CollectionStorageWindow, maxBytes int) ([][]byte, error) {
	keys, err := json.Marshal(w.Samples)
	if err != nil {
		return nil, err
	}
	var rows []windowSampleRow
	err = repo.GetUnsConn(ctx).WithContext(ctx).Raw(`
		SELECT s.record_id, s.time, CASE WHEN ?>0 AND octet_length(s.data::text)>? THEN NULL ELSE s.data END AS data
		FROM jsonb_to_recordset(CAST(? AS jsonb)) AS k("recordId" text, "time" bigint)
		JOIN public.uns_sample s ON s.collection_id=? AND s.record_id=k."recordId"
		 AND s.time = 'epoch'::timestamptz + (k."time" || ' milliseconds')::interval
		 AND (?='' OR s.edge_retention_generation::text=?)`,
		maxBytes, maxBytes, string(keys), w.Policy.CollectionID, w.Generation, w.Generation).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	byKey := make(map[repo.SampleKey]json.RawMessage, len(rows))
	for _, row := range rows {
		if len(row.Data) == 0 {
			return nil, ErrData
		}
		byKey[repo.SampleKey{CollectionID: w.Policy.CollectionID, RecordID: row.RecordID, Millis: row.Time.UnixMilli()}] = row.Data
	}
	encoded := make([][]byte, len(w.Samples))
	for i, sample := range w.Samples {
		key := repo.SampleKey{CollectionID: w.Policy.CollectionID, RecordID: sample.RecordID, Millis: sample.Time}
		data, ok := byKey[key]
		if !ok {
			return nil, errWindowSampleMissing
		}
		encoded[i] = data
	}
	return encoded, nil
}

// CollectionStorageWindowPage reads only a bounded original identity slice.
// Callers persist the returned body before sending it, so retries never reread
// a changed source or rebuild a previously submitted batch.
func CollectionStorageWindowPage(ctx context.Context, w CollectionStorageWindow, offset, limit int) ([]json.RawMessage, error) {
	if err := w.validate(); err != nil {
		return nil, err
	}
	if offset < 0 || offset >= len(w.Samples) || limit <= 0 || limit > repo.MaxCollectionStorageSampleBatch {
		return nil, repo.ErrInvalidArgument
	}
	w.Samples = w.Samples[offset:min(offset+limit, len(w.Samples))]
	keys, err := json.Marshal(w.Samples)
	if err != nil {
		return nil, err
	}
	var rows []struct {
		Data          json.RawMessage
		Present, Fits bool
	}
	err = repo.GetUnsConn(ctx).WithContext(ctx).Raw(`WITH identities AS MATERIALIZED (
	 SELECT v->>'recordId' AS record_id,(v->>'time')::bigint AS millis,ordinality AS position,
	 COALESCE(NULLIF(v->>'generation',''),NULLIF(?,'')) AS generation
	 FROM jsonb_array_elements(?::jsonb) WITH ORDINALITY AS input(v,ordinality)
	), observed AS MATERIALIZED (
	 SELECT k.position,s.record_id IS NOT NULL AS present,octet_length(s.data::text) AS bytes,s.data
	 FROM identities k LEFT JOIN public.uns_sample s ON s.collection_id=? AND s.record_id=k.record_id
	 AND s.time=TIMESTAMPTZ 'epoch'+k.millis*interval '1 millisecond'
	 AND (k.generation IS NULL OR s.edge_retention_generation::text=k.generation)
	), sized AS (
	 SELECT position,present,data,
	  (bytes<=? AND sum(COALESCE(bytes,0)) OVER(ORDER BY position ROWS UNBOUNDED PRECEDING)<=8388608) AS fits
	 FROM observed
	)
	SELECT present,fits,CASE WHEN fits THEN data END AS data
	FROM sized ORDER BY position`, w.Generation, string(keys), w.Policy.CollectionID,
		2*repo.MaxCollectionStorageValueBytes).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	result := make([]json.RawMessage, 0, len(rows))
	for i := range rows {
		if !rows[i].Present {
			if len(result) > 0 {
				break
			}
			return nil, errWindowSampleMissing
		}
		if !rows[i].Fits {
			if len(result) == 0 {
				return nil, ErrData
			}
			break
		}
		result = append(result, rows[i].Data)
	}
	return result, nil
}
