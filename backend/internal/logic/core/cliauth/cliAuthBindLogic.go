// Code scaffolded by goctl. Safe to edit.
// goctl 1.9.2-1

package cliauth

import (
	"context"
	"net/http"
	"strings"

	"backend/internal/contextx"
	respx "backend/internal/httpx"
	"backend/internal/logic/logicx"
	"backend/internal/repo"
	"backend/internal/svc"
	"backend/internal/types"

	"github.com/zeromicro/go-zero/core/logx"
)

type CliAuthBindLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewCliAuthBindLogic(ctx context.Context, svcCtx *svc.ServiceContext) *CliAuthBindLogic {
	return &CliAuthBindLogic{
		Logger: logx.WithContext(ctx),
		ctx:    ctx,
		svcCtx: svcCtx,
	}
}

func (l *CliAuthBindLogic) CliAuthBind(req *types.CliAuthBindReq) (resp *types.Envelope, err error) {
	setupCode := strings.TrimSpace(req.SetupCode)
	if setupCode == "" {
		return nil, respx.NewHTTPError(http.StatusBadRequest, "setupCode is required")
	}
	if len(setupCode) < minCliAuthSetupCodeLen {
		return nil, respx.NewHTTPError(http.StatusBadRequest, "setupCode is too short")
	}
	subject, ok := contextx.SubjectFrom(l.ctx)
	if !ok || subject.UserID <= 0 {
		return nil, respx.NewHTTPError(http.StatusUnauthorized, "unauthorized")
	}
	isAdmin := l.svcCtx != nil && l.svcCtx.App != nil && l.svcCtx.App.IAM != nil &&
		l.svcCtx.App.IAM.IsAdmin(l.ctx, subject.UserID)
	if !isAdmin {
		allowed := false
		if l.svcCtx != nil && l.svcCtx.App != nil && l.svcCtx.App.Permission != nil {
			var permErr error
			allowed, _, permErr = l.svcCtx.App.Permission.Allow(l.ctx, subject, "api", http.MethodPost, "/api/core/common/api-keys")
			if permErr != nil {
				logx.WithContext(l.ctx).Errorf("cli-auth permission check failed user=%d: %v", subject.UserID, permErr)
				return nil, respx.NewHTTPError(http.StatusInternalServerError, "internal server error")
			}
		}
		if !allowed {
			return nil, respx.NewHTTPError(http.StatusForbidden, "forbidden")
		}
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = "cli-" + strings.ToLower(setupCode)
	}
	permissionInput := strings.TrimSpace(req.Permission)
	if permissionInput == "" {
		permissionInput = repo.APIKeyPermissionFull
	}
	permission := repo.NormalizeAPIKeyPermission(permissionInput)
	data, err := l.svcCtx.App.APIKey.Create(l.ctx, name, subject.UserID, permission, "cli", "personal", nil)
	if err != nil {
		return nil, logicx.Error(err)
	}
	result := types.CliAuthBindResp{
		ApiKey:        mapString(data, "apiKey"),
		Name:          mapString(data, "name"),
		Permission:    mapString(data, "permission"),
		WorkspaceName: "default",
	}
	storeCliAuthCompleted(setupCode, result)
	return respx.Envelope(result), nil
}

func mapString(data map[string]any, key string) string {
	if data == nil {
		return ""
	}
	if value, ok := data[key].(string); ok {
		return value
	}
	return ""
}
