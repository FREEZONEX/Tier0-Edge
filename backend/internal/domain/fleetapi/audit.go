package fleetapi

import (
	"context"
	"encoding/json"

	auditdomain "backend/internal/domain/audit"
)

type fleetAuditRequest struct {
	NodeID           string   `json:"nodeId"`
	StreamID         string   `json:"streamId"`
	InvocationID     string   `json:"invocationId"`
	ControlCode      string   `json:"controlCode"`
	DeviceID         string   `json:"deviceId"`
	CollectionID     string   `json:"collectionId"`
	CollectionIDs    []string `json:"collectionIds"`
	Mode             string   `json:"mode"`
	Name             string   `json:"name"`
	ExceptionID      int64    `json:"exceptionId"`
	ID               string   `json:"id"`
	RolloutID        string   `json:"rolloutId"`
	BatchID          string   `json:"batchId"`
	PreviewID        string   `json:"previewId"`
	JobKey           string   `json:"jobKey"`
	State            string   `json:"state"`
	ExpectedRevision int64    `json:"expectedRevision"`
}

// recordOperationAudit 记录 Fleet 管理/部署/写回动作。只在已知安全字段上落审计，
// 不记录凭据、脚本、终端输出或业务 payload。
func (s *Service) recordOperationAudit(ctx context.Context, op string, raw []byte, value any, err error) {
	if s == nil || s.Cluster == nil {
		return
	}
	businessType, ok := fleetAuditBusinessType(op)
	if !ok {
		return
	}
	// Security Exception 成功路径由 registry 内部记录，避免重复；失败路径在此记录。
	if (op == "securityExceptionsApprove" || op == "securityExceptionsRevoke") && err == nil {
		return
	}
	var req fleetAuditRequest
	_ = json.Unmarshal(raw, &req)
	resultID, resultState, resultName := fleetAuditResult(value)
	nodeID := req.NodeID
	if nodeID == "" && op == "securityExceptionsRevoke" {
		nodeID = req.ID
	}
	if nodeID == "" && (op == "nodesCreate" || op == "enrollmentCreate") {
		nodeID = resultID
	}
	if nodeID == "" {
		nodeID = "center"
	}
	detail := map[string]any{}
	if req.StreamID != "" {
		detail["streamId"] = req.StreamID
	}
	if req.InvocationID != "" {
		detail["invocationId"] = req.InvocationID
	}
	if req.ControlCode != "" {
		detail["controlCode"] = req.ControlCode
	}
	if req.DeviceID != "" {
		detail["deviceId"] = req.DeviceID
	}
	if req.CollectionID != "" {
		detail["collectionId"] = req.CollectionID
	}
	if len(req.CollectionIDs) > 0 {
		detail["collectionCount"] = len(req.CollectionIDs)
	}
	if req.Mode != "" {
		detail["mode"] = req.Mode
	}
	if req.Name != "" {
		detail["name"] = req.Name
	}
	if req.ExceptionID > 0 {
		detail["exceptionId"] = req.ExceptionID
	}
	if req.ID != "" {
		detail["id"] = req.ID
	}
	if req.RolloutID != "" {
		detail["rolloutId"] = req.RolloutID
	}
	if req.BatchID != "" {
		detail["batchId"] = req.BatchID
	}
	if req.PreviewID != "" {
		detail["previewId"] = req.PreviewID
	}
	if req.JobKey != "" {
		detail["jobKey"] = req.JobKey
	}
	if req.State != "" {
		detail["state"] = req.State
	}
	if resultState != "" {
		detail["state"] = resultState
	}
	if resultName != "" {
		if _, exists := detail["name"]; !exists {
			detail["name"] = resultName
		}
	}
	s.Cluster.RecordFleetOperation(ctx, nodeID, op, businessType, detail, err)
}

func fleetAuditResult(value any) (id, state, name string) {
	if value == nil {
		return "", "", ""
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return "", "", ""
	}
	var result map[string]any
	if json.Unmarshal(raw, &result) != nil {
		return "", "", ""
	}
	if node, ok := result["node"].(map[string]any); ok {
		if id == "" {
			id = anyIDString(node["nodeId"])
		}
		if name == "" {
			if text, ok := node["name"].(string); ok {
				name = text
			}
		}
	}
	if intent, ok := result["intent"].(map[string]any); ok {
		if id == "" {
			id = anyIDString(intent["invocationId"])
		}
		if state == "" {
			if text, ok := intent["state"].(string); ok {
				state = text
			}
		}
		if name == "" {
			if text, ok := intent["controlCode"].(string); ok {
				name = text
			}
		}
	}
	for _, key := range []string{"nodeId", "invocationId", "id"} {
		if id == "" {
			id = anyIDString(result[key])
		}
	}
	for _, key := range []string{"state", "status"} {
		if state == "" {
			if text, ok := result[key].(string); ok {
				state = text
			}
		}
	}
	for _, key := range []string{"name", "controlCode"} {
		if name == "" {
			if text, ok := result[key].(string); ok {
				name = text
			}
		}
	}
	return id, state, name
}

func fleetAuditBusinessType(op string) (string, bool) {
	switch op {
	case "engineerRolesSave", "streamAccessSave":
		return auditdomain.BizSave, true
	case "engineerRolesDelete":
		return auditdomain.BizDelete, true
	case "controlIntentsCreate":
		return auditdomain.BizCreate, true
	case "controlIntentsConfirm":
		return auditdomain.BizConfirm, true
	case "controlGrantsSave", "storageSave", "localStorageSave", "connectionCollectionsSave",
		"alarmsRulesPut", "alarmsLocalRulesPut", "alarmsNotificationsPut", "sshProfileSave":
		return auditdomain.BizSave, true
	case "connectionAccessSave", "connectionConfigure", "nodesTokenReissue":
		return auditdomain.BizUpdate, true
	case "rolloutCreate":
		return auditdomain.BizDeploy, true
	case "rolloutCancel":
		return auditdomain.BizCancel, true
	case "rolloutRetry", "connectionReconnect":
		return auditdomain.BizRetry, true
	case "securityExceptionsApprove":
		return auditdomain.BizApprove, true
	case "securityExceptionsRevoke":
		return auditdomain.BizRevoke, true
	case "alarmsRecordsAck", "alarmsLocalRecordsAck":
		return auditdomain.BizConfirm, true
	case "nodesCreate", "enrollmentCreate":
		return auditdomain.BizCreate, true
	default:
		return "", false
	}
}
