package platform

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"

	auditdomain "backend/internal/domain/audit"
	"backend/internal/svc"
)

type platformAuditTarget struct {
	FileID       int64  `json:"fileId"`
	AssetID      int64  `json:"assetId"`
	ID           int64  `json:"id"`
	Name         string `json:"name"`
	FileName     string `json:"fileName"`
	OriginalName string `json:"originalName"`
}

// recordPlatformAudit 记录 v2 资产与 MQTT Auth 变更；read/download 只记 View，
// 不记录对象存储凭据、文件内容或下载 URL。
func recordPlatformAudit(ctx context.Context, service *svc.ServiceContext, operation string, raw []byte, data any) {
	if service == nil || service.App == nil || service.App.Audit == nil {
		return
	}
	resType, businessType, ok := platformAuditMeta(operation)
	if !ok {
		return
	}
	var req platformAuditTarget
	_ = json.Unmarshal(raw, &req)
	resultID, resultName := platformAuditResult(data)
	resID := firstNonZero(req.FileID, req.AssetID, req.ID, resultID)
	resName := firstNonEmpty(req.FileName, req.OriginalName, req.Name, resultName)
	if resName == "" && resID > 0 {
		resName = strconv.FormatInt(resID, 10)
	}
	detail := map[string]any{"operation": operation}
	if resName != "" {
		detail["name"] = resName
	}
	service.App.Audit.Record(ctx, auditdomain.RecordInput{
		ScopeType:    auditdomain.ScopeTypePlatform,
		ResType:      resType,
		ResID:        int64ID(resID),
		ResName:      resName,
		BusinessType: businessType,
		Detail:       detail,
	})
}

func platformAuditMeta(operation string) (resType, businessType string, ok bool) {
	switch operation {
	case "fileUploadCreate", "multipartCreate", "multipartParts", "multipartComplete",
		"cloudFileUpload", "cloudAssetUpload", "cloudMultipartInit", "cloudMultipartPartURLs", "cloudMultipartComplete":
		return auditdomain.ResTypeAsset, auditdomain.BizCreate, true
	case "fileDelete", "multipartAbort", "cloudFileDelete", "cloudMultipartAbort":
		return auditdomain.ResTypeAsset, auditdomain.BizDelete, true
	case "fileDownloadCreate", "cloudFileDownload", "cloudFileURL":
		return auditdomain.ResTypeAsset, auditdomain.BizView, true
	case "cloudMQTTAuthCreate":
		return auditdomain.ResTypeMQTTAuth, auditdomain.BizCreate, true
	case "cloudMQTTAuthDelete":
		return auditdomain.ResTypeMQTTAuth, auditdomain.BizDelete, true
	default:
		return "", "", false
	}
}

func platformAuditResult(data any) (int64, string) {
	if data == nil {
		return 0, ""
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return 0, ""
	}
	var value map[string]any
	if json.Unmarshal(raw, &value) != nil {
		return 0, ""
	}
	var id int64
	for _, key := range []string{"fileId", "assetId", "id"} {
		if parsed := anyInt64(value[key]); parsed > 0 {
			id = parsed
			break
		}
	}
	name := ""
	for _, key := range []string{"fileName", "originalName", "name"} {
		if text, ok := value[key].(string); ok && strings.TrimSpace(text) != "" {
			name = strings.TrimSpace(text)
			break
		}
	}
	return id, name
}

func anyInt64(value any) int64 {
	switch typed := value.(type) {
	case float64:
		return int64(typed)
	case int64:
		return typed
	case int:
		return int64(typed)
	case json.Number:
		parsed, _ := typed.Int64()
		return parsed
	case string:
		parsed, _ := strconv.ParseInt(strings.TrimSpace(typed), 10, 64)
		return parsed
	default:
		return 0
	}
}

func firstNonZero(values ...int64) int64 {
	for _, value := range values {
		if value > 0 {
			return value
		}
	}
	return 0
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func int64ID(value int64) string {
	if value <= 0 {
		return ""
	}
	return strconv.FormatInt(value, 10)
}
