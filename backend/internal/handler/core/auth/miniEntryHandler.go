package auth

import (
	"net/http"

	"backend/internal/handler/handlerx"
	"backend/internal/svc"
)

func MiniEntryHandler(*svc.ServiceContext) http.HandlerFunc { return handlerx.CapabilityDisabled }
