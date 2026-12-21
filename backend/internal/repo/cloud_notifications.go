package repo

import (
	"context"
	"strings"
)

// CloudNotificationRecord joins only an active local workspace member's display
// name. Missing membership must not expose a former recipient's profile.
type CloudNotificationRecord struct {
	NotifyMessageRequest
	RecipientName string `gorm:"column:recipient_name"`
}

func cloudNotificationRecipientJoin() string {
	return "LEFT JOIN sys_user_info u ON u.user_id=n.recipient_user_id AND u.status=1 AND u.deleted_time=0 AND EXISTS (SELECT 1 FROM sys_workspace_user wu WHERE wu.user_id=u.user_id AND wu.workspace_id=1 AND wu.deleted_time=0)"
}

func cloudNotificationRecipientNameColumn() string {
	return "COALESCE(NULLIF(u.nick_name,''),u.user_name,'') AS recipient_name"
}

func (r *NotifyMessageRequestRepo) CloudGet(ctx context.Context, id, keyID int64) (CloudNotificationRecord, error) {
	var row CloudNotificationRecord
	err := r.db.WithContext(ctx).Table("sys_notify_message_request n").
		Select("n.*, "+cloudNotificationRecipientNameColumn()).Joins(cloudNotificationRecipientJoin()).
		Where("n.id=? AND n.key_id=? AND n.deleted_time=0", id, keyID).Take(&row).Error
	return row, err
}

func (r *NotifyMessageRequestRepo) CloudRecipientName(ctx context.Context, userID int64) string {
	var name string
	// Display-name failure must not change a send result after its transaction
	// committed. This lookup never changes recipient authorization.
	_ = r.db.WithContext(ctx).Table("sys_user_info u").
		Select("COALESCE(NULLIF(u.nick_name,''),u.user_name,'')").
		Where("u.user_id=? AND u.status=1 AND u.deleted_time=0", userID).
		Where("EXISTS (SELECT 1 FROM sys_workspace_user wu WHERE wu.user_id=u.user_id AND wu.workspace_id=1 AND wu.deleted_time=0)").Scan(&name).Error
	return name
}

// CloudListMayReadAll derives scope from the current persisted credential and
// owner's membership. Workloads never inherit their creator's admin authority.
func (r *NotifyMessageRequestRepo) CloudListMayReadAll(ctx context.Context, keyID int64) (bool, error) {
	var row struct {
		OwnerID                     int64
		OwnerType, AppID, UsageType string
	}
	err := r.db.WithContext(ctx).Table("sys_api_key").Select("owner_id,owner_type,app_id,usage_type").
		Where("id=? AND status=1 AND deleted_time=0", keyID).Take(&row).Error
	if err != nil {
		return false, err
	}
	switch strings.ToLower(strings.TrimSpace(row.OwnerType)) {
	case "", "user", "personal":
	default:
		return false, nil
	}
	if row.OwnerID <= 0 || row.AppID != "" || row.UsageType == APIKeyUsageAppData || row.UsageType == "internal" {
		return false, nil
	}
	var count int64
	err = r.db.WithContext(ctx).Table("sys_workspace_user wu").
		Joins("JOIN sys_role_info role ON role.id=wu.role_id AND role.deleted_time=0").
		Joins("JOIN sys_user_info u ON u.user_id=wu.user_id AND u.status=1 AND u.deleted_time=0").
		Where("wu.workspace_id=1 AND wu.user_id=? AND wu.deleted_time=0 AND LOWER(role.code) IN ?", row.OwnerID, []string{"admin", "builder"}).Count(&count).Error
	return count > 0, err
}

type CloudNotificationListFilter struct {
	KeyID, MessageID, RecipientID int64
	Page, Size                    int64
	Status                        string
	AllKeys                       bool
}

func (r *NotifyMessageRequestRepo) CloudList(ctx context.Context, f CloudNotificationListFilter) ([]CloudNotificationRecord, int64, error) {
	q := r.db.WithContext(ctx).Table("sys_notify_message_request n").Where("n.deleted_time=0")
	if !f.AllKeys {
		q = q.Where("n.key_id=?", f.KeyID)
	}
	if f.MessageID > 0 {
		q = q.Where("n.id=?", f.MessageID)
	}
	if f.RecipientID > 0 {
		q = q.Where("n.recipient_user_id=?", f.RecipientID)
	}
	if f.Status != "" {
		q = q.Where("n.status=?", f.Status)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	rows := []CloudNotificationRecord{}
	// Do not fetch notification content, idempotency keys or request digests for
	// the diagnostics listing. Pagination is deterministic for identical times.
	err := q.Select("n.id,n.key_id,n.recipient_user_id,n.type,n.mode,n.title,n.channels,n.sender_type,n.sender_id,n.sender_name,n.status,n.error_code,n.message,n.created_time,n.completed_time, " + cloudNotificationRecipientNameColumn()).
		Joins(cloudNotificationRecipientJoin()).Order("n.created_time DESC,n.id DESC").
		Offset(int((f.Page - 1) * f.Size)).Limit(int(f.Size)).Scan(&rows).Error
	return rows, total, err
}
