package repo

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type NativeAppWorkItem struct {
	AppID      string `json:"appId"`
	Name       string `json:"name"`
	RecordedAt int64  `json:"recordedAt"`
	Favorite   bool   `json:"favorite"`
}

type NativeAppWorkPage struct {
	Items []NativeAppWorkItem `json:"items"`
	Total int64               `json:"total"`
	Size  int                 `json:"size"`
}

type NativeAppWorkRepo struct{ db *gorm.DB }

func NewNativeAppWorkRepo(ctx context.Context) *NativeAppWorkRepo {
	return &NativeAppWorkRepo{db: GetUnsConn(ctx)}
}

func (r *NativeAppWorkRepo) List(ctx context.Context, userID int64, list string, page, size int) (NativeAppWorkPage, error) {
	result := NativeAppWorkPage{Items: []NativeAppWorkItem{}, Size: size}
	query := r.db.WithContext(ctx).Table("native_app_work w").
		Joins("JOIN uns_meta ON uns_meta.kind=w.app_kind AND uns_meta.id=w.app_id").
		Where(NativeAppDefinitions).Where("deleted_at=0 AND w.user_id=? AND w.list_type=?", userID, list)
	if err := query.Count(&result.Total).Error; err != nil {
		return result, err
	}
	err := query.Select(`w.app_id, data->>'name' AS name, w.recorded_at,
        EXISTS(SELECT 1 FROM native_app_work f WHERE f.user_id=w.user_id AND f.app_id=w.app_id AND f.list_type='favorite') AS favorite`).
		Order("w.recorded_at DESC, w.app_id").Offset((page - 1) * size).Limit(size).Scan(&result.Items).Error
	return result, err
}

func (r *NativeAppWorkRepo) Remove(ctx context.Context, userID int64, appID, list string) error {
	return r.db.WithContext(ctx).Exec("DELETE FROM native_app_work WHERE user_id=? AND app_id=? AND list_type=?", userID, appID, list).Error
}

func (r *NativeAppWorkRepo) Record(ctx context.Context, userID int64, appID, list string, interval time.Duration) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var id string
		err := tx.Table("uns_meta").Select("id").Where(NativeAppDefinitions).Where("deleted_at=0 AND id=?", appID).
			Clauses(clause.Locking{Strength: "SHARE"}).Take(&id).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		// 收藏保留首次标星时间。同一 App 的两种记录各自独立。
		now := time.Now().UnixMilli()
		return tx.Exec(`INSERT INTO native_app_work(user_id,app_id,list_type,recorded_at) VALUES(?,?,?,?)
            ON CONFLICT (user_id,list_type,app_id) DO UPDATE SET recorded_at=EXCLUDED.recorded_at
            WHERE EXCLUDED.list_type='recent' AND native_app_work.recorded_at <= EXCLUDED.recorded_at - ?`,
			userID, appID, list, now, interval.Milliseconds()).Error
	})
}
