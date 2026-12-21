package repo

import (
	"context"
	"fmt"
	"time"

	"gorm.io/gorm"
)

// AppGatewayRoute 应用网关路由表
type AppGatewayRoute struct {
	ID            int64     `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	OwnerKind     string    `gorm:"column:owner_kind;size:20;not null;default:project" json:"ownerKind"`
	AppID         string    `gorm:"column:app_id;size:36;not null;index:idx_app_gateway_routes_app_id" json:"appId"`
	ProjectID     int64     `gorm:"column:project_id;not null;index:idx_app_gateway_routes_project_id" json:"projectId"`
	AccessMode    string    `gorm:"column:access_mode;size:20;not null;default:'port'" json:"accessMode"` // port | subdomain
	Port          int       `gorm:"column:port" json:"port"`
	Domain        string    `gorm:"column:domain;size:255;index:idx_app_gateway_routes_domain" json:"domain"`
	ContainerHost string    `gorm:"column:container_host;size:50;not null;default:'172.18.0.1'" json:"containerHost"`
	ContainerPort int       `gorm:"column:container_port;not null" json:"containerPort"`
	CreatedTime   time.Time `gorm:"column:created_time;autoCreateTime" json:"createdTime"`
	UpdatedTime   time.Time `gorm:"column:updated_time;autoUpdateTime" json:"updatedTime"`
	DeletedTime   int64     `gorm:"column:deleted_time;default:0" json:"deletedTime"`
}

func (AppGatewayRoute) TableName() string { return "app_gateway_routes" }

type AppGatewayRouteRepo struct{ db *gorm.DB }

func NewAppGatewayRouteRepo(in any) *AppGatewayRouteRepo {
	return &AppGatewayRouteRepo{db: GetCommonConn(in)}
}

func (r *AppGatewayRouteRepo) ListAll(ctx context.Context) ([]*AppGatewayRoute, error) {
	var results []*AppGatewayRoute
	err := r.db.WithContext(ctx).Find(&results).Error
	return results, err
}

// ReplaceNativeAppGatewayRoutes participates in the installation transaction.
// The route stores stable ownership only; native targets are resolved in memory.
func ReplaceNativeAppGatewayRoutes(ctx context.Context, tx *gorm.DB, appID string, routes []AppGatewayRoute) error {
	if err := tx.WithContext(ctx).Where("app_id=? AND owner_kind='native'", appID).Delete(&AppGatewayRoute{}).Error; err != nil {
		return err
	}
	for i := range routes {
		if routes[i].AppID != appID || routes[i].OwnerKind != "native" {
			return fmt.Errorf("invalid native App gateway ownership")
		}
		routes[i].ID = 0
	}
	if len(routes) == 0 {
		return nil
	}
	return normalizeDBError(tx.WithContext(ctx).Create(&routes).Error)
}

func (r *AppGatewayRouteRepo) ListNative(ctx context.Context, appID string) ([]AppGatewayRoute, error) {
	rows := []AppGatewayRoute{}
	err := r.db.WithContext(ctx).Where("app_id=? AND owner_kind='native'", appID).Order("id").Find(&rows).Error
	return rows, err
}
