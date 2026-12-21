// Code scaffolded by goctl. Safe to edit.
// goctl 1.9.2-1

package launchpad

import (
	"net/http"

	"backend/internal/handler/handlerx"
	"backend/internal/svc"
)

func OpenapiLaunchpadGetMembersHandler(*svc.ServiceContext) http.HandlerFunc {
	return handlerx.CapabilityDisabled
}
