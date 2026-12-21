package repo

import "gorm.io/gorm"

// Admit the intent and its owner association together. An existing Run never
// inserts a new association or changes its original owner or lineage.
func insertOwnedProgramRun(tx *gorm.DB, item StreamRun, binding programRunOwner) (bool, error) {
	if binding.RunID != item.ID {
		return false, ErrInvalidArgument
	}
	var sourceID any
	if item.SourceID != 0 {
		sourceID = item.SourceID
	}
	var result struct {
		ID    string
		Bound bool
	}
	q := tx.Raw(`WITH admitted AS (
		INSERT INTO public.uns_stream_run
			(id,source_id,stream_id,version_id,entry_id,model,status,message_id,summary,duration_ms,created_at,input_received_at,input_resource_ref,rollout_binding_identity)
		VALUES (?,?,?,?,?,?,?,?,?::jsonb,?,?,?,?,?) ON CONFLICT DO NOTHING RETURNING id
	), associated AS (
		INSERT INTO public.uns_stream_run_owner(run_id,owner_id,lineage)
		SELECT id,?::uuid,?::jsonb FROM admitted RETURNING run_id
	)
	SELECT admitted.id,EXISTS(SELECT 1 FROM associated WHERE run_id=admitted.id) AS bound
	FROM admitted`, item.ID, sourceID, item.StreamID, item.VersionID, item.EntryID,
		item.Model, item.Status, item.MessageID, item.Summary, item.DurationMs, item.CreatedAt, item.InputReceivedAt, item.InputResourceRef, item.RolloutBindingIdentity,
		binding.OwnerID, binding.Lineage).Scan(&result)
	if q.Error != nil {
		return false, q.Error
	}
	if q.RowsAffected == 0 {
		return false, nil
	}
	if q.RowsAffected != 1 || result.ID != item.ID || !result.Bound {
		return false, ErrConflict
	}
	return true, nil
}
