package project

import (
	"net/http"

	"backend/internal/handler/handlerx"
	"backend/internal/svc"
)

func ProjectAppListHandler(*svc.ServiceContext) http.HandlerFunc { return handlerx.CapabilityDisabled }

func ProjectUnsListHandler(*svc.ServiceContext) http.HandlerFunc { return handlerx.CapabilityDisabled }

func ProjectFlowListHandler(*svc.ServiceContext) http.HandlerFunc { return handlerx.CapabilityDisabled }

func ProjectMemberListHandler(*svc.ServiceContext) http.HandlerFunc {
	return handlerx.CapabilityDisabled
}

func ProjectMemberCreateHandler(*svc.ServiceContext) http.HandlerFunc {
	return handlerx.CapabilityDisabled
}

func ProjectMemberUpdateHandler(*svc.ServiceContext) http.HandlerFunc {
	return handlerx.CapabilityDisabled
}

func ProjectMemberDeleteHandler(*svc.ServiceContext) http.HandlerFunc {
	return handlerx.CapabilityDisabled
}

func ProjectRoleListHandler(*svc.ServiceContext) http.HandlerFunc { return handlerx.CapabilityDisabled }

func ProjectAppImportHandler(*svc.ServiceContext) http.HandlerFunc {
	return handlerx.CapabilityDisabled
}

func ProjectAppReplaceHandler(*svc.ServiceContext) http.HandlerFunc {
	return handlerx.CapabilityDisabled
}

func ProjectAppStatusHandler(*svc.ServiceContext) http.HandlerFunc {
	return handlerx.CapabilityDisabled
}

func ProjectAppDeleteHandler(*svc.ServiceContext) http.HandlerFunc {
	return handlerx.CapabilityDisabled
}
