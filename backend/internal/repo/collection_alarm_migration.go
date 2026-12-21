package repo

import (
	"context"
	"errors"
)

const collectionAlarmMigrationScope = "collection_alarm_center"

// MigrateCollectionAlarmCenter is invoked after Fleet Center role and license
// verification. It uses the same platform database as notification storage.
func (s *Store) MigrateCollectionAlarmCenter(ctx context.Context) error {
	if s == nil || s.commonDB == nil {
		return errors.New("collection alarm platform database is not initialized")
	}
	newer, err := preflightMigrationLedger(ctx, s.commonDB, collectionAlarmMigrationScope)
	if err != nil || newer {
		return err
	}
	return s.runVersionedMigrations(ctx, collectionAlarmMigrationScope, s.commonDB, "migrations/versions/"+collectionAlarmMigrationScope)
}
