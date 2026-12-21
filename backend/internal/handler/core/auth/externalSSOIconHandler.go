package auth

import (
	"net/http"

	"backend/internal/svc"
	"backend/internal/types"
	"github.com/zeromicro/go-zero/rest/httpx"
)

func ExternalSSOIconHandler(svcCtx *svc.ServiceContext) http.HandlerFunc {
	return externalSSOHandler(svcCtx, func(w http.ResponseWriter, r *http.Request) {
		var req types.IdentityProviderPathReq
		if httpx.Parse(r, &req) != nil {
			http.NotFound(w, r)
			return
		}
		data, contentType, err := svcCtx.App.OIDC.PublicProviderIcon(r.Context(), req.Provider, svcCtx.App.Asset)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		_, _ = w.Write(data)
	})
}
