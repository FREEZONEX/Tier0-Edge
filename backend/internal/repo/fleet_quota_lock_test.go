package repo_test

import (
	"testing"

	"backend/internal/testkit"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestFleetQuotaCompatibilityViewLocksUntilTransactionEnds(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db := store.CommonDB()

	tryQuotaLock := func() bool {
		t.Helper()
		var acquired bool
		require.NoError(t, db.Raw("SELECT pg_try_advisory_xact_lock(814206120)").Scan(&acquired).Error)
		return acquired
	}
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		var id int16
		err := tx.Raw("SELECT id FROM public.fleet_quota_lock WHERE id = 1 FOR UPDATE").Scan(&id).Error
		require.NoError(t, err)
		require.Equal(t, int16(1), id)
		require.False(t, tryQuotaLock())
		return nil
	}))
	require.True(t, tryQuotaLock())
}
