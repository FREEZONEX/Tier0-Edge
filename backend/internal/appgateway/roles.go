package appgateway

import (
	"net/http"
	"strings"
)

// 网关注入头（与 cloud tier0_headers.go 完全一致的三件套）
const (
	headerXTier0Runtime       = "X-Tier0-Runtime"
	headerXTier0BusinessRoles = "X-Tier0-Business-Roles"
	headerXTier0ActiveRole    = "X-Tier0-Active-Role"

	runtimeValueDeployed = "deployed"
)

// StripInjectedHeaders 剥离客户端伪造的网关注入头（对齐 cloud B4）。
func StripInjectedHeaders(r *http.Request) {
	for key := range r.Header {
		lower := strings.ToLower(key)
		if strings.HasPrefix(lower, "x-tier0-") || strings.HasPrefix(lower, "x-app-user-") {
			r.Header.Del(key)
		}
	}
	r.Header.Del("user")
}

func SetRuntimeRoleHeaders(r *http.Request, roles []string) {
	r.Header.Set(headerXTier0Runtime, runtimeValueDeployed)
	r.Header.Set(headerXTier0BusinessRoles, strings.Join(roles, ","))
	r.Header.Del(headerXTier0ActiveRole)
	if len(roles) > 0 {
		r.Header.Set(headerXTier0ActiveRole, roles[0])
	}
}
