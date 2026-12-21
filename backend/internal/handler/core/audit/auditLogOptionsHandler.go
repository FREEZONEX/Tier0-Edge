// Code scaffolded by goctl. Safe to edit.
// goctl 1.10.1

package audit

import (
	"net/http"

	"backend/internal/handler/handlerx"
	"backend/internal/svc"
)

func AuditLogOptionsHandler(*svc.ServiceContext) http.HandlerFunc { return handlerx.CapabilityDisabled }
