package fleetapi

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"

	auditdomain "backend/internal/domain/audit"
)

type nativeAuditPayload struct {
	ID             any    `json:"id"`
	EntryID        string `json:"entryId"`
	SourceID       any    `json:"sourceId"`
	StreamID       any    `json:"streamId"`
	CollectionID   any    `json:"collectionId"`
	RecordID       any    `json:"recordId"`
	AppID          any    `json:"appId"`
	KeyID          any    `json:"keyId"`
	NodeID         string `json:"nodeId"`
	RequestCode    string `json:"requestCode"`
	VersionID      any    `json:"versionId"`
	IdempotencyKey string `json:"idempotencyKey"`
	DryRun         bool   `json:"dryRun"`
	Records        []any  `json:"records"`
	Items          []struct {
		CollectionID any `json:"collectionId"`
		ID           any `json:"id"`
	} `json:"items"`
}

// recordNativeAudit 为 v2 UNS 的部署、连接器配置和写回补精确目标。
// 自动审计仍会覆盖未列出的写操作；显式记录会覆盖同一请求的自动记录。
func (s *Service) recordNativeAudit(ctx context.Context, nodeID, operation string, raw []byte, err error) {
	if s == nil || s.Audit == nil || nativeAuditSuppressed(ctx) {
		return
	}
	resType, businessType, ok := nativeAuditMeta(operation)
	if !ok {
		return
	}
	var req nativeAuditPayload
	_ = json.Unmarshal(raw, &req)
	detail := map[string]any{"operation": operation}
	if nodeID != "" {
		detail["fleetNodeId"] = nodeID
	}
	if req.IdempotencyKey != "" {
		detail["idempotencyKey"] = req.IdempotencyKey
	}
	if req.DryRun {
		detail["dryRun"] = true
	}
	businessType = nativeAuditBusinessType(operation, businessType, req.DryRun)
	if operation == "streamProgramInvoke" {
		detail["entryId"] = req.EntryID
	}
	if len(req.Records) > 0 {
		detail["recordCount"] = len(req.Records)
	}
	collectionID := anyIDString(req.CollectionID)
	if collectionID == "" && len(req.Items) > 0 {
		collectionID = anyIDString(req.Items[0].CollectionID)
	}
	if collectionID != "" {
		detail["collectionId"] = collectionID
	}
	if len(req.Items) > 0 {
		detail["itemCount"] = len(req.Items)
	}
	resID := ""
	switch resType {
	case auditdomain.ResTypeSource:
		resID = anyIDString(req.SourceID)
		if resID == "" {
			resID = anyIDString(req.ID)
		}
	case auditdomain.ResTypeStream:
		resID = anyIDString(req.StreamID)
		if resID == "" {
			resID = anyIDString(req.ID)
		}
		if resID == "" && req.VersionID != nil {
			resID = anyIDString(req.VersionID)
		}
	case auditdomain.ResTypeAppKey:
		resID = anyIDString(req.KeyID)
		if resID == "" {
			resID = anyIDString(req.AppID)
		}
	case auditdomain.ResTypeStreamRequest:
		resID = strings.TrimSpace(req.RequestCode)
	case auditdomain.ResTypeApp:
		resID = anyIDString(req.AppID)
	case auditdomain.ResTypeFleet:
		resID = strings.TrimSpace(req.NodeID)
	}
	if resID == "" && len(req.Items) > 0 {
		resID = anyIDString(req.Items[0].ID)
	}
	if resID == "" {
		resID = collectionID
	}
	resName := resID
	if err != nil {
		detail["failed"] = true
	}
	if resName == "" {
		resName = strings.TrimSpace(req.RequestCode)
	}
	s.Audit.Record(ctx, auditdomain.RecordInput{
		ScopeType:    auditdomain.ScopeTypePlatform,
		ResType:      resType,
		ResID:        resID,
		ResName:      resName,
		BusinessType: businessType,
		Detail:       detail,
	})
}

func nativeAuditMeta(operation string) (resType, businessType string, ok bool) {
	switch operation {
	case "recordTransactionExecute":
		return auditdomain.ResTypeUNS, auditdomain.BizTransact, true
	case "streamPublish":
		return auditdomain.ResTypeStream, auditdomain.BizPublish, true
	case "streamProgramDeploy":
		return auditdomain.ResTypeStream, auditdomain.BizDeploy, true
	case "streamProgramInvoke":
		return auditdomain.ResTypeStream, auditdomain.BizInvoke, true
	case "streamDocumentCreate":
		return auditdomain.ResTypeStream, auditdomain.BizCreate, true
	case "streamDocumentUpdate":
		return auditdomain.ResTypeStream, auditdomain.BizUpdate, true
	case "streamDocumentDisable", "streamProgramDisable":
		return auditdomain.ResTypeStream, auditdomain.BizDisable, true
	case "streamProgramDelete":
		return auditdomain.ResTypeStream, auditdomain.BizDelete, true
	case "streamProgramRollback":
		return auditdomain.ResTypeStream, auditdomain.BizRollback, true
	case "streamReleasesRestore":
		return auditdomain.ResTypeStream, auditdomain.BizRestore, true
	case "streamReplace":
		return auditdomain.ResTypeStream, auditdomain.BizReplace, true
	case "sourceDocumentCreate":
		return auditdomain.ResTypeSource, auditdomain.BizCreate, true
	case "sourceDocumentUpdate":
		return auditdomain.ResTypeSource, auditdomain.BizUpdate, true
	case "sourceDocumentDelete":
		return auditdomain.ResTypeSource, auditdomain.BizDelete, true
	case "sourceDocumentStateUpdate":
		return auditdomain.ResTypeSource, auditdomain.BizUpdate, true
	case "sourceNativeCredentialsUpdate":
		return auditdomain.ResTypeSource, auditdomain.BizCredential, true
	case "sourceProbe", "sourceDiscover":
		return auditdomain.ResTypeSource, auditdomain.BizProbe, true
	case "sourceReplace":
		return auditdomain.ResTypeSource, auditdomain.BizReplace, true
	case "appKeyCreate":
		return auditdomain.ResTypeAppKey, auditdomain.BizCreate, true
	case "appKeyRevoke":
		return auditdomain.ResTypeAppKey, auditdomain.BizRevoke, true
	case "streamRequestGrantSet":
		return auditdomain.ResTypeStreamRequest, auditdomain.BizSave, true
	case "appStreamPolicyUpdate":
		return auditdomain.ResTypeApp, auditdomain.BizUpdate, true
	case "edgeConfigUpdate":
		return auditdomain.ResTypeFleet, auditdomain.BizUpdate, true
	case "namespaceCopy":
		return auditdomain.ResTypeUNS, auditdomain.BizCopy, true
	case "autoIndexPin":
		return auditdomain.ResTypeUNS, auditdomain.BizUpdate, true
	case "autoIndexDisable":
		return auditdomain.ResTypeUNS, auditdomain.BizDisable, true
	case "appCreate":
		return auditdomain.ResTypeApp, auditdomain.BizCreate, true
	case "appUpdate":
		return auditdomain.ResTypeApp, auditdomain.BizUpdate, true
	case "appReplace":
		return auditdomain.ResTypeApp, auditdomain.BizReplace, true
	case "appGrantsUpdate", "appNavigationUpdate", "appMembersUpdate", "appRolesUpdate":
		return auditdomain.ResTypeApp, auditdomain.BizUpdate, true
	case "appCollectionsSchemaReplace":
		return auditdomain.ResTypeUNS, auditdomain.BizReplace, true
	case "appCollectionsArchive":
		return auditdomain.ResTypeUNS, auditdomain.BizDisable, true
	case "appCollectionsRestore":
		return auditdomain.ResTypeUNS, auditdomain.BizRestore, true
	case "metadataInsertOne":
		return auditdomain.ResTypeUNS, auditdomain.BizCreate, true
	case "metadataUpdateOne", "metadataReplaceOne", "metadataUpdateMany", "metadataBulkWrite", "metadataTransact":
		return auditdomain.ResTypeUNS, auditdomain.BizUpdate, true
	case "metadataDeleteOne", "metadataDeleteMany", "metadataPurge":
		return auditdomain.ResTypeUNS, auditdomain.BizDelete, true
	case "metadataRestore", "metadataRevisionsRollback":
		return auditdomain.ResTypeUNS, auditdomain.BizRestore, true
	default:
		return "", "", false
	}
}

func anyIDString(value any) string {
	switch typed := value.(type) {
	case string:
		return strings.TrimSpace(typed)
	case json.Number:
		return typed.String()
	case float64:
		return strconv.FormatInt(int64(typed), 10)
	case int64:
		return strconv.FormatInt(typed, 10)
	case int:
		return strconv.Itoa(typed)
	default:
		return ""
	}
}

// nativeAuditBusinessType must not report a dry-run preview as a successful
// write-back; the operation is still audited, but as a validation.
func nativeAuditBusinessType(_ string, businessType string, dryRun bool) string {
	if dryRun {
		return auditdomain.BizValidate
	}
	return businessType
}

type suppressNativeAuditKey struct{}

// WithNativeAuditSuppressed marks internal rollout steps: the outer Fleet
// operation already records its own audit, so per-step Create/Update rows would
// mislabel a deployment as a create.
func WithNativeAuditSuppressed(ctx context.Context) context.Context {
	return context.WithValue(ctx, suppressNativeAuditKey{}, true)
}

func nativeAuditSuppressed(ctx context.Context) bool {
	suppressed, _ := ctx.Value(suppressNativeAuditKey{}).(bool)
	return suppressed
}
