package unsv2

import (
	"context"

	"backend/internal/repo"

	"gorm.io/gorm"
)

type batchAppReadSnapshotKey struct{}

type batchAppReadSnapshot struct {
	connection gorm.ConnPool
	appID      string
	row        repo.UnsMeta
}

func withBatchAppReadSnapshot(ctx context.Context, tx *gorm.DB) context.Context {
	id := appIdentity(ctx)
	if id == "" {
		return ctx
	}
	return context.WithValue(ctx, batchAppReadSnapshotKey{}, &batchAppReadSnapshot{connection: tx.Statement.ConnPool, appID: id})
}

// Only the UNS metadata row belongs to this snapshot. The caller still checks
// the live platform identity and installation and evaluates grants on every use.
func batchAppDefinitionRow(ctx context.Context, id string, credentials bool) (repo.UnsMeta, error) {
	snapshot, _ := ctx.Value(batchAppReadSnapshotKey{}).(*batchAppReadSnapshot)
	if snapshot == nil || credentials || snapshot.appID != id {
		return meta(ctx, "app", id, false)
	}
	db := repo.GetUnsConn(ctx)
	if db == nil || db.Error != nil || db.Statement == nil || db.Statement.ConnPool != snapshot.connection {
		return meta(ctx, "app", id, false)
	}
	if snapshot.row.ID != "" {
		return snapshot.row, nil
	}
	row, err := meta(ctx, "app", id, false)
	if err == nil {
		snapshot.row = row
	}
	return row, err
}
