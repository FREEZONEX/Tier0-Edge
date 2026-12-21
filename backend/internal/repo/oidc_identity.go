package repo

import (
	"context"
	"errors"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// OIDCIdentity keeps generic external identities separate from Microsoft's
// sys_user_identity mapping. Only the immutable provider/issuer/subject tuple
// identifies an account; names and email claims are never association keys.
type OIDCIdentity struct {
	ID         int64     `gorm:"column:id;primaryKey"`
	UserID     int64     `gorm:"column:user_id"`
	ProviderID string    `gorm:"column:provider_id"`
	Issuer     string    `gorm:"column:issuer"`
	SubjectID  string    `gorm:"column:subject_id"`
	CreatedAt  time.Time `gorm:"column:created_time"`
	UpdatedAt  time.Time `gorm:"column:updated_time"`
}

func (OIDCIdentity) TableName() string { return "sys_oidc_identity" }

func (r *IAMRepo) FindOIDCIdentity(ctx context.Context, providerID, issuer, subjectID string) (OIDCIdentity, error) {
	var identity OIDCIdentity
	err := r.db.WithContext(ctx).
		Where("provider_id = ? AND issuer = ? AND subject_id = ?", providerID, issuer, subjectID).
		Take(&identity).Error
	return identity, normalizeDBError(err)
}

func (r *IAMRepo) LinkOIDCIdentity(ctx context.Context, userID int64, identity OIDCIdentity) error {
	if userID <= 0 || !validOIDCIdentity(identity) {
		return ErrInvalidArgument
	}
	identity.UserID = userID
	identity.ID = 0
	identity.CreatedAt = time.Now().UTC()
	identity.UpdatedAt = identity.CreatedAt
	return normalizeDBError(r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var user sysUserInfo
		if err := tx.Where("user_id = ? AND deleted_time = 0", userID).Take(&user).Error; err != nil {
			return err
		}
		return tx.Create(&identity).Error
	}))
}

func (r *IAMRepo) CreateOIDCUser(ctx context.Context, input UserCreate, identity OIDCIdentity, defaultUserGroupID ...int64) (User, error) {
	if !validOIDCIdentity(identity) {
		return User{}, ErrInvalidArgument
	}
	var created User
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		user, _, err := createUserInTx(tx, input)
		if err != nil {
			return err
		}
		identity.ID = 0
		identity.UserID = user.ID
		identity.CreatedAt = time.Now().UTC()
		identity.UpdatedAt = identity.CreatedAt
		if err := tx.Create(&identity).Error; err != nil {
			return err
		}
		if len(defaultUserGroupID) > 0 && defaultUserGroupID[0] > 0 {
			var group UserGroup
			err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ? AND deleted_time = 0", defaultUserGroupID[0]).Take(&group).Error
			if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
			// A removed group must not prevent account creation or grant another group's permissions.
			if err == nil {
				if err := NewUserGroupRepo(tx).AddMember(ctx, group.ID, user.ID, 0); err != nil {
					return err
				}
			}
		}
		created = user
		return nil
	})
	if err != nil {
		return User{}, normalizeDBError(err)
	}
	return created, nil
}

func validOIDCIdentity(identity OIDCIdentity) bool {
	return strings.TrimSpace(identity.ProviderID) != "" &&
		strings.TrimSpace(identity.Issuer) != "" &&
		strings.TrimSpace(identity.SubjectID) != ""
}
