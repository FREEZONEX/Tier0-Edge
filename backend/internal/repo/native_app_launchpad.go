package repo

import (
	"context"
	"errors"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type NativeAppLaunchpadFolder struct {
	ID     string   `json:"id"`
	Name   string   `json:"name"`
	AppIDs []string `json:"appIds"`
}

// NativeAppLaunchpadPreferences contains personal UI state, never App grants.
type NativeAppLaunchpadPreferences struct {
	UserID        int64                      `gorm:"primaryKey" json:"-"`
	Revision      int64                      `gorm:"column:launchpad_revision" json:"revision"`
	OrderedAppIDs []string                   `gorm:"column:launchpad_ordered_app_ids;serializer:json;type:jsonb" json:"orderedAppIds"`
	PinnedAppIDs  []string                   `gorm:"column:launchpad_pinned_app_ids;serializer:json;type:jsonb" json:"pinnedAppIds"`
	Folders       []NativeAppLaunchpadFolder `gorm:"column:launchpad_folders;serializer:json;type:jsonb" json:"folders"`
}

func (NativeAppLaunchpadPreferences) TableName() string { return (UserConfig{}).TableName() }

type NativeAppLaunchpadView struct {
	UserID       int64  `gorm:"primaryKey"`
	AppID        string `gorm:"column:app_id;primaryKey;type:uuid"`
	LastOpenedAt int64
}

func (NativeAppLaunchpadView) TableName() string { return "native_app_launchpad_view" }

type NativeAppLaunchpadRepo struct{ db *gorm.DB }

func NewNativeAppLaunchpadRepo(in any) *NativeAppLaunchpadRepo {
	return &NativeAppLaunchpadRepo{db: GetCommonConn(in)}
}

func (r *NativeAppLaunchpadRepo) Preferences(ctx context.Context, userID int64) (NativeAppLaunchpadPreferences, error) {
	row := NativeAppLaunchpadPreferences{UserID: userID, OrderedAppIDs: []string{}, PinnedAppIDs: []string{}, Folders: []NativeAppLaunchpadFolder{}}
	err := r.db.WithContext(ctx).Where("user_id=?", userID).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		err = nil
	}
	return row, err
}

// The initial insert and compare-and-swap share a transaction, so concurrent
// first writes have exactly the same revision semantics as subsequent writes.
func (r *NativeAppLaunchpadRepo) SavePreferences(ctx context.Context, row NativeAppLaunchpadPreferences) (NativeAppLaunchpadPreferences, error) {
	var saved NativeAppLaunchpadPreferences
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		initial := NativeAppLaunchpadPreferences{UserID: row.UserID, OrderedAppIDs: []string{}, PinnedAppIDs: []string{}, Folders: []NativeAppLaunchpadFolder{}}
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&initial).Error; err != nil {
			return err
		}
		// 旧客户端省略 folders 时不更新该列，空数组则显式清空。
		columns := []string{"launchpad_revision", "launchpad_ordered_app_ids", "launchpad_pinned_app_ids"}
		if row.Folders != nil {
			columns = append(columns, "launchpad_folders")
		}
		revision := row.Revision
		row.Revision++
		result := tx.Model(&saved).Clauses(clause.Returning{}).
			Where("user_id=? AND launchpad_revision=?", row.UserID, revision).
			Select(columns).Updates(row)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrConflict
		}
		return nil
	})
	return saved, err
}

func (r *NativeAppLaunchpadRepo) Views(ctx context.Context, userID int64, appIDs []string) (map[string]int64, error) {
	result := map[string]int64{}
	if len(appIDs) == 0 {
		return result, nil
	}
	var rows []NativeAppLaunchpadView
	if err := r.db.WithContext(ctx).Where("user_id=? AND app_id IN ?", userID, appIDs).Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		result[row.AppID] = row.LastOpenedAt
	}
	return result, nil
}
func (r *NativeAppLaunchpadRepo) RecordView(ctx context.Context, userID int64, appID string, now int64) error {
	row := NativeAppLaunchpadView{UserID: userID, AppID: appID, LastOpenedAt: now}
	return r.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "user_id"}, {Name: "app_id"}},
		DoUpdates: clause.Assignments(map[string]any{"last_opened_at": gorm.Expr("GREATEST(native_app_launchpad_view.last_opened_at, EXCLUDED.last_opened_at)")}),
	}).Create(&row).Error
}
