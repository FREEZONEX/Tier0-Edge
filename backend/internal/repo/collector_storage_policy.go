package repo

const collectorTargetSQL = `SELECT m.target_collection_id
 FROM public.uns_storage_collection_mapping m
 JOIN public.uns_storage_policy p ON p.id='edge' AND p.center_id=m.center_id
 JOIN public.uns_meta c ON c.id=m.collection_id AND c.revision=m.source_revision
 WHERE m.target_revision>0 AND m.target_collection_id<>''
 AND c.kind='collection' AND c.deleted_at=0 AND c.mount_id IS NULL`

// ResolveCollectorStoragePolicy fills the target on a deferred collector
// registration only while its original connection epoch is still current.
// An already pinned target can be delivered through its archived connection.
func ResolveCollectorStoragePolicy(in any, policy CollectionStoragePolicy) (CollectionStoragePolicy, error) {
	if policy.Mode != "both" || policy.CenterID == "" || policy.CollectionID == "" {
		return policy, ErrStorageDefinitionPending
	}
	if policy.TargetCollectionID != "" {
		return policy, nil
	}
	var mapping struct{ TargetCollectionID string }
	err := GetUnsConn(in).Raw(collectorTargetSQL+`
		AND m.collection_id=? AND m.center_id=? AND p.destination_revision=?`,
		policy.CollectionID, policy.CenterID, policy.Revision).Scan(&mapping).Error
	if err != nil {
		return policy, err
	}
	if mapping.TargetCollectionID == "" {
		return policy, ErrStorageDefinitionPending
	}
	policy.TargetCollectionID = mapping.TargetCollectionID
	return policy, nil
}
