package notify

import (
	"testing"

	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/stretchr/testify/require"
)

func TestResolveRecipientsUsesCurrentGroupMembers(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db := store.CommonDB()
	messages := repo.NewNotifyMessageRepo(db)
	require.NoError(t, db.Exec("INSERT INTO sys_user_group(id,group_name) VALUES (5678,'Plant operators')").Error)
	resolve := func(users []string) []int64 {
		t.Helper()
		result, err := ResolveRecipients(t.Context(), messages, users, []string{"5678"}, 0, func(int64) (bool, error) { return true, nil })
		require.NoError(t, err)
		return result
	}
	require.Empty(t, resolve(nil))
	require.NoError(t, db.Exec("INSERT INTO sys_user_group_member(group_id,user_id) VALUES(5678,1)").Error)
	require.Equal(t, []int64{1}, resolve(nil))
	require.Equal(t, []int64{1}, resolve([]string{"1"}))
	require.NoError(t, db.Exec("DELETE FROM sys_user_group_member WHERE group_id=5678 AND user_id=1").Error)
	require.Empty(t, resolve(nil))
	require.Equal(t, []int64{1}, resolve([]string{"1"}))
}
