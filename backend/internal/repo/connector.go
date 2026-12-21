package repo

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type Connector struct {
	ID           string
	Revision     int64
	Name         string
	Kind         string
	Enabled      bool
	SealedConfig []byte `json:"-"`
}

func (Connector) TableName() string { return "sys_connector" }

type ConnectorDelivery struct {
	ID            string `json:"id"`
	ConnectorID   string `json:"connectorId"`
	Revision      int64  `json:"-"`
	Name          string `json:"name"`
	Kind          string `json:"kind"`
	Source        string `json:"source"`
	RequestHash   string `json:"-"`
	ContentHash   string `json:"-"`
	SealedMessage []byte `json:"-"`
	Status        string `json:"status"`
	Attempts      int    `json:"attempts"`
	Error         string `json:"error"`
	CreatedAt     int64  `json:"createdAt" gorm:"autoCreateTime:milli"`
	UpdatedAt     int64  `json:"updatedAt" gorm:"autoUpdateTime:milli"`
}

func (ConnectorDelivery) TableName() string { return "sys_connector_delivery" }

type ConnectorRepo struct{ db *gorm.DB }

func NewConnectorRepo(in any) *ConnectorRepo { return &ConnectorRepo{db: GetCommonConn(in)} }

func (r *ConnectorRepo) Transaction(ctx context.Context, f func(*gorm.DB) error) error {
	return r.db.WithContext(ctx).Transaction(f)
}

func (r *ConnectorRepo) List(ctx context.Context, enabledOnly bool) ([]Connector, error) {
	rows := []Connector{}
	q := r.db.WithContext(ctx).Order("name")
	if enabledOnly {
		q = q.Where("enabled").Omit("sealed_config")
	}
	err := q.Find(&rows).Error
	return rows, err
}

// EnabledByIDs resolves only the selected destinations and never loads credentials.
func (r *ConnectorRepo) EnabledByIDs(ctx context.Context, ids []string) ([]Connector, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var rows []Connector
	err := r.db.WithContext(ctx).Where("enabled AND id IN ?", ids).Omit("sealed_config").Order("id").Find(&rows).Error
	return rows, err
}

func (r *ConnectorRepo) Get(ctx context.Context, id string) (Connector, error) {
	var row Connector
	err := r.db.WithContext(ctx).Where("id = ?", id).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		err = ErrNotFound
	}
	return row, err
}

func (r *ConnectorRepo) Save(ctx context.Context, row Connector) error {
	q := r.db.WithContext(ctx)
	if row.Revision == 1 {
		return normalizeDBError(q.Create(&row).Error)
	}
	res := q.Model(&Connector{}).Where("id = ? AND revision = ?", row.ID, row.Revision-1).
		Select("revision", "name", "enabled", "sealed_config").Updates(row)
	if res.Error == nil && res.RowsAffected == 0 {
		return ErrConflict
	}
	return normalizeDBError(res.Error)
}

func (r *ConnectorRepo) Delete(ctx context.Context, id string, revision int64) error {
	res := r.db.WithContext(ctx).Where("id = ? AND revision = ?", id, revision).Delete(&Connector{})
	if res.Error == nil && res.RowsAffected == 0 {
		return ErrConflict
	}
	return res.Error
}

// A concurrent replay waits for the first transaction and observes its receipt.
func (r *ConnectorRepo) Reserve(ctx context.Context, d *ConnectorDelivery) (bool, error) {
	q := r.db.WithContext(ctx)
	result := q.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "request_hash"}}, DoNothing: true}).Create(d)
	if result.Error != nil || result.RowsAffected > 0 {
		return result.RowsAffected > 0, result.Error
	}
	var prior ConnectorDelivery
	if err := q.Select("id", "content_hash").Where("request_hash = ?", d.RequestHash).Take(&prior).Error; err != nil {
		return false, err
	}
	if prior.ContentHash != d.ContentHash {
		return false, ErrConflict
	}
	d.ID = prior.ID
	return false, nil
}

func (r *ConnectorRepo) Delivery(ctx context.Context, id string) (ConnectorDelivery, error) {
	var d ConnectorDelivery
	err := r.db.WithContext(ctx).Where("id = ?", id).Take(&d).Error
	return d, err
}

func (r *ConnectorRepo) Record(ctx context.Context, d ConnectorDelivery) error {
	return r.db.WithContext(ctx).Model(&ConnectorDelivery{}).Where("id = ? AND status IN ('pending','retrying')", d.ID).
		Updates(map[string]any{"attempts": d.Attempts, "error": d.Error, "status": d.Status, "sealed_message": d.SealedMessage, "updated_at": time.Now().UnixMilli()}).Error
}

func (r *ConnectorRepo) History(ctx context.Context) ([]ConnectorDelivery, error) {
	rows := []ConnectorDelivery{}
	err := r.db.WithContext(ctx).Omit("sealed_message", "content_hash", "request_hash").Order("created_at DESC, id DESC").Limit(100).Find(&rows).Error
	return rows, err
}
