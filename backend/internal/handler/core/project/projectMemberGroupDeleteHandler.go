// Code scaffolded by goctl. Safe to edit.
// goctl 1.10.1

package project

import (
	"net/http"

	"backend/internal/handler/handlerx"
	"backend/internal/svc"
)

func ProjectMemberGroupDeleteHandler(*svc.ServiceContext) http.HandlerFunc {
	return handlerx.CapabilityDisabled
}
