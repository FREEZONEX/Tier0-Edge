// Code scaffolded by goctl. Safe to edit.
// goctl 1.9.2-1

package cliauth

import (
	"context"
	"net/http"
	"strings"
	"time"

	auditdomain "backend/internal/domain/audit"
	respx "backend/internal/httpx"
	"backend/internal/svc"
	"backend/internal/types"

	"github.com/zeromicro/go-zero/core/logx"
)

const (
	cliAuthStatusRateWindow = time.Minute
	cliAuthStatusMaxPerCode = 30
	cliAuthStatusMaxPerIP   = 60
)

type CliAuthStatusLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewCliAuthStatusLogic(ctx context.Context, svcCtx *svc.ServiceContext) *CliAuthStatusLogic {
	return &CliAuthStatusLogic{
		Logger: logx.WithContext(ctx),
		ctx:    ctx,
		svcCtx: svcCtx,
	}
}

func (l *CliAuthStatusLogic) CliAuthStatus(req *types.CliAuthStatusReq) (resp *types.Envelope, err error) {
	setupCode := strings.TrimSpace(req.SetupCode)
	if setupCode == "" {
		return nil, respx.NewHTTPError(http.StatusBadRequest, "setupCode is required")
	}
	if len(setupCode) < minCliAuthSetupCodeLen {
		return nil, respx.NewHTTPError(http.StatusBadRequest, "setupCode is too short")
	}
	if err := l.checkStatusRateLimit(setupCode); err != nil {
		return nil, err
	}
	return &types.Envelope{Code: 200, Msg: "", Data: loadCliAuthStatus(setupCode)}, nil
}

func (l *CliAuthStatusLogic) checkStatusRateLimit(setupCode string) error {
	if l.svcCtx == nil || l.svcCtx.App == nil || l.svcCtx.App.Cache == nil {
		return nil
	}
	codeKey := "cliauth:status-rate:code:" + normalizeCliAuthSetupCode(setupCode)
	if n, err := l.svcCtx.App.Cache.Increment(l.ctx, codeKey, cliAuthStatusRateWindow); err == nil && n > cliAuthStatusMaxPerCode {
		return respx.NewHTTPError(http.StatusTooManyRequests, "too many requests")
	}
	ip, _, _ := auditdomain.RequestInfoFrom(l.ctx)
	ip = strings.TrimSpace(ip)
	if ip != "" {
		ipKey := "cliauth:status-rate:ip:" + ip
		if n, err := l.svcCtx.App.Cache.Increment(l.ctx, ipKey, cliAuthStatusRateWindow); err == nil && n > cliAuthStatusMaxPerIP {
			return respx.NewHTTPError(http.StatusTooManyRequests, "too many requests")
		}
	}
	return nil
}
