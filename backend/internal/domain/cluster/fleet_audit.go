package cluster

import (
	"context"
	"strconv"

	"backend/internal/contextx"
	auditdomain "backend/internal/domain/audit"
)

func (s *Service) RecordFleetAction(ctx context.Context, nodeID, action string, detail map[string]any, err error) {
	s.RecordFleetOperation(ctx, nodeID, action, auditdomain.BizUpdate, detail, err)
}

// RecordFleetOperation records a Fleet management, deployment or write-back
// action with its real business action. Callers must pass only safe metadata.
func (s *Service) RecordFleetOperation(ctx context.Context, nodeID, action, businessType string, detail map[string]any, err error) {
	actor, ok := contextx.SubjectFrom(ctx)
	if !ok || s.audit == nil {
		return
	}
	code := 200
	if err != nil {
		code = 400
	}
	if detail == nil {
		detail = map[string]any{}
	}
	detail["action"] = action
	if businessType == "" {
		businessType = auditdomain.BizUpdate
	}
	name := actor.UserName
	if name == "" {
		name = strconv.FormatInt(actor.UserID, 10)
	}
	input := auditdomain.RecordInput{
		ScopeType: auditdomain.ScopeTypePlatform, ResType: auditdomain.ResTypeFleet,
		ResID: nodeID, ResName: nodeID, BusinessType: businessType, Code: code, Detail: detail,
	}
	// HTTP 请求已有 audit state 时写入 state，由响应统一补齐结果码并覆盖自动审计；
	// 后台/非 HTTP 调用直接落库。
	if auditdomain.StateFromContext(ctx) != nil {
		s.audit.Record(ctx, input)
		return
	}
	s.audit.RecordDirect(&auditdomain.Operator{ID: strconv.FormatInt(actor.UserID, 10), Name: name}, input)
}
