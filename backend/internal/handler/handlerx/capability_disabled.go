package handlerx

import (
	"net/http"

	respx "backend/internal/httpx"
)

// CapabilityDisabled rejects unavailable Edge routes that remain in the shared API contract.
func CapabilityDisabled(w http.ResponseWriter, _ *http.Request) {
	respx.WriteError(w, respx.NewHTTPError(http.StatusForbidden, "PRODUCT_CAPABILITY_DISABLED"))
}
