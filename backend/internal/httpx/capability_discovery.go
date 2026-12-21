package httpx

import (
	"net/http"

	zerohttp "github.com/zeromicro/go-zero/rest/httpx"
)

func IsCapabilityDiscovery(r *http.Request) bool {
	return r.URL.Path == "/openapi/v2/capabilities/discover" || r.URL.Path == "/api/core/v2/capabilities/discover"
}

// Only discovery uses the frozen direct error contract. Other APIs retain their envelopes.
func WriteCapabilityDiscoveryError(w http.ResponseWriter, r *http.Request, status int, code, message string) bool {
	if !IsCapabilityDiscovery(r) {
		return false
	}
	// Discovery 2.0 shares Cloud's fixed public errors. Keep adapter and
	// middleware internals out of the public contract, including parse details.
	switch {
	case status == http.StatusUnauthorized:
		code, message = "INVALID_CREDENTIAL", "invalid credential"
	case status == http.StatusForbidden:
		code, message = "CAPABILITY_FORBIDDEN", "capability access forbidden"
	case status == http.StatusBadRequest || status == http.StatusRequestEntityTooLarge || status == http.StatusUnsupportedMediaType:
		status, code, message = http.StatusBadRequest, "CAPABILITY_INVALID_REQUEST", "invalid capability discovery request"
	case status == http.StatusServiceUnavailable:
		code, message = "CAPABILITY_UNAVAILABLE", "capability assessment unavailable"
	default:
		status, code, message = http.StatusInternalServerError, "CAPABILITY_INTERNAL_ERROR", "internal capability error"
	}
	w.Header().Set("Cache-Control", "no-store")
	zerohttp.WriteJson(w, status, map[string]string{"errorCode": code, "message": message})
	return true
}
