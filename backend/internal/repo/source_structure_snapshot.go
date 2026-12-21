package repo

import (
	"context"
	"encoding/json"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type sourceStructureSnapshot struct {
	StreamID  int64 `gorm:"primaryKey;autoIncrement:false"`
	SourceID  int64 `gorm:"primaryKey;autoIncrement:false"`
	VersionID int64
	ScannedAt int64
	Tags      json.RawMessage `gorm:"type:jsonb"`
}

func (sourceStructureSnapshot) TableName() string { return "source_structure_snapshot" }

// Serialize a complete observation with its inbox delivery in the common DB.
// A failed delivery rolls back the baseline so the next scan can retry.
func UpdateSourceStructure(ctx context.Context, streamID, sourceID, versionID, started int64, update func(*gorm.DB, json.RawMessage) (json.RawMessage, error)) error {
	return GetCommonConn(ctx).WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		row := sourceStructureSnapshot{StreamID: streamID, SourceID: sourceID, Tags: json.RawMessage("{}")}
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row).Error; err != nil {
			return err
		}
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&row).Error; err != nil {
			return err
		}
		if row.ScannedAt >= started {
			return nil
		}
		var previous json.RawMessage
		if row.VersionID == versionID {
			previous = row.Tags
		}
		tags, err := update(tx, previous)
		if err != nil {
			return err
		}
		updates := map[string]any{"version_id": versionID, "scanned_at": started}
		if tags != nil {
			updates["tags"] = tags
		}
		return tx.Model(&row).Updates(updates).Error
	})
}
