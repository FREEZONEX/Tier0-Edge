package sourcestream

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"

	auditdomain "backend/internal/domain/audit"
	"backend/internal/svc"
	"backend/internal/types"
)

// recordSourceStreamAudit 记录 v1 OpenAPI Source/Stream 管理动作。
// 只记录部署、配置、凭据、停用、回滚和写回调用；list/detail/validate/probe 不落审计。
func recordSourceStreamAudit(ctx context.Context, service *svc.ServiceContext, action string, request any, resp *types.SourceStreamEnvelope) {
	if service == nil || service.App == nil || service.App.Audit == nil {
		return
	}
	resType, businessType, ok := sourceStreamAuditMeta(action)
	if !ok {
		return
	}
	resID, resName, detail := sourceStreamAuditTarget(action, request)
	if resID == "" {
		resID = envelopeResourceID(resp)
	}
	if resName == "" {
		resName = resID
	}
	if detail == nil {
		detail = map[string]any{}
	}
	detail["action"] = action
	service.App.Audit.Record(ctx, auditdomain.RecordInput{
		ScopeType:    auditdomain.ScopeTypePlatform,
		ResType:      resType,
		ResID:        resID,
		ResName:      resName,
		BusinessType: businessType,
		Detail:       detail,
	})
}

func sourceStreamAuditMeta(action string) (resType, businessType string, ok bool) {
	switch action {
	case "OpenapiSourceCreate":
		return auditdomain.ResTypeSource, auditdomain.BizCreate, true
	case "OpenapiSourceUpdate":
		return auditdomain.ResTypeSource, auditdomain.BizUpdate, true
	case "OpenapiSourceDelete":
		return auditdomain.ResTypeSource, auditdomain.BizDelete, true
	case "OpenapiSourceCredentialSave", "OpenapiSourceOAuthStart", "OpenapiSourceOAuthComplete":
		return auditdomain.ResTypeSource, auditdomain.BizCredential, true
	case "OpenapiStreamCreate":
		return auditdomain.ResTypeStream, auditdomain.BizCreate, true
	case "OpenapiStreamUpdate":
		return auditdomain.ResTypeStream, auditdomain.BizUpdate, true
	case "OpenapiStreamDelete":
		return auditdomain.ResTypeStream, auditdomain.BizDelete, true
	case "OpenapiStreamDeploy":
		return auditdomain.ResTypeStream, auditdomain.BizDeploy, true
	case "OpenapiStreamDisable":
		return auditdomain.ResTypeStream, auditdomain.BizDisable, true
	case "OpenapiStreamRollback":
		return auditdomain.ResTypeStream, auditdomain.BizRollback, true
	case "OpenapiStreamInvoke":
		return auditdomain.ResTypeStream, auditdomain.BizInvoke, true
	default:
		return "", "", false
	}
}

func sourceStreamAuditTarget(action string, request any) (resID, resName string, detail map[string]any) {
	detail = map[string]any{}
	switch req := request.(type) {
	case *types.SourceSaveReq:
		resID = int64String(req.SourceId)
		resName = documentName(req.Document)
		detail["sourceId"] = resID
	case *types.SourceMutationReq:
		resID = int64String(req.SourceId)
		detail["sourceId"] = resID
	case *types.SourceCredentialSaveReq:
		resID = int64String(req.SourceId)
		detail["sourceId"] = resID
		if strings.TrimSpace(req.Kind) != "" {
			detail["credentialKind"] = req.Kind
		}
	case *types.SourceOAuthStartReq:
		resID = int64String(req.SourceId)
		detail["sourceId"] = resID
	case *types.SourceOAuthCompleteReq:
		resID = int64String(req.SourceId)
		detail["sourceId"] = resID
	case *types.StreamSaveReq:
		resID = int64String(req.StreamId)
		resName = documentName(req.Document)
		detail["streamId"] = resID
	case *types.StreamMutationReq:
		resID = int64String(req.StreamId)
		detail["streamId"] = resID
	case *types.StreamDeployReq:
		resID = int64String(req.StreamId)
		detail["streamId"] = resID
	case *types.StreamRollbackReq:
		resID = int64String(req.StreamId)
		detail["streamId"] = resID
		detail["versionId"] = int64String(req.VersionId)
	case *types.StreamInvokeReq:
		resID = int64String(req.StreamId)
		detail["streamId"] = resID
		if strings.TrimSpace(req.EntryId) != "" {
			detail["entryId"] = req.EntryId
		}
	}
	if resID == "" {
		delete(detail, "sourceId")
		delete(detail, "streamId")
	}
	if action == "" {
		detail["action"] = ""
	}
	return resID, resName, detail
}

func envelopeResourceID(resp *types.SourceStreamEnvelope) string {
	if resp == nil || resp.Data == nil {
		return ""
	}
	raw, err := json.Marshal(resp.Data)
	if err != nil {
		return ""
	}
	var value map[string]any
	if json.Unmarshal(raw, &value) != nil {
		return ""
	}
	for _, key := range []string{"id", "sourceId", "streamId", "recordId", "collectionId"} {
		if id := anyID(value[key]); id != "" {
			return id
		}
	}
	return ""
}

func documentName(document any) string {
	if document == nil {
		return ""
	}
	raw, err := json.Marshal(document)
	if err != nil {
		return ""
	}
	var value map[string]any
	if json.Unmarshal(raw, &value) != nil {
		return ""
	}
	for _, key := range []string{"name", "displayName", "title", "alias"} {
		if text, ok := value[key].(string); ok && strings.TrimSpace(text) != "" {
			return strings.TrimSpace(text)
		}
	}
	return ""
}

func anyID(value any) string {
	switch typed := value.(type) {
	case string:
		return strings.TrimSpace(typed)
	case float64:
		return strconv.FormatInt(int64(typed), 10)
	case int64:
		return strconv.FormatInt(typed, 10)
	case int:
		return strconv.Itoa(typed)
	case json.Number:
		return typed.String()
	default:
		return ""
	}
}

func int64String(value int64) string {
	if value <= 0 {
		return ""
	}
	return strconv.FormatInt(value, 10)
}
