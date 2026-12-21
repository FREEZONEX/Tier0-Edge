// Code scaffolded by goctl. Safe to edit.
// goctl 1.9.2

package identityprovider

import (
	respx "backend/internal/httpx"
	"net/http"

	"backend/internal/logic/core/identityprovider"
	"backend/internal/svc"
	"backend/internal/types"
	"github.com/zeromicro/go-zero/rest/httpx"
)

func IdentityProviderDeleteHandler(svcCtx *svc.ServiceContext) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req types.IdentityProviderPathReq
		if err := httpx.Parse(r, &req); err != nil {
			respx.WriteError(w, respx.NewHTTPError(http.StatusBadRequest, "invalid request: "+err.Error()))
			return
		}

		l := identityprovider.NewIdentityProviderDeleteLogic(r.Context(), svcCtx)
		resp, err := l.IdentityProviderDelete(&req)
		if err != nil {
			respx.WriteError(w, err)
		} else {
			httpx.OkJsonCtx(r.Context(), w, resp)
		}
	}
}
