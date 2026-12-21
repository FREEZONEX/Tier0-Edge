// Code scaffolded by goctl. Safe to edit.
// goctl 1.9.2

package datacatalog

import (
	respx "backend/internal/httpx"
	"net/http"

	"backend/internal/logic/core/datacatalog"
	"backend/internal/svc"
	"github.com/zeromicro/go-zero/rest/httpx"
)

func OpenLineageGetHandler(svcCtx *svc.ServiceContext) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		l := datacatalog.NewOpenLineageGetLogic(r.Context(), svcCtx)
		resp, err := l.OpenLineageGet()
		if err != nil {
			respx.WriteError(w, err)
		} else {
			httpx.OkJsonCtx(r.Context(), w, resp)
		}
	}
}
