package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// KioskGrant binds a device to a single view of one committed release.
// Timestamps are Unix milliseconds. Zero expiry means until revoked.
type KioskGrant struct {
	ID         string `gorm:"primaryKey" json:"id"`
	Origin     string `json:"-"`
	DeviceHash string `json:"-"`
	AppID      string `json:"appId"`
	ReleaseID  string `json:"releaseId"`
	ViewKey    string `json:"viewKey"`
	ScopeHash  string `json:"-"`
	Name       string `json:"name"`
	CreatedBy  int64  `json:"createdBy,string"`
	CreatedAt  int64  `gorm:"autoCreateTime:false" json:"createdAt"`
	ExpiresAt  int64  `json:"expiresAt"`
	LastSeenAt int64  `json:"lastSeenAt"`
	RevokedAt  int64  `json:"revokedAt"`
}

func (KioskGrant) TableName() string { return "public.native_app_kiosk_grant" }

type KioskRepo struct{ db *gorm.DB }

func NewKioskRepo(in any) *KioskRepo { return &KioskRepo{db: GetCommonConn(in)} }

// Pairing and renewal take SHARE, policy writers take UPDATE. This serializes the
// first policy write with replacement, uninstall and purge.
func lockKioskRelease(tx *gorm.DB, appID, releaseID, strength string) error {
	err := tx.Clauses(clause.Locking{Strength: strength}).Select("app_id").
		Where("app_id=? AND release_id=? AND release_id<>'' AND stage<>'uninstalled'", appID, releaseID).
		Take(&AppInstallation{}).Error
	if errors.Is(err, ErrNotFound) {
		return ErrConflict
	}
	return err
}

func (r *KioskRepo) Create(ctx context.Context, grant KioskGrant) error {
	return r.create(ctx, grant, nil)
}

// CreateWithHTTPPolicy requires the exact network policy checked by the gateway.
func (r *KioskRepo) CreateWithHTTPPolicy(ctx context.Context, grant KioskGrant, revision int64) error {
	return r.create(ctx, grant, &revision)
}

func (r *KioskRepo) create(ctx context.Context, grant KioskGrant, httpRevision *int64) error {
	if grant.ID == "" || grant.Origin == "" || grant.DeviceHash == "" || grant.AppID == "" ||
		grant.ReleaseID == "" || grant.ViewKey == "" || grant.ScopeHash == "" || grant.CreatedBy <= 0 || grant.CreatedAt <= 0 ||
		grant.RevokedAt != 0 || grant.ExpiresAt != 0 && grant.ExpiresAt <= grant.CreatedAt {
		return ErrInvalidArgument
	}
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockKioskRelease(tx, grant.AppID, grant.ReleaseID, "SHARE"); err != nil {
			return err
		}
		if httpRevision != nil {
			if err := NewKioskRepo(tx).requireHTTPPolicy(ctx, grant, *httpRevision); err != nil {
				return err
			}
		}
		q := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&grant)
		if q.Error != nil {
			return q.Error
		}
		if q.RowsAffected != 1 {
			return ErrDuplicate
		}
		return grant.audit(ctx, tx, grant.CreatedBy, grant.CreatedAt, AuditBizCreate, "")
	})
}

// Lookups include revoked and expired grants so the caller can report the
// reason for a denial. A successful lookup alone never authorizes a request.
func (r *KioskRepo) Get(ctx context.Context, id string) (KioskGrant, error) {
	var grant KioskGrant
	err := r.db.WithContext(ctx).Where("id=?", id).Take(&grant).Error
	return grant, err
}

func (r *KioskRepo) ByDevice(ctx context.Context, hash string) (KioskGrant, error) {
	var grant KioskGrant
	err := r.db.WithContext(ctx).Where("device_hash=?", hash).Take(&grant).Error
	return grant, err
}

func (r *KioskRepo) List(ctx context.Context, appID string) ([]KioskGrant, error) {
	var grants []KioskGrant
	err := r.db.WithContext(ctx).Where("app_id=?", appID).Order("created_at DESC, id").Find(&grants).Error
	return grants, err
}

func (r *KioskRepo) Revoke(ctx context.Context, appID, id string, actor, now int64) error {
	if actor <= 0 || now <= 0 {
		return ErrInvalidArgument
	}
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var grant KioskGrant
		q := tx.Model(&grant).Clauses(returningAll()).Where("app_id=? AND id=? AND revoked_at=0", appID, id).
			Update("revoked_at", now)
		if q.Error != nil {
			return q.Error
		}
		if q.RowsAffected != 1 {
			return ErrNotFound
		}
		return grant.audit(ctx, tx, actor, now, AuditBizRevoke, "")
	})
}

// Touch is the last renewal check. The conditional update serializes with
// revocation and an older in-flight request cannot move last_seen_at backwards.
func (r *KioskRepo) Touch(ctx context.Context, id string, now int64) error {
	q := r.db.WithContext(ctx).Exec(`UPDATE public.native_app_kiosk_grant g
		SET last_seen_at=GREATEST(last_seen_at, ?)
		WHERE g.id=? AND g.revoked_at=0 AND g.created_at<=? AND (g.expires_at=0 OR g.expires_at>?)
		AND EXISTS (SELECT 1 FROM public.native_app_installation a
			WHERE a.app_id=g.app_id AND a.release_id=g.release_id AND a.stage<>'uninstalled' FOR SHARE)`,
		now, id, now, now)
	if q.Error != nil {
		return q.Error
	}
	if q.RowsAffected != 1 {
		return ErrNotFound
	}
	return nil
}

func (r *KioskRepo) RenewalFailed(ctx context.Context, id, reason string, now int64) error {
	// Only stable codes may reach audit storage, never raw request errors.
	switch reason {
	case "revoked", "expired", "release_changed", "unavailable", "view_removed", "network_denied":
	default:
		return ErrInvalidArgument
	}
	grant, err := r.Get(ctx, id)
	if err != nil {
		return err
	}
	return grant.audit(ctx, r.db, 0, now, AuditBizValidate, reason)
}

func (g KioskGrant) audit(ctx context.Context, tx *gorm.DB, actor, now, business int64, reason string) error {
	item := AuditLog{UserID: actor, ScopeType: 1, ResType: "App", ResID: g.AppID, ResName: g.Name,
		BusinessTypeCode: business, CreatedTime: time.UnixMilli(now).UTC(), IsShowInRecent: 2}
	detail := map[string]any{"grantId": g.ID, "viewKey": g.ViewKey, "scopeHash": g.ScopeHash, "releaseId": g.ReleaseID, "expiresAt": g.ExpiresAt}
	switch business {
	case AuditBizCreate:
		detail["action"] = "kiosk.pair"
	case AuditBizRevoke:
		detail["action"] = "kiosk.revoke"
	case AuditBizValidate:
		detail["action"], detail["reason"] = "kiosk.renewalFailed", reason
		item.Code, item.OperatorName = 403, "system"
		if reason == "unavailable" {
			item.Code = 503
		}
		// The audit table's unique event ID coalesces concurrent retries and
		// restarts until a successful renewal advances LastSeenAt.
		item.EventID = hashSecret(fmt.Sprintf("kiosk.renewalFailed/%s/%s/%d", g.ID, reason, g.LastSeenAt))
	}
	raw, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	item.DetailJSON = string(raw)
	return NewAuditRepo(tx).InsertAuditLog(ctx, item)
}
