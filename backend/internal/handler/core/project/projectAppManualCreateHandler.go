// Code scaffolded by goctl. Safe to edit.
// goctl 1.9.2

package project

import (
	"net/http"

	"backend/internal/handler/handlerx"
	"backend/internal/svc"
)

func ProjectAppManualCreateHandler(*svc.ServiceContext) http.HandlerFunc {
	return handlerx.CapabilityDisabled
}
