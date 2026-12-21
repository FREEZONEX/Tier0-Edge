// Code scaffolded by goctl. Safe to edit.

package launchpad

import (
	"net/http"

	"backend/internal/handler/handlerx"
	"backend/internal/svc"
)

func LaunchpadFavoriteListHandler(*svc.ServiceContext) http.HandlerFunc {
	return handlerx.CapabilityDisabled
}
