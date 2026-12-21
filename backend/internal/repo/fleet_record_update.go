package repo

import "gorm.io/gorm"

// WithFleetRecordUpdateScope caches only Collection mount/routing validation for
// an authenticated fixed-schema mixed sequence. Ordinary and non-owner writers
// retain all original row guards, including when the optional entry is absent.
// The caller must roll back the enclosing transaction/savepoint on any error.
func WithFleetRecordUpdateScope(tx *gorm.DB, collectionID string, write func() error) error {
	writer, _ := tx.Statement.Context.Value(collectionReplicaWriterKey{}).(collectionReplicaWriter)
	if writer.nodeID == "" || writer.collectionID != collectionID {
		return write()
	}
	var callable bool
	if err := tx.Raw(`SELECT COALESCE(pg_catalog.has_function_privilege(current_user,
 pg_catalog.to_regprocedure('public.begin_fleet_record_updates(text,text)'),'EXECUTE'),false)`).Scan(&callable).Error; err != nil {
		return err
	}
	if !callable {
		return write()
	}
	var scope struct{ Previous *string }
	if err := tx.Raw("SELECT public.begin_fleet_record_updates(?,?) AS previous", collectionID, writer.nodeID).Scan(&scope).Error; err != nil {
		return err
	}
	if err := write(); err != nil {
		return err
	}
	if scope.Previous == nil {
		return nil
	}
	return tx.Exec("SELECT set_config('public.fleet_record_collection',?,true)", *scope.Previous).Error
}
