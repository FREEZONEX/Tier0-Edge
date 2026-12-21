package repo

import (
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"gorm.io/gorm"
)

// ReplicaSampleCopySavepoint belongs to the authenticated receiver's existing
// failure-isolation boundary. Ordinary Sample writers keep their own helper.
const ReplicaSampleCopySavepoint = "fleet_sample_append_points"

// InsertReplicaSamplesInSavepoint shares the caller's already-open savepoint.
// COPY conflicts/suppression roll back to that same boundary before the normal
// first-value INSERT fallback; other failures are rolled back by the caller.
func InsertReplicaSamplesInSavepoint(tx *gorm.DB, samples []UnsSample) (map[SampleKey]bool, error) {
	if len(samples) == 0 {
		return nil, nil
	}
	connection, pinned := tx.Statement.Context.Value(sampleConnectionKey{}).(sampleConnection)
	if !pinned || connection.tx != tx.Statement.ConnPool {
		return nil, ErrInvalidArgument
	}
	var copied int64
	err := connection.conn.Raw(func(driverConnection any) error {
		driver, ok := driverConnection.(*stdlib.Conn)
		if !ok {
			return fmt.Errorf("replica Sample COPY requires the PostgreSQL pgx connection")
		}
		var err error
		copied, err = driver.Conn().CopyFrom(tx.Statement.Context, pgx.Identifier{"public", "uns_sample"},
			[]string{"binding_id", "source_id", "stream_id", "epoch", "seq", "producer_id", "collection_id", "record_id", "time", "received_at", "data", "quality"},
			pgx.CopyFromSlice(len(samples), func(i int) ([]any, error) {
				s := samples[i]
				return []any{s.BindingID, s.SourceID, s.StreamID, s.Epoch, s.Seq, s.ProducerID, s.CollectionID, s.RecordID, s.Time, s.ReceivedAt, s.Data, s.Quality}, nil
			}))
		return err
	})
	if err == nil && copied == int64(len(samples)) {
		return nil, nil
	}
	if err != nil {
		var conflict *pgconn.PgError
		if !errors.As(err, &conflict) || conflict.Code != "23505" || !samplePrimaryKeyName.MatchString(conflict.ConstraintName) {
			return nil, err
		}
	}
	if err := tx.Exec("ROLLBACK TO SAVEPOINT " + ReplicaSampleCopySavepoint).Error; err != nil {
		return nil, err
	}
	return insertSamplesOnConflict(tx, samples)
}
