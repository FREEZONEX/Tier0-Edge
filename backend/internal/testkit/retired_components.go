package testkit

import (
	_ "embed"
	"testing"

	"backend/internal/repo"

	"gorm.io/gorm"
)

//go:embed retired_component_schema.sql
var retiredComponentSchema string

// AddRetiredComponentSchema installs the historical AI, Anchor and Vision fixtures
// in a test database created with production migrations.
func AddRetiredComponentSchema(t *testing.T, db *gorm.DB) {
	t.Helper()
	if err := db.Exec(retiredComponentSchema).Error; err != nil {
		t.Fatalf("testkit: install retired component fixtures: %v", err)
	}
}

func NewRetiredComponentTestDB(t *testing.T) (*repo.Store, string) {
	t.Helper()
	store, dsn := NewTestDB(t)
	AddRetiredComponentSchema(t, store.CommonDB())
	return store, dsn
}
