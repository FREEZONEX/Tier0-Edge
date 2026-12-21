package auth

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"time"

	auditdomain "backend/internal/domain/audit"
	domainauth "backend/internal/domain/auth"
	loginlogdomain "backend/internal/domain/loginlog"
	respx "backend/internal/httpx"
	"backend/internal/logic/logicx"
	"backend/internal/svc"
	"backend/internal/types"
	gozerohttpx "github.com/zeromicro/go-zero/rest/httpx"
)

const (
	oidcStateCookie   = "oidc_sso_state"
	oidcBindingCookie = "oidc_sso_binding"
	oidcLoginPath     = "/tier0-login"
)

func OIDCSSOStartHandler(svcCtx *svc.ServiceContext) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req types.ExternalSSOStartReq
		if !parseOIDCRequest(w, r, &req) {
			return
		}
		result, err := svcCtx.App.OIDC.AuthorizationURL(r.Context(), req.Provider, req.RedirectUri)
		if err != nil {
			redirectOIDCError(w, r, req.Provider, err)
			return
		}
		setOIDCCookie(w, svcCtx, req.Provider, oidcStateCookie, result.BrowserBinding, 10*time.Minute, http.SameSiteLaxMode)
		http.Redirect(w, r, result.AuthorizationURL, http.StatusFound)
	}
}

func OIDCSSOCallbackHandler(svcCtx *svc.ServiceContext) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req types.ExternalSSOCallbackReq
		if !parseOIDCRequest(w, r, &req) {
			return
		}
		result, err := svcCtx.App.OIDC.Callback(r.Context(), req.Provider, req.State, req.Code, req.Error, oidcCookie(r, oidcStateCookie))
		clearOIDCCookie(w, svcCtx, req.Provider, oidcStateCookie, http.SameSiteLaxMode)
		if err != nil {
			redirectOIDCError(w, r, req.Provider, err)
			return
		}
		if result.Login != nil {
			recordOIDCLogin(r.Context(), svcCtx, *result.Login)
			expires, _ := time.Parse(time.RFC3339, result.Login.SessionExpireAt)
			respx.SetBrowserSession(w, result.Login.Token, expires, respx.BrowserSessionSecure(r, svcCtx.Config.AppGateway.Scheme))
			// The login page resolves permissions and the default home using the platform session.
			query := url.Values{"ssoComplete": {"1"}, "ssoProvider": {req.Provider}}
			if result.RedirectURI != "" {
				query.Set("redirectUri", result.RedirectURI)
			}
			http.Redirect(w, r, oidcLoginPath+"?"+query.Encode(), http.StatusFound)
			return
		}
		setOIDCCookie(w, svcCtx, req.Provider, oidcBindingCookie, result.PendingBinding, 15*time.Minute, http.SameSiteStrictMode)
		query := url.Values{"ssoTicket": {result.PendingTicket}, "ssoProvider": {req.Provider}}
		http.Redirect(w, r, oidcLoginPath+"?"+query.Encode(), http.StatusFound)
	}
}

func OIDCSSOPendingHandler(svcCtx *svc.ServiceContext) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req types.ExternalSSOPendingReq
		if !parseOIDCRequest(w, r, &req) {
			return
		}
		view, err := svcCtx.App.OIDC.Pending(r.Context(), req.Provider, req.Ticket, oidcCookie(r, oidcBindingCookie))
		if err != nil {
			respx.WriteError(w, oidcHTTPError(err))
			return
		}
		gozerohttpx.OkJsonCtx(r.Context(), w, respx.Envelope(map[string]any{"displayName": view.DisplayName, "email": view.Email, "suggestedUsername": view.SuggestedUsername, "allowRegistration": view.AllowRegistration, "mfaAuthenticated": view.MFAAuthenticated, "redirectUri": view.RedirectURI}))
	}
}

func OIDCSSOUsernameAvailabilityHandler(svcCtx *svc.ServiceContext) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req types.ExternalSSOUsernameAvailabilityReq
		if !parseOIDCRequest(w, r, &req) {
			return
		}
		available, err := svcCtx.App.OIDC.UsernameAvailable(r.Context(), req.Provider, req.Ticket, oidcCookie(r, oidcBindingCookie), req.Username)
		if err != nil {
			respx.WriteError(w, oidcHTTPError(err))
			return
		}
		gozerohttpx.OkJsonCtx(r.Context(), w, respx.Envelope(map[string]any{"available": available}))
	}
}

func OIDCSSOCompleteHandler(svcCtx *svc.ServiceContext) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req types.ExternalSSOCompleteReq
		if !parseOIDCRequest(w, r, &req) {
			return
		}
		result, err := svcCtx.App.OIDC.CompleteRegistration(r.Context(), req.Provider, req.Ticket, oidcCookie(r, oidcBindingCookie), req.Username)
		if err != nil {
			respx.WriteError(w, oidcHTTPError(err))
			return
		}
		writeOIDCLogin(w, r, svcCtx, req.Provider, result)
	}
}

func OIDCSSOLinkHandler(svcCtx *svc.ServiceContext) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req types.ExternalSSOLinkReq
		if !parseOIDCRequest(w, r, &req) {
			return
		}
		result, err := svcCtx.App.OIDC.LinkIdentity(r.Context(), req.Provider, req.Ticket, oidcCookie(r, oidcBindingCookie), req.Username, req.Password)
		if err != nil {
			respx.WriteError(w, oidcHTTPError(err))
			return
		}
		writeOIDCLogin(w, r, svcCtx, req.Provider, result)
	}
}

func writeOIDCLogin(w http.ResponseWriter, r *http.Request, svcCtx *svc.ServiceContext, provider string, result domainauth.LoginResult) {
	resp := oidcLoginEnvelope(r.Context(), svcCtx, result)
	if err := setLoginSession(w, r, svcCtx, resp); err != nil {
		respx.WriteError(w, err)
		return
	}
	clearOIDCCookie(w, svcCtx, provider, oidcBindingCookie, http.SameSiteStrictMode)
	gozerohttpx.OkJsonCtx(r.Context(), w, resp)
}

func parseOIDCRequest(w http.ResponseWriter, r *http.Request, req any) bool {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if err := respx.CheckBrowserOrigin(r); err != nil {
		respx.WriteError(w, err)
		return false
	}
	if err := gozerohttpx.Parse(r, req); err != nil {
		respx.WriteError(w, respx.NewHTTPError(http.StatusBadRequest, "invalid request: "+err.Error()))
		return false
	}
	return true
}

func oidcCookie(r *http.Request, name string) string {
	cookie, err := r.Cookie(name)
	if err != nil {
		return ""
	}
	return cookie.Value
}

func setOIDCCookie(w http.ResponseWriter, svcCtx *svc.ServiceContext, providerID, name, value string, ttl time.Duration, sameSite http.SameSite) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, Path: "/api/core/auth/sso/" + url.PathEscape(providerID), HttpOnly: true, Secure: svcCtx.App.OIDC.CookieSecure(), SameSite: sameSite, MaxAge: int(ttl.Seconds()), Expires: time.Now().Add(ttl)})
}

func clearOIDCCookie(w http.ResponseWriter, svcCtx *svc.ServiceContext, providerID, name string, sameSite http.SameSite) {
	http.SetCookie(w, &http.Cookie{Name: name, Path: "/api/core/auth/sso/" + url.PathEscape(providerID), HttpOnly: true, Secure: svcCtx.App.OIDC.CookieSecure(), SameSite: sameSite, MaxAge: -1, Expires: time.Unix(1, 0)})
}

func redirectOIDCError(w http.ResponseWriter, r *http.Request, providerID string, err error) {
	code := "unavailable"
	switch {
	case errors.Is(err, domainauth.ErrOIDCDisabled):
		code = "disabled"
	case errors.Is(err, domainauth.ErrOIDCStateInvalid):
		code = "invalid_state"
	case errors.Is(err, domainauth.ErrOIDCIdentityInvalid):
		code = "identity_rejected"
	case errors.Is(err, domainauth.ErrOIDCIdentityConflict):
		code = "identity_conflict"
	}
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, oidcLoginPath+"?"+url.Values{"ssoProvider": {providerID}, "ssoError": {code}}.Encode(), http.StatusFound)
}

func oidcLoginEnvelope(ctx context.Context, svcCtx *svc.ServiceContext, result domainauth.LoginResult) *types.Envelope {
	recordOIDCLogin(ctx, svcCtx, result)
	return respx.Envelope(types.LoginResp{Token: result.Token, UserId: result.User.ID, UserName: result.User.UserName, NickName: result.User.NickName, Email: result.User.Email, Phone: result.User.Phone, RoleCode: svcCtx.App.IAM.UserRoleCode(ctx, result.User.ID), IsRandomPwd: result.User.IsRandomPwd, ForceChangePassword: result.ForceChangePassword, ResourceKeys: result.ResourceKeys, UiActions: result.UIActions, SessionExpireAt: result.SessionExpireAt})
}

func recordOIDCLogin(ctx context.Context, svcCtx *svc.ServiceContext, result domainauth.LoginResult) {
	ip, agent, _ := auditdomain.RequestInfoFrom(ctx)
	svcCtx.App.LoginLog.Record(loginlogdomain.RecordInput{EventType: loginlogdomain.EventLogin, UserID: result.User.ID, UserName: result.User.UserName, IP: ip, UserAgent: agent, Code: 200})
}

func oidcHTTPError(err error) error {
	switch {
	case errors.Is(err, domainauth.ErrOIDCDisabled):
		return respx.NewHTTPError(404, err.Error())
	case errors.Is(err, domainauth.ErrOIDCStateInvalid), errors.Is(err, domainauth.ErrOIDCIdentityInvalid), errors.Is(err, domainauth.ErrOIDCPendingInvalid), errors.Is(err, domainauth.ErrOIDCUsernameInvalid):
		return respx.NewHTTPError(400, err.Error())
	case errors.Is(err, domainauth.ErrOIDCLinkUnauthorized):
		return respx.NewHTTPError(401, err.Error())
	case errors.Is(err, domainauth.ErrOIDCRegistrationDisabled):
		return respx.NewHTTPError(403, err.Error())
	case errors.Is(err, domainauth.ErrOIDCLinkAttempts):
		return respx.NewHTTPError(429, err.Error())
	case errors.Is(err, domainauth.ErrOIDCIdentityConflict), errors.Is(err, domainauth.ErrOIDCUsernameTaken), errors.Is(err, domainauth.ErrOIDCRegistrationBusy):
		return respx.NewHTTPError(409, err.Error())
	case errors.Is(err, domainauth.ErrOIDCUnavailable):
		return respx.NewHTTPError(503, domainauth.ErrOIDCUnavailable.Error())
	default:
		return logicx.Error(err)
	}
}
