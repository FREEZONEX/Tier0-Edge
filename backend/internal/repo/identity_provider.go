package repo

import (
	"context"
	"gorm.io/gorm"
	"time"
)

// IdentityProvider 的 ID 是不可变连接标识；名称和凭据不参与用户身份匹配。
type IdentityProvider struct {
	DefaultUserGroupID    int64      `json:"defaultUserGroupId"`
	ID                    string     `gorm:"primaryKey" json:"id"`
	IconFileID            int64      `json:"iconFileId"`
	Name                  string     `json:"name"`
	Issuer                string     `json:"issuer"`
	ClientID              string     `json:"clientId"`
	ClientSecretEncrypted string     `json:"-"`
	AuthMethod            string     `json:"authMethod"`
	Scopes                string     `json:"scopes"`
	Enabled               bool       `json:"enabled"`
	AllowRegistration     bool       `json:"allowRegistration"`
	Revision              int64      `json:"revision"`
	DeletedAt             *time.Time `json:"-"`
}

func (IdentityProvider) TableName() string { return "sys_identity_provider" }

type IdentityProviderRepo struct{ db *gorm.DB }

func NewIdentityProviderRepo(in any) *IdentityProviderRepo {
	return &IdentityProviderRepo{GetCommonConn(in)}
}
func (r *IdentityProviderRepo) List(ctx context.Context) ([]IdentityProvider, error) {
	var rows []IdentityProvider
	err := r.db.WithContext(ctx).Where("deleted_at IS NULL").Order("name, id").Find(&rows).Error
	return rows, err
}
func (r *IdentityProviderRepo) Get(ctx context.Context, id string) (IdentityProvider, error) {
	var row IdentityProvider
	err := r.db.WithContext(ctx).Where("id = ? AND deleted_at IS NULL", id).Take(&row).Error
	return row, normalizeDBError(err)
}
func (r *IdentityProviderRepo) Create(ctx context.Context, row *IdentityProvider) error {
	if row.ID == "" {
		row.ID = "oidc_" + randomHex(12)
	}
	row.Revision = 1
	return normalizeDBError(r.db.WithContext(ctx).Create(row).Error)
}
func (r *IdentityProviderRepo) Update(ctx context.Context, row *IdentityProvider) error {
	res := r.db.WithContext(ctx).Model(&IdentityProvider{}).Where("id = ? AND revision = ? AND issuer = ? AND client_id = ? AND deleted_at IS NULL", row.ID, row.Revision, row.Issuer, row.ClientID).Updates(map[string]any{
		"default_user_group_id": row.DefaultUserGroupID, "icon_file_id": row.IconFileID, "name": row.Name, "client_secret_encrypted": row.ClientSecretEncrypted, "auth_method": row.AuthMethod, "scopes": row.Scopes, "enabled": row.Enabled, "allow_registration": row.AllowRegistration, "revision": gorm.Expr("revision + 1"),
	})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected != 1 {
		return ErrConflict
	}
	row.Revision++
	return nil
}
func (r *IdentityProviderRepo) Delete(ctx context.Context, id string) error {
	res := r.db.WithContext(ctx).Model(&IdentityProvider{}).Where("id = ? AND deleted_at IS NULL", id).Updates(map[string]any{"enabled": false, "deleted_at": time.Now().UTC(), "revision": gorm.Expr("revision + 1")})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected != 1 {
		return ErrNotFound
	}
	return nil
}
