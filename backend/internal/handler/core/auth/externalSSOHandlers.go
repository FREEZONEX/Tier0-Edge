package auth

import (
	"net/http"
	"strings"

	"backend/internal/svc"
	"github.com/zeromicro/go-zero/rest/pathvar"
)

func externalSSOHandler(c *svc.ServiceContext, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if c == nil || !c.Config.ExternalLoginEnabled() || c.App == nil || c.App.OIDC == nil || !strings.HasPrefix(pathvar.Vars(r)["provider"], "oidc_") {
			http.NotFound(w, r)
			return
		}
		next(w, r)
	}
}

func ExternalSSOStartHandler(c *svc.ServiceContext) http.HandlerFunc {
	return externalSSOHandler(c, OIDCSSOStartHandler(c))
}
func ExternalSSOCallbackHandler(c *svc.ServiceContext) http.HandlerFunc {
	return externalSSOHandler(c, OIDCSSOCallbackHandler(c))
}
func ExternalSSOPendingHandler(c *svc.ServiceContext) http.HandlerFunc {
	return externalSSOHandler(c, OIDCSSOPendingHandler(c))
}
func ExternalSSOUsernameAvailabilityHandler(c *svc.ServiceContext) http.HandlerFunc {
	return externalSSOHandler(c, OIDCSSOUsernameAvailabilityHandler(c))
}
func ExternalSSOCompleteHandler(c *svc.ServiceContext) http.HandlerFunc {
	return externalSSOHandler(c, OIDCSSOCompleteHandler(c))
}
func ExternalSSOLinkHandler(c *svc.ServiceContext) http.HandlerFunc {
	return externalSSOHandler(c, OIDCSSOLinkHandler(c))
}
