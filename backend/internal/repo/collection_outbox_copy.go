package repo

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
)

// EnqueueSampleStorageOutboxBatch inserts new Sample deliveries on the
// transaction that wrote their local rows. A conflicting event aborts the
// transaction so the caller can reread and compare the existing payload.
func (r *OutboxRepo) EnqueueSampleStorageOutboxBatch(ctx context.Context, events []OutboxEvent) error {
	tx := r.db.Statement
	connection, pinned := tx.Context.Value(sampleConnectionKey{}).(sampleConnection)
	if len(events) < 2 || !pinned || connection.tx != tx.ConnPool {
		return r.EnqueueOutboxBatch(ctx, events)
	}
	if r.table != "uns_collection_storage_outbox" {
		return ErrInvalidArgument
	}

	admission, err := r.collectionStorageAdmission(ctx)
	if err != nil {
		return err
	}
	db := r.db.WithContext(ctx)
	if err := db.Exec("SAVEPOINT collection_sample_outbox_copy").Error; err != nil {
		return err
	}
	err = connection.conn.Raw(func(driverConnection any) error {
		driver, ok := driverConnection.(*stdlib.Conn)
		if !ok {
			return fmt.Errorf("Collection storage outbox COPY requires the PostgreSQL pgx connection")
		}
		count, err := driver.Conn().CopyFrom(ctx, pgx.Identifier{"public", "uns_collection_storage_outbox"},
			[]string{"event_id", "event_type", "aggregate_type", "aggregate_id", "payload", "next_retry_time", "release_at_ms", "upload_policy_revision", "created_time", "updated_time"},
			pgx.CopyFromSlice(len(events), func(i int) ([]any, error) {
				event := events[i]
				releaseAt := int64(0)
				var revision *int64
				if event.EventType == CollectionStorageEvent {
					releaseAt, revision = admission.ReleaseAtMS, admission.UploadPolicyRevision
				}
				return []any{event.EventID, event.EventType, event.AggregateType, event.AggregateID, event.Payload,
					admission.NextRetryTime, releaseAt, revision, admission.At, admission.At}, nil
			}))
		if err == nil && count != int64(len(events)) {
			return fmt.Errorf("Collection storage outbox COPY inserted %d of %d rows", count, len(events))
		}
		return err
	})
	if err == nil {
		return db.Exec("RELEASE SAVEPOINT collection_sample_outbox_copy").Error
	}
	var pgError *pgconn.PgError
	if !errors.As(err, &pgError) || pgError.Code != "0A000" {
		return err
	}
	// PostgreSQL requires INSERT when row-level security applies to the role.
	if err := db.Exec("ROLLBACK TO SAVEPOINT collection_sample_outbox_copy").Error; err != nil {
		return err
	}
	if err := db.Exec("RELEASE SAVEPOINT collection_sample_outbox_copy").Error; err != nil {
		return err
	}
	return r.EnqueueOutboxBatch(ctx, events)
}
