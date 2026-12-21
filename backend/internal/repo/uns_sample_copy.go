package repo

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"

	"backend/internal/streamexec"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"gorm.io/gorm"
)

type sampleConnectionKey struct{}
type samplePostCommitKey struct{}

type sampleConnection struct {
	conn *sql.Conn
	tx   gorm.ConnPool
}

func (r *UnsMetaRepo) SampleWriteTransaction(ctx context.Context, write func(*gorm.DB) error, options ...*sql.TxOptions) error {
	if _, inside := r.db.Statement.ConnPool.(gorm.TxCommitter); inside {
		return normalizeUnsMetaWriteError(MetadataEventTransaction(ctx, r.db, write, options...))
	}
	var publish func()
	ctx = context.WithValue(ctx, samplePostCommitKey{}, &publish)
	err := r.db.WithContext(ctx).Connection(func(connection *gorm.DB) error {
		conn := connection.Statement.ConnPool.(*sql.Conn)
		return normalizeUnsMetaWriteError(MetadataEventTransaction(ctx, connection, func(tx *gorm.DB) error {
			pinned := sampleConnection{conn: conn, tx: tx.Statement.ConnPool}
			return write(tx.WithContext(context.WithValue(tx.Statement.Context, sampleConnectionKey{}, pinned)))
		}, options...))
	})
	// Return the pinned COPY connection before waiting for post-commit
	// publication. The caller still observes the same publication boundary.
	if err == nil && publish != nil {
		publish()
	}
	return err
}

type SampleKey struct {
	CollectionID string
	RecordID     string
	Millis       int64
}

func (s UnsSample) Key() SampleKey {
	return SampleKey{s.CollectionID, s.RecordID, s.Time.UnixMilli()}
}

// Timescale prefixes propagated constraints with the chunk and constraint IDs.
var samplePrimaryKeyName = regexp.MustCompile(`^(?:[0-9]+_[0-9]+_)?uns_sample_pkey$`)

// InsertSamples returns the inserted keys on the conflict path. A nil map
// means that the entire input was inserted by COPY. The caller can stage
// notifications for only those inputs that actually created a row.
func InsertSamples(tx *gorm.DB, samples []UnsSample) (map[SampleKey]bool, error) {
	return insertSamplesWithStorageBinding(tx, samples, "")
}

func insertSamplesWithStorageBinding(tx *gorm.DB, samples []UnsSample, bindingID string) (map[SampleKey]bool, error) {
	if len(samples) == 0 {
		return nil, nil
	}
	if _, ok := tx.Statement.ConnPool.(gorm.TxCommitter); !ok {
		return nil, ErrInvalidArgument
	}
	if inserted, handled, err := insertCollectorSampleBatch(tx, samples, bindingID); handled || err != nil {
		if err != nil || len(inserted) == len(samples) {
			return nil, err
		}
		keys := make(map[SampleKey]bool, len(inserted))
		for _, row := range inserted {
			keys[SampleKey{samples[0].CollectionID, row.RecordID, row.Millis}] = true
		}
		return keys, nil
	}
	return insertSamplesWithStorageBindingFallback(tx, samples, bindingID)
}

func insertSamplesWithStorageBindingFallback(tx *gorm.DB, samples []UnsSample, bindingID string) (map[SampleKey]bool, error) {
	columns := []string{"binding_id", "source_id", "stream_id", "epoch", "seq", "producer_id", "collection_id", "record_id", "time", "received_at", "data", "quality"}
	if bindingID != "" {
		columns = append(columns, "edge_storage_binding_id")
	}
	copied, err := copyProgramRows(tx, "uns_sample", columns,
		len(samples), func(i int) ([]any, error) {
			s := samples[i]
			values := []any{s.BindingID, s.SourceID, s.StreamID, s.Epoch, s.Seq, s.ProducerID, s.CollectionID, s.RecordID, s.Time, s.ReceivedAt, s.Data, s.Quality}
			if bindingID != "" {
				values = append(values, bindingID)
			}
			return values, nil
		}, samplePrimaryKeyName.MatchString, true)
	if err != nil || copied {
		if copied {
			streamexec.ObservePhase(tx.Statement.Context, "collector-sample-copy-success", time.Now(), len(samples))
		}
		return nil, err
	}
	streamexec.ObservePhase(tx.Statement.Context, "collector-sample-copy-fallback", time.Now(), len(samples))
	return insertSamplesOnConflict(tx, samples, bindingID)
}

// InsertPrelockedSampleBatch moves the ordinary INSERT guards to the batch
// boundary when the database can prove the entire parent and time range. The
// database keeps the normal triggers active for any unrecognized scope.
func InsertPrelockedSampleBatch(tx *gorm.DB, samples []UnsSample) (map[SampleKey]bool, error) {
	connection, pinned := tx.Statement.Context.Value(sampleConnectionKey{}).(sampleConnection)
	if len(samples) < 2 || !pinned || connection.tx != tx.Statement.ConnPool {
		return InsertSamples(tx, samples)
	}
	first := samples[0]
	minTime, maxTime := first.Time, first.Time
	for _, row := range samples {
		if row.CollectionID != first.CollectionID || row.RecordID != first.RecordID || row.SourceID != nil {
			return InsertSamples(tx, samples)
		}
		if row.Time.Before(minTime) {
			minTime = row.Time
		}
		if row.Time.After(maxTime) {
			maxTime = row.Time
		}
	}
	var enabled bool
	if err := tx.Raw(`SELECT public.begin_local_sample_append_batch(?,?,?,?)`, first.CollectionID, first.RecordID,
		minTime, maxTime).Scan(&enabled).Error; err != nil {
		return nil, err
	}
	keys, err := InsertSamples(tx, samples)
	if err != nil || !enabled {
		return keys, err
	}
	// On failure the enclosing transaction or speculative savepoint rolls the
	// scope back. Successful appends close it before any further SQL writes.
	return keys, tx.Exec(`SELECT public.end_local_sample_append_batch()`).Error
}

// Roll back known identity conflicts and suppressed Sample replays so the
// caller can identify exactly which inputs were inserted.
func copyProgramRows(tx *gorm.DB, table string, columns []string, count int, row func(int) ([]any, error), primaryKey func(string) bool, allowSkipped bool) (bool, error) {
	ctx := tx.Statement.Context
	connection, pinned := ctx.Value(sampleConnectionKey{}).(sampleConnection)
	if !pinned || connection.tx != tx.Statement.ConnPool || count < 2 {
		return false, nil
	}
	if err := tx.Exec("SAVEPOINT uns_program_copy").Error; err != nil {
		return false, err
	}
	var copied int64
	err := connection.conn.Raw(func(driverConnection any) error {
		driver, ok := driverConnection.(*stdlib.Conn)
		if !ok {
			return fmt.Errorf("COPY requires the PostgreSQL pgx connection")
		}
		var err error
		copied, err = driver.Conn().CopyFrom(ctx, pgx.Identifier{"public", table}, columns, pgx.CopyFromSlice(count, row))
		return err
	})
	if err == nil {
		if copied == int64(count) {
			return true, tx.Exec("RELEASE SAVEPOINT uns_program_copy").Error
		}
		if !allowSkipped {
			return false, fmt.Errorf("%s COPY inserted %d of %d rows", table, copied, count)
		}
	} else {
		var conflict *pgconn.PgError
		if !errors.As(err, &conflict) || conflict.Code != "23505" || !primaryKey(conflict.ConstraintName) {
			return false, err
		}
	}
	if err := tx.Exec("ROLLBACK TO SAVEPOINT uns_program_copy").Error; err != nil {
		return false, err
	}
	return false, tx.Exec("RELEASE SAVEPOINT uns_program_copy").Error
}

func insertSamplesOnConflict(tx *gorm.DB, samples []UnsSample, bindingIDs ...string) (map[SampleKey]bool, error) {
	if len(bindingIDs) > 1 {
		return nil, ErrInvalidArgument
	}
	bindingID := ""
	if len(bindingIDs) == 1 {
		bindingID = bindingIDs[0]
	}
	type input struct {
		UnsSample
		Time       time.Time `json:"time"`
		ReceivedAt time.Time `json:"receivedAt"`
	}
	rows := make([]input, len(samples))
	for i, sample := range samples {
		rows[i] = input{sample, sample.Time, sample.ReceivedAt}
	}
	payload, err := json.Marshal(rows)
	if err != nil {
		return nil, err
	}
	var inserted []UnsSample
	err = tx.Raw(`
		INSERT INTO public.uns_sample
			(binding_id,source_id,stream_id,epoch,seq,producer_id,collection_id,record_id,time,received_at,data,quality,edge_storage_binding_id)
		SELECT COALESCE("bindingId",''),"sourceId",COALESCE("streamId",''),COALESCE(epoch,''),
			COALESCE(seq,0),COALESCE("producerId",''),"collectionId","recordId",time,"receivedAt",data,quality,NULLIF(?, '')::uuid
		FROM jsonb_to_recordset(CAST(? AS jsonb)) AS sample(
			"bindingId" text,"sourceId" text,"streamId" text,epoch text,seq bigint,"producerId" text,
			"collectionId" text,"recordId" text,time timestamptz,"receivedAt" timestamptz,data jsonb,quality text)
		ON CONFLICT (collection_id,record_id,time) DO NOTHING
		RETURNING collection_id, record_id, time`, bindingID, string(payload)).Scan(&inserted).Error
	if err != nil {
		return nil, err
	}
	keys := make(map[SampleKey]bool, len(inserted))
	for _, row := range inserted {
		keys[row.Key()] = true
	}
	return keys, nil
}

// PriorSampleKeys checks only the keys of a cold-start replay. The receive
// cutoff excludes the concurrent storage subscriber's new writes. This is a
// plain snapshot read, with no row locks or reservation of sample receipts.
func (r *UnsMetaRepo) PriorSampleKeys(ctx context.Context, keys []SampleKey, before int64) (map[SampleKey]bool, error) {
	if len(keys) == 0 || before <= 0 {
		return nil, ErrInvalidArgument
	}
	payload, err := json.Marshal(keys)
	if err != nil {
		return nil, err
	}
	var rows []UnsSample
	err = r.db.WithContext(ctx).Raw(`
        SELECT s.collection_id,s.record_id,s.time
        FROM jsonb_to_recordset(CAST(? AS jsonb)) AS k("CollectionID" text,"RecordID" text,"Millis" bigint)
        JOIN public.uns_sample s ON s.collection_id=k."CollectionID" AND s.record_id=k."RecordID"
          AND s.time=to_timestamp(k."Millis"/1000.0)
        WHERE s.received_at < ?`, string(payload), time.UnixMilli(before)).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	result := make(map[SampleKey]bool, len(rows))
	for _, row := range rows {
		result[row.Key()] = true
	}
	return result, nil
}
