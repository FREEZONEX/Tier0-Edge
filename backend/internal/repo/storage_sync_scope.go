package repo

import (
	"errors"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Selection is the opt-in scope for Collection replication. Accepted outbox
// deliveries retain the destination captured in their payload.
type StorageSyncScope struct {
	ID            string   `gorm:"primaryKey" json:"-"`
	Mode          string   `gorm:"column:scope_mode" json:"mode"`
	CollectionIDs []string `gorm:"serializer:json;type:jsonb" json:"collectionIds"`
	Revision      int64    `gorm:"column:scope_revision" json:"revision"`
}

func (StorageSyncScope) TableName() string { return "uns_storage_policy" }
func CollectionSyncScope(in any) (StorageSyncScope, error) {
	p := StorageSyncScope{ID: "edge", Mode: "selected", CollectionIDs: []string{}}
	err := GetUnsConn(in).Where("id=? AND scope_mode IS NOT NULL", "edge").Take(&p).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		err = nil
	}
	return p, err
}

func SaveStorageSyncScope(in any, scope StorageSyncScope) error {
	return GetUnsConn(in).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "id"}},
		DoUpdates: clause.AssignmentColumns([]string{"scope_mode", "collection_ids", "scope_revision"}),
	}).Create(&scope).Error
}

// SQL uses the same transaction snapshot as Record/Sample admission.
const StorageCollectionSelectedSQL = "EXISTS (SELECT 1 FROM uns_storage_policy s WHERE s.id='edge' AND (s.scope_mode='all' OR s.collection_ids @> jsonb_build_array(uns_meta.id)))"

func StorageSyncCollections(in any) *gorm.DB {
	return LocalStorageCollections(in).Where(StorageCollectionSelectedSQL)
}
