package repo

import (
	"time"

	"backend/internal/streamexec"
	"gorm.io/gorm"
)

// InsertFleetSamples uses a narrow Collection validation scope only for the
// authenticated Center writer and owner/superuser database login. Other roles
// retain the full per-row checks. FK, final NEW-key tombstones, first-write
// behavior and all remaining triggers always execute normally.
func InsertFleetSamples(tx *gorm.DB, rows []UnsSample) (map[SampleKey]bool, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	ctx := tx.Statement.Context
	writer, _ := ctx.Value(collectionReplicaWriterKey{}).(collectionReplicaWriter)
	collectionID := rows[0].CollectionID
	if writer.nodeID == "" || writer.collectionID != collectionID {
		return InsertSamples(tx, rows)
	}
	for _, row := range rows {
		if row.CollectionID != collectionID || row.SourceID != nil {
			return InsertSamples(tx, rows)
		}
	}
	started := time.Now()
	var capability struct{ Callable, RowSecurity bool }
	if err := tx.Raw(`SELECT COALESCE(pg_catalog.has_function_privilege(current_user,
  pg_catalog.to_regprocedure('public.begin_fleet_sample_insert(text,text)'),'EXECUTE'),false) AS callable,
  pg_catalog.row_security_active('public.uns_sample'::regclass) AS row_security`).Scan(&capability).Error; err != nil {
		return nil, err
	}
	writeRows := func() (map[SampleKey]bool, error) {
		if capability.RowSecurity {
			return insertSamplesOnConflict(tx, rows)
		}
		return InsertSamples(tx, rows)
	}
	if !capability.Callable {
		streamexec.ObservePhase(ctx, "fleet-center-db-validation", started, len(rows))
		return writeRows()
	}
	var scope struct{ PreviousScope *string }
	err := tx.Raw("SELECT public.begin_fleet_sample_insert(?,?) AS previous_scope", collectionID, writer.nodeID).Scan(&scope).Error
	streamexec.ObservePhase(ctx, "fleet-center-db-validation", started, len(rows))
	if err != nil {
		return nil, err
	}
	if scope.PreviousScope == nil {
		return writeRows()
	}
	keys, err := writeRows()
	if err != nil {
		return nil, err // enclosing transaction/savepoint restores the local scope
	}
	if err := tx.Exec("SELECT set_config('public.fleet_sample_collection', ?, true)", *scope.PreviousScope).Error; err != nil {
		return nil, err
	}
	return keys, nil
}
