package repo_test

import (
	"encoding/json"
	"testing"

	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestLoadProgramRecordParentsKeepsCollectionAndSchema(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db := store.UnsDB()
	for _, collection := range []string{"line-1", "line-2"} {
		require.NoError(t, db.Create(&repo.UnsMeta{Kind: "collection", ID: collection, Revision: 1,
			Data: json.RawMessage(`{"name":"` + collection + `"}`), CreatedAt: 1, UpdatedAt: 1}).Error)
		for _, id := range []string{"pressure", "temperature"} {
			require.NoError(t, db.Create(&repo.UnsRecord{CollectionID: collection, ID: id, Revision: 7,
				Data: json.RawMessage(`{"sampleSchema":{"type":"object"},"value":1,"unit":"kPa"}`), CreatedAt: 1, UpdatedAt: 1}).Error)
		}
	}
	require.NoError(t, db.Exec(`UPDATE uns_record SET deleted_at=now() WHERE collection_id='line-2' AND id='temperature'`).Error)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		rows, err := repo.LoadProgramRecordParents(tx, map[string][]string{"line-1": {"pressure"}, "line-2": {"temperature"}}, []string{"sampleSchema", "value"})
		require.NoError(t, err)
		require.Len(t, rows, 2)
		var identities []string
		for _, row := range rows {
			identities = append(identities, row.CollectionID+"/"+row.ID)
			require.Equal(t, row.CollectionID == "line-2", row.DeletedAt.Valid)
			require.EqualValues(t, 7, row.Revision)
			require.JSONEq(t, `{"unit":"kPa"}`, string(row.Data))
			require.JSONEq(t, `{"type":"object"}`, string(row.Declared))
		}
		require.ElementsMatch(t, []string{"line-1/pressure", "line-2/temperature"}, identities)
		return nil
	}))
}
