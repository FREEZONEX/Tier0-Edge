package nativeapp

import (
	"context"
	"net/http"

	respx "backend/internal/httpx"
	"backend/internal/svc"
	"backend/internal/types"
)

// Generated native App handlers share this boundary. Edge has no App runtime.
func execute(context.Context, *svc.ServiceContext, string, any) (*types.Envelope, error) {
	return nil, respx.NewHTTPError(http.StatusForbidden, "PRODUCT_CAPABILITY_DISABLED")
}
