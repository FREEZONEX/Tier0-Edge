package repo

import (
	"context"
	"encoding/json"

	"gorm.io/gorm"
)

type AppInstallation struct {
	AppID            string          `gorm:"column:app_id;primaryKey" json:"appId"`
	ReleaseID        string          `json:"-"`
	AttemptReleaseID string          `json:"-"`
	Manifest         json.RawMessage `gorm:"type:jsonb" json:"-"`
	PackageSHA256    string          `gorm:"column:package_sha256" json:"packageSha256"`
	Name             string          `json:"name"`
	Version          string          `json:"version"`
	DesiredState     string          `json:"desiredState"`
	Status           string          `json:"status"`
	OperationID      string          `json:"operationId,omitempty"`
	Stage            string          `json:"stage,omitempty"`
	LastError        string          `json:"lastError,omitempty"`
	Revision         int64           `json:"revision"`
	CreatedAt        int64           `json:"createdAt"`
	UpdatedAt        int64           `json:"updatedAt"`
}

func (AppInstallation) TableName() string { return "public.native_app_installation" }

type AppInstallationRepo struct{ db *gorm.DB }

func NewAppInstallationRepo(in any) *AppInstallationRepo {
	return &AppInstallationRepo{db: GetCommonConn(in)}
}
func (r *AppInstallationRepo) Get(ctx context.Context, id string) (AppInstallation, error) {
	var row AppInstallation
	err := r.db.WithContext(ctx).Where("app_id = ?", id).Take(&row).Error
	return row, err
}
