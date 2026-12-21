package project

import (
	"net/http"

	"backend/internal/handler/handlerx"
	"backend/internal/svc"
)

func ProjectAppImportPreviewHandler(*svc.ServiceContext) http.HandlerFunc {
	return handlerx.CapabilityDisabled
}
