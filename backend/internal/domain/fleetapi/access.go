package fleetapi

import (
	"backend/internal/contextx"
	"backend/internal/mcpaccess"
)

// OperationAllowed is the shared Fleet admission check for MCP discovery and
// execution. Individual operations still validate the requested target.
func OperationAllowed(op string, subject contextx.Subject) bool {
	if op == "connectionReconnect" && (subject.AuthType != "session" || subject.MCPRestricted) {
		return false
	}
	permission, scope := OperationAccess(op)
	return permission != "" && subject.UserID > 0 && subject.APIKeyAppID == "" &&
		contextx.HasIdentity(subject) && contextx.HasResource(subject, permission) &&
		(!subject.MCPRestricted || mcpaccess.Has(subject, scope))
}

// OperationAccess is shared by HTTP/MCP execution and tool discovery. Detailed
// domain permissions are additionally checked by the operation itself.
func OperationAccess(op string) (permission, scope string) {
	switch op {
	case "connectionUsers":
		return "iam.user.view", "fleet.local"
	case "controlGrantsCatalog", "controlGrantsGet", "controlGrantsSave":
		return "fleet.connection.manage", "fleet.control.grant"
	case "connectionConfigure", "connectionReconnect", "connectionCollectionsSave", "connectionAccessGet", "connectionAccessSave":
		return "fleet.connection.manage", "fleet.local"
	case "currentGet":
		return "fleet.container.view", "fleet.local"
	case "localStorageGet":
		return "uns.read", "fleet.local"
	default:
		return "", ""
	}
}
