package repo

import (
	"context"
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

func (r *BrowserSessionRepo) IsRevoked(ctx context.Context, hash string) (bool, error) {
	var exists bool
	err := r.db.WithContext(ctx).Raw("SELECT EXISTS (SELECT 1 FROM sys_browser_session_revocation WHERE token_hash = ? AND expires_at > CURRENT_TIMESTAMP)", hash).Scan(&exists).Error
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
