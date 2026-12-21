package platform

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"backend/internal/contextx"
	"backend/internal/domain/notify"
	"backend/internal/repo"
	"backend/internal/svc"
	"golang.org/x/net/html"
	"gorm.io/gorm"
)

type cloudNotificationSender struct {
	Type string            `json:"type"`
	ID   string            `json:"id"`
	Name string            `json:"name"`
	Meta map[string]string `json:"meta"`
}

func cloudNotificationPlainText(value string) bool {
	z := html.NewTokenizer(strings.NewReader(value))
	for {
		switch z.Next() {
		case html.StartTagToken, html.EndTagToken, html.SelfClosingTagToken:
			return false
		case html.ErrorToken:
			return true
		}
	}
}

func cloudNotificationSend(ctx context.Context, service *svc.ServiceContext, subject contextx.Subject, raw []byte) (any, error) {
	if err := cloudMemberPermission(ctx, subject, "notifications.send"); err != nil {
		return nil, err
	}
	var in struct {
		RecipientUserID string                   `json:"recipientUserId"`
		Type            string                   `json:"type"`
		Title           string                   `json:"title"`
		Content         string                   `json:"content"`
		IdempotencyKey  string                   `json:"idempotencyKey"`
		Source          string                   `json:"source"`
		Mode            string                   `json:"mode"`
		Link            string                   `json:"link"`
		Channels        []string                 `json:"channels"`
		WechatEventRef  string                   `json:"wechatEventRef"`
		Sender          *cloudNotificationSender `json:"sender"`
	}
	if err := decode(raw, &in); err != nil {
		return nil, notify.ErrInvalidRequest
	}
	if in.WechatEventRef != "" {
		return nil, notify.ErrInvalidRequest
	}
	// Enterprise can persist inbox notifications. Office/WeChat delivery belongs
	// to Cloud's installation and binding services, and is never silently dropped.
	for _, channel := range in.Channels {
		if channel != "web" && channel != "mobile" {
			return nil, notify.ErrInvalidRequest
		}
	}
	if in.Type == "" {
		in.Type = notify.TypeInbox
	}
	sender := cloudNotificationSender{}
	if in.Sender != nil {
		sender = *in.Sender
	}
	sender.Type = strings.ToLower(strings.TrimSpace(sender.Type))
	if !cloudNotificationPlainText(in.Title) || !cloudNotificationPlainText(in.Content) || !cloudNotificationPlainText(sender.Name) || !cloudNotificationPlainText(in.Source) {
		return nil, notify.ErrInvalidRequest
	}
	// A caller-supplied app identifier is display input, never authority. The
	// authenticated App binding is the only identity that may become app source.
	if sender.Type == "system" {
		return nil, notify.ErrNotAllowed
	}
	n, err := notify.ValidateAndNormalize(in.RecipientUserID, in.Type, in.Title, in.Content, in.IdempotencyKey, in.Source, in.Mode, in.Link, in.Channels, sender.Type, sender.ID, sender.Name, sender.Meta)
	if err != nil {
		return nil, err
	}
	if subject.APIKeyAppID != "" {
		n.Sender.Type, n.Sender.ID = notify.SenderTypeApp, subject.APIKeyAppID
	} else if n.Sender.Type == notify.SenderTypeApp {
		n.Sender.Type = notify.SenderTypeOther
	}
	result, err := service.App.Notify.SendNotification(ctx, subject, n)
	if err != nil {
		return nil, err
	}
	response := map[string]any{
		"messageId": result.MessageID, "type": result.Type, "status": result.Status, "createdAt": result.CreatedAt,
		"recipientUserId": strconv.FormatInt(n.RecipientUserID, 10),
		"recipientName":   repo.NewNotifyMessageRequestRepo(ctx).CloudRecipientName(ctx, n.RecipientUserID),
	}
	if result.CompletedAt != "" {
		response["completedAt"] = result.CompletedAt
	}
	if result.ErrorCode != "" {
		response["errorCode"], response["message"] = result.ErrorCode, result.Message
	}
	return response, nil
}

func cloudNotificationGet(ctx context.Context, _ *svc.ServiceContext, subject contextx.Subject, raw []byte) (any, error) {
	if err := cloudMemberPermission(ctx, subject, "notifications.read"); err != nil {
		return nil, err
	}
	var in struct {
		MessageID string `json:"messageId"`
	}
	if err := decode(raw, &in); err != nil {
		return nil, notify.ErrInvalidRequest
	}
	id, err := cloudNotificationPositiveID(in.MessageID, false)
	if err != nil {
		return nil, err
	}
	row, err := repo.NewNotifyMessageRequestRepo(ctx).CloudGet(ctx, id, subject.APIKeyID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, notify.ErrMessageNotFound
	}
	if err != nil {
		return nil, err
	}
	result := cloudNotificationBase(row)
	result["type"] = row.Type
	result["channels"] = cloudNotificationChannelResults(row.NotifyMessageRequest)
	return result, nil
}

func cloudNotificationList(ctx context.Context, _ *svc.ServiceContext, subject contextx.Subject, raw []byte) (any, error) {
	if err := cloudMemberPermission(ctx, subject, "notifications.read"); err != nil {
		return nil, err
	}
	var in struct {
		Page            *int64 `json:"page"`
		Size            *int64 `json:"size"`
		MessageID       string `json:"messageId"`
		RecipientUserID string `json:"recipientUserId"`
		Status          string `json:"status"`
	}
	if err := decode(raw, &in); err != nil {
		return nil, notify.ErrInvalidRequest
	}
	page, size := int64(1), int64(20)
	if in.Page != nil {
		page = *in.Page
	}
	if in.Size != nil {
		size = *in.Size
	}
	if page < 1 || size < 1 || size > 100 || page-1 > (int64(^uint64(0)>>1))/size {
		return nil, notify.ErrInvalidRequest
	}
	if in.Status != "" && in.Status != notify.StatusAccepted && in.Status != notify.StatusSent && in.Status != notify.StatusFailed {
		return nil, notify.ErrInvalidRequest
	}
	messageID, err := cloudNotificationPositiveID(in.MessageID, true)
	if err != nil {
		return nil, err
	}
	recipientID, err := cloudNotificationPositiveID(in.RecipientUserID, true)
	if err != nil {
		return nil, err
	}
	requests := repo.NewNotifyMessageRequestRepo(ctx)
	allKeys, err := requests.CloudListMayReadAll(ctx, subject.APIKeyID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, notify.ErrNotAllowed
	}
	if err != nil {
		return nil, err
	}
	// Even a malformed historical binding may never widen App or workload scope.
	allKeys = allKeys && subject.KeyType == "personal" && subject.APIKeyAppID == "" && subject.APIKeyUsageType != repo.APIKeyUsageAppData
	rows, total, err := requests.CloudList(ctx, repo.CloudNotificationListFilter{KeyID: subject.APIKeyID, MessageID: messageID, RecipientID: recipientID, Page: page, Size: size, Status: in.Status, AllKeys: allKeys})
	if err != nil {
		return nil, err
	}
	list := []map[string]any{}
	for _, row := range rows {
		item := cloudNotificationBase(row)
		item["mode"], item["channels"] = row.Mode, cloudNotificationSelectedChannels(row.Channels)
		item["senderType"], item["senderId"], item["senderName"] = row.SenderType, row.SenderID, row.SenderName
		item["keyId"], item["title"] = strconv.FormatInt(row.KeyID, 10), row.Title
		list = append(list, item)
	}
	return map[string]any{"list": list, "total": total, "page": page, "size": size}, nil
}

func cloudNotificationPositiveID(value string, optional bool) (int64, error) {
	if value == "" && optional {
		return 0, nil
	}
	id, err := strconv.ParseInt(value, 10, 64)
	if err != nil || id <= 0 {
		return 0, notify.ErrInvalidRequest
	}
	return id, nil
}

func cloudNotificationBase(row repo.CloudNotificationRecord) map[string]any {
	result := map[string]any{
		"messageId": strconv.FormatInt(row.ID, 10), "status": row.Status,
		"createdAt":       time.UnixMilli(row.CreatedTime).UTC().Format(time.RFC3339),
		"recipientUserId": strconv.FormatInt(row.RecipientUID, 10), "recipientName": row.RecipientName,
	}
	if row.CompletedTime > 0 {
		result["completedAt"] = time.UnixMilli(row.CompletedTime).UTC().Format(time.RFC3339)
	}
	if row.Status == notify.StatusFailed {
		result["errorCode"], result["message"] = row.ErrorCode, row.Message
	}
	return result
}

func cloudNotificationSelectedChannels(raw string) []string {
	if raw == "" {
		return []string{}
	}
	return strings.Split(raw, ",")
}

func cloudNotificationChannelResults(row repo.NotifyMessageRequest) []map[string]any {
	status := row.Status
	if status != notify.StatusSent && status != notify.StatusFailed {
		status = notify.StatusAccepted
	}
	count := int64(0)
	if status == notify.StatusSent {
		count = 1
	}
	inbox := map[string]any{"channel": "inbox", "platform": "", "status": status, "targetCount": int64(1), "successCount": count}
	if status == notify.StatusFailed {
		inbox["errorCode"], inbox["message"] = row.ErrorCode, row.Message
	}
	results := []map[string]any{inbox}
	for _, channel := range cloudNotificationSelectedChannels(row.Channels) {
		name := channel
		if channel == "web" {
			name = "web_push"
		}
		if channel == "mobile" {
			name = "mobile_push"
		}
		// No provider/device pipeline exists in this edition. A completed inbox
		// must never masquerade as successful delivery to a browser or device.
		results = append(results, map[string]any{"channel": name, "platform": "", "status": "not_configured", "errorCode": "provider_not_configured", "message": "Push provider is not configured in this edition", "targetCount": int64(0), "successCount": int64(0)})
	}
	return results
}
