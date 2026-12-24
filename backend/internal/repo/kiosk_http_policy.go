package repo

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// KioskHTTPPolicy contains the canonical CIDRs validated by the gateway.
// A policy limits transport only. It never issues or revokes a device grant.
type KioskHTTPPolicy struct {
	Enabled  bool     `json:"enabled"`
	CIDRs    []string `json:"cidrs" gorm:"column:cidrs;serializer:json;type:jsonb"`
	Revision int64    `json:"revision"`
}

type kioskHTTPPolicyRow struct {
	AppID     string `gorm:"primaryKey"`
	ReleaseID string
	KioskHTTPPolicy
}

func (kioskHTTPPolicyRow) TableName() string { return "public.native_app_kiosk_http_policy" }

// Check the current installation even when the caller still holds an old
// release ID. A new release starts disabled with revision zero.
func (r *KioskRepo) HTTPPolicy(ctx context.Context, appID, releaseID string) (KioskHTTPPolicy, error) {
	var row kioskHTTPPolicyRow
	err := r.db.WithContext(ctx).Table("public.native_app_kiosk_http_policy AS p").Select("p.*").
		Joins("JOIN public.native_app_installation a ON a.app_id=p.app_id AND a.release_id=p.release_id").
		Where("p.app_id=? AND p.release_id=? AND a.stage<>'uninstalled'", appID, releaseID).Take(&row).Error
	if errors.Is(err, ErrNotFound) {
		return KioskHTTPPolicy{CIDRs: []string{}}, nil
	}
	return row.KioskHTTPPolicy, err
}

// Called after locking the installed release, so a concurrent policy edit
// either commits before this check or waits for the grant update.
func (r *KioskRepo) requireHTTPPolicy(ctx context.Context, grant KioskGrant, revision int64) error {
	current, err := r.HTTPPolicy(ctx, grant.AppID, grant.ReleaseID)
	if err != nil {
		return err
	}
	if !current.Enabled || current.Revision != revision {
		return ErrConflict
	}
	return nil
}

func (r *KioskRepo) TouchWithHTTPPolicy(ctx context.Context, grant KioskGrant, revision, now int64) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockKioskRelease(tx, grant.AppID, grant.ReleaseID, "SHARE"); err != nil {
			return err
		}
		writer := NewKioskRepo(tx)
		if err := writer.requireHTTPPolicy(ctx, grant, revision); err != nil {
			return err
		}
		return writer.Touch(ctx, grant.ID, now)
	})
}

func (r *KioskRepo) SetHTTPPolicy(ctx context.Context, appID, releaseID string, policy KioskHTTPPolicy, actor, now int64) error {
	if actor <= 0 || now <= 0 || policy.Revision < 0 || policy.Enabled && len(policy.CIDRs) == 0 {
		return ErrInvalidArgument
	}
	if policy.CIDRs == nil {
		policy.CIDRs = []string{}
	}
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockKioskRelease(tx, appID, releaseID, "UPDATE"); err != nil {
			return err
		}
		before, err := NewKioskRepo(tx).HTTPPolicy(ctx, appID, releaseID)
		if err != nil {
			return err
		}
		if before.Revision != policy.Revision {
			return ErrConflict
		}
		policy.Revision++
		row := kioskHTTPPolicyRow{AppID: appID, ReleaseID: releaseID, KioskHTTPPolicy: policy}
		if err := tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&row).Error; err != nil {
			return err
		}
		detail, err := json.Marshal(map[string]any{
			"action": "kiosk.httpPolicy", "releaseId": releaseID, "before": before, "after": policy,
		})
		if err != nil {
			return err
		}
		return NewAuditRepo(tx).InsertAuditLog(ctx, AuditLog{
			UserID: actor, ScopeType: 1, ResType: "App", ResID: appID, BusinessTypeCode: AuditBizUpdate,
			CreatedTime: time.UnixMilli(now).UTC(), IsShowInRecent: 2, DetailJSON: string(detail),
		})
	})
}
