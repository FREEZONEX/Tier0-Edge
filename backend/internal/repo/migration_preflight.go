package repo

import (
	"context"
	"fmt"

	"gorm.io/gorm"
)

// preflightMigrations 在任何启动迁移写入前检查连接、旧存储和已知校验和。
// 未知条目只表示本次启动须沿用现有结构，不免除其它账本和 cutover 检查。
func (s *Store) preflightMigrations(ctx context.Context) (bool, error) {
	if s == nil || s.CommonDB() == nil || s.UnsDB() == nil {
		return false, fmt.Errorf("migration preflight: database is not initialized")
	}
	var legacy bool
	if err := s.UnsDB().WithContext(ctx).Raw(`SELECT
		to_regclass('uns.uns_meta') IS NOT NULL OR
		to_regclass('uns.uns_record') IS NOT NULL OR
		to_regclass('uns.uns_sample') IS NOT NULL`).Scan(&legacy).Error; err != nil {
		return false, fmt.Errorf("migration preflight: inspect UNS storage: %w", err)
	}
	if legacy {
		return false, fmt.Errorf("migration preflight: legacy uns storage requires the explicit one-time offline cutover; no baseline DDL was executed")
	}
	hasUnknown := false
	for _, target := range []struct {
		scope string
		db    *gorm.DB
	}{
		{scope: "common", db: s.CommonDB()},
		{scope: "sink", db: s.UnsDB()},
	} {
		unknown, err := preflightMigrationLedger(ctx, target.db, target.scope)
		if err != nil {
			return false, err
		}
		hasUnknown = hasUnknown || unknown
	}
	return hasUnknown, nil
}

func preflightMigrationLedger(ctx context.Context, db *gorm.DB, scope string) (bool, error) {
	var exists bool
	if err := db.WithContext(ctx).Raw("SELECT to_regclass(?) IS NOT NULL", migrationLedgerTable).Scan(&exists).Error; err != nil {
		return false, fmt.Errorf("migration preflight: inspect %s ledger: %w", scope, err)
	}
	if !exists {
		return false, nil
	}
	migrations, err := loadVersionedMigrations(scope, "migrations/versions/"+scope)
	if err != nil {
		return false, err
	}
	key := func(version string, sequence int, name string) string {
		return fmt.Sprintf("%s/%d/%s", version, sequence, name)
	}
	byIdentity := make(map[string]versionedMigration, len(migrations))
	for _, migration := range migrations {
		byIdentity[key(migration.Version, migration.Sequence, migration.Name)] = migration
	}
	var rows []struct {
		Version  string
		Sequence int
		Name     string
		Checksum string
	}
	if err := db.WithContext(ctx).Table(migrationLedgerTable).
		Select("version", "sequence", "name", "checksum").
		Where("scope = ?", scope).Order("version, sequence, name").Find(&rows).Error; err != nil {
		return false, fmt.Errorf("migration preflight: read %s ledger: %w", scope, err)
	}
	hasUnknown := false
	for _, row := range rows {
		identity := key(row.Version, row.Sequence, row.Name)
		migration, ok := byIdentity[identity]
		if !ok {
			hasUnknown = true
			continue
		}
		if row.Checksum != migration.Checksum {
			return false, fmt.Errorf("migration preflight: migration checksum mismatch for %s; no baseline DDL was executed", migration.Path)
		}
	}
	return hasUnknown, nil
}
