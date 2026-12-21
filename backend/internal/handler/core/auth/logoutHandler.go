// Code scaffolded by goctl. Safe to edit.
// goctl 1.9.2-1

package auth

import (
	respx "backend/internal/httpx"
	gozerohttpx "github.com/zeromicro/go-zero/rest/httpx"
	"net/http"

	"backend/internal/logic/core/auth"
	"backend/internal/svc"
)

func LogoutHandler(svcCtx *svc.ServiceContext) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := svcCtx.App.Auth.RevokeBrowserSession(r); err != nil {
			respx.WriteError(w, respx.NewHTTPError(http.StatusServiceUnavailable, "could not revoke browser session"))
			return
		}
		l := auth.NewLogoutLogic(r.Context(), svcCtx)
		resp, err := l.Logout()
		if err != nil {
			respx.WriteError(w, err)
			return
		}
		respx.ClearBrowserSession(w, respx.BrowserSessionSecure(r, svcCtx.Config.AppGateway.Scheme))
		gozerohttpx.OkJson(w, resp)
	}
}
