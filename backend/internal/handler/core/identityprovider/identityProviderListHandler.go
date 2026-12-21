// Code scaffolded by goctl. Safe to edit.
// goctl 1.9.2

package identityprovider

import (
	respx "backend/internal/httpx"
	"net/http"

	"backend/internal/logic/core/identityprovider"
	"backend/internal/svc"
	"github.com/zeromicro/go-zero/rest/httpx"
)

func IdentityProviderListHandler(svcCtx *svc.ServiceContext) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		l := identityprovider.NewIdentityProviderListLogic(r.Context(), svcCtx)
		resp, err := l.IdentityProviderList()
		if err != nil {
			respx.WriteError(w, err)
		} else {
			httpx.OkJsonCtx(r.Context(), w, resp)
		}
	}
}
