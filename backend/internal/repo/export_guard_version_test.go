package repo

import (
	"context"

	"gorm.io/gorm"
)

func GuardStandaloneProgramVersionForTest(ctx context.Context, db *gorm.DB, streamID, versionID int64) (StreamVersion, error) {
	return NewSourceStreamRepo(db).guardStandaloneProgramVersion(ctx, streamID, versionID)
}

func GuardVersionCachedForTest(db *gorm.DB, streamID, versionID int64) bool {
	pool, err := db.DB()
	if err != nil {
		return false
	}
	guardVersionCache.Lock()
	defer guardVersionCache.Unlock()
	_, ok := guardVersionCache.entries[guardVersionCacheKey{pool: pool, streamID: streamID, versionID: versionID}]
	return ok
}
