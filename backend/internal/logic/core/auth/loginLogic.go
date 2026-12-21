// Code scaffolded by goctl. Safe to edit.
// goctl 1.9.2-1

package auth

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	auditdomain "backend/internal/domain/audit"
	loginlogdomain "backend/internal/domain/loginlog"
	respx "backend/internal/httpx"
	"backend/internal/svc"
	"backend/internal/types"

	"github.com/zeromicro/go-zero/core/logx"
)

const (
	loginLockoutWindow     = 15 * time.Minute
	loginMaxFailedPerUser  = 10
	loginMaxFailedPerIP    = 30
	loginFailUserKeyPrefix = "auth:login-fail:user:"
	loginFailIPKeyPrefix   = "auth:login-fail:ip:"
	loginFailIPUserPrefix  = "auth:login-fail:ip-user:"
)

type LoginLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewLoginLogic(ctx context.Context, svcCtx *svc.ServiceContext) *LoginLogic {
	return &LoginLogic{
		Logger: logx.WithContext(ctx),
		ctx:    ctx,
		svcCtx: svcCtx,
	}
}

// 登录事件只进登录日志（sys_user_login_log，含 IP/浏览器/OS 明细），不写操作审计。
func (l *LoginLogic) Login(req *types.LoginReq) (resp *types.Envelope, err error) {
	ip, userAgent, _ := auditdomain.RequestInfoFrom(l.ctx)
	ip = strings.TrimSpace(ip)
	username := strings.ToLower(strings.TrimSpace(req.Username))
	if l.isLoginThrottled(ip, username) {
		l.svcCtx.App.LoginLog.Record(loginlogdomain.RecordInput{
			EventType: loginlogdomain.EventLogin,
			UserName:  req.Username,
			IP:        ip,
			UserAgent: userAgent,
			Code:      http.StatusTooManyRequests,
			Msg:       "too many failed login attempts",
		})
		return nil, respx.NewHTTPError(http.StatusTooManyRequests, "too many failed login attempts, please try again later")
	}
	result, err := l.svcCtx.App.Auth.Login(l.ctx, req.Username, req.Password)
	if err != nil {
		l.recordLoginFailure(ip, username)
		l.svcCtx.App.LoginLog.Record(loginlogdomain.RecordInput{
			EventType: loginlogdomain.EventLogin,
			UserName:  req.Username,
			IP:        ip,
			UserAgent: userAgent,
			Code:      401,
			Msg:       "invalid username or password",
		})
		return nil, respx.NewHTTPError(401, "invalid username or password")
	}
	l.clearLoginFailures(ip, username)
	l.svcCtx.App.LoginLog.Record(loginlogdomain.RecordInput{
		EventType: loginlogdomain.EventLogin,
		UserID:    result.User.ID,
		UserName:  result.User.UserName,
		IP:        ip,
		UserAgent: userAgent,
		Code:      200,
	})
	return respx.Envelope(types.LoginResp{
		Token:               result.Token,
		UserId:              result.User.ID,
		UserName:            result.User.UserName,
		NickName:            result.User.NickName,
		Email:               result.User.Email,
		Phone:               result.User.Phone,
		RoleCode:            l.svcCtx.App.IAM.UserRoleCode(l.ctx, result.User.ID),
		IsRandomPwd:         result.User.IsRandomPwd,
		ForceChangePassword: result.ForceChangePassword,
		ResourceKeys:        result.ResourceKeys,
		UiActions:           result.UIActions,
		SessionExpireAt:     result.SessionExpireAt,
	}), nil
}

func (l *LoginLogic) loginFailCount(key string) int64 {
	if l.svcCtx == nil || l.svcCtx.App == nil || l.svcCtx.App.Cache == nil || key == "" {
		return 0
	}
	raw, err := l.svcCtx.App.Cache.GetString(l.ctx, key)
	if err != nil || raw == "" {
		return 0
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0
	}
	return n
}

func (l *LoginLogic) isLoginThrottled(ip, username string) bool {
	if l.svcCtx == nil || l.svcCtx.App == nil || l.svcCtx.App.Cache == nil {
		return false
	}
	if username != "" && l.loginFailCount(loginFailUserKeyPrefix+username) >= loginMaxFailedPerUser {
		return true
	}
	if ip != "" && username != "" && l.loginFailCount(loginFailIPUserPrefix+ip+":"+username) >= loginMaxFailedPerUser {
		return true
	}
	if ip != "" && l.loginFailCount(loginFailIPKeyPrefix+ip) >= loginMaxFailedPerIP {
		return true
	}
	return false
}

func (l *LoginLogic) recordLoginFailure(ip, username string) {
	if l.svcCtx == nil || l.svcCtx.App == nil || l.svcCtx.App.Cache == nil {
		return
	}
	if username != "" {
		_, _ = l.svcCtx.App.Cache.Increment(l.ctx, loginFailUserKeyPrefix+username, loginLockoutWindow)
	}
	if ip != "" && username != "" {
		_, _ = l.svcCtx.App.Cache.Increment(l.ctx, loginFailIPUserPrefix+ip+":"+username, loginLockoutWindow)
	}
	if ip != "" {
		_, _ = l.svcCtx.App.Cache.Increment(l.ctx, loginFailIPKeyPrefix+ip, loginLockoutWindow)
	}
}

func (l *LoginLogic) clearLoginFailures(ip, username string) {
	if l.svcCtx == nil || l.svcCtx.App == nil || l.svcCtx.App.Cache == nil {
		return
	}
	keys := make([]string, 0, 2)
	if username != "" {
		keys = append(keys, loginFailUserKeyPrefix+username)
	}
	if ip != "" && username != "" {
		keys = append(keys, loginFailIPUserPrefix+ip+":"+username)
	}
	if len(keys) > 0 {
		_ = l.svcCtx.App.Cache.Del(l.ctx, keys...)
	}
}
