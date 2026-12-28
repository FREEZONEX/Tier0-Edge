package repo

import (
	"context"
	"strconv"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type BrowserSessionRevocation struct {
	TokenHash string    `gorm:"column:token_hash;primaryKey"`
	ExpiresAt time.Time `gorm:"column:expires_at"`
	RevokedAt time.Time `gorm:"column:revoked_at"`
}

func (BrowserSessionRevocation) TableName() string { return "sys_browser_session_revocation" }

type BrowserSessionRepo struct{ db *gorm.DB }

func NewBrowserSessionRepo(in any) *BrowserSessionRepo {
	return &BrowserSessionRepo{db: GetCommonConn(in)}
}

// Password markers cannot collide with hex token digests. Keep one per user,
// including when expired individual logout records are collected.
func passwordMarker(userID int64) string {
	return "password:" + strconv.FormatInt(userID, 10)
}

func revokePasswordSessions(tx *gorm.DB, userID int64) error {
	// The password update holds the user row lock. Persist all three
	// revocations in its transaction, or leave the old password untouched.
	now := time.Now().UTC().UnixMilli()
	if err := tx.Model(&McpOAuthGrant{}).Where("user_id = ? AND revoked_at = 0 AND expires_at > ?", userID, now).
		Update("revoked_at", now).Error; err != nil {
		return err
	}
	if err := tx.Model(&sysOAuthToken{}).Where("user_id = ? AND revoked_time = 0 AND expires_time > ?", userID, now).
		Update("revoked_time", now).Error; err != nil {
		return err
	}
	return tx.Exec(`INSERT INTO sys_browser_session_revocation (token_hash, expires_at, revoked_at)
		VALUES (?, '9999-12-31 00:00:00+00', clock_timestamp())
		ON CONFLICT (token_hash) DO UPDATE SET revoked_at =
			GREATEST(EXCLUDED.revoked_at, sys_browser_session_revocation.revoked_at + INTERVAL '1 microsecond')`,
		passwordMarker(userID)).Error
}

// LoginPasswordVersion checks the authenticated credential and its version in
// one snapshot. A concurrent reset cannot grant the old password a new version.
func (r *IAMRepo) LoginPasswordVersion(ctx context.Context, user User) (int64, error) {
	var row struct {
		Password  string
		RevokedAt *time.Time
	}
	err := r.db.WithContext(ctx).Table("sys_user_info u").Select("u.password, m.revoked_at").
		Joins("LEFT JOIN sys_browser_session_revocation m ON m.token_hash = ?", passwordMarker(user.ID)).
		Where("u.user_id = ? AND u.deleted_time = 0 AND u.status = 1", user.ID).Take(&row).Error
	if err != nil {
		return 0, err
	}
	if row.Password != user.Password {
		return 0, ErrNotFound
	}
	if row.RevokedAt == nil {
		return 0, nil
	}
	return row.RevokedAt.UnixMicro(), nil
}

func (r *BrowserSessionRepo) IsRevoked(ctx context.Context, hash string, userID, passwordVersion int64) (bool, error) {
	var exists bool
	err := r.db.WithContext(ctx).Raw(`SELECT EXISTS (
			SELECT 1 FROM sys_browser_session_revocation WHERE token_hash = ? AND expires_at > CURRENT_TIMESTAMP
		) OR COALESCE((SELECT revoked_at FROM sys_browser_session_revocation WHERE token_hash = ?), TIMESTAMPTZ 'epoch') <> ?`,
		hash, passwordMarker(userID), time.UnixMicro(passwordVersion).UTC()).Scan(&exists).Error
	return exists, err
}

func (r *BrowserSessionRepo) Revoke(ctx context.Context, hash string, expires time.Time) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("expires_at <= CURRENT_TIMESTAMP").Delete(&BrowserSessionRevocation{}).Error; err != nil {
			return err
		}
		return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&BrowserSessionRevocation{
			TokenHash: hash, ExpiresAt: expires, RevokedAt: time.Now().UTC(),
		}).Error
	})
}
