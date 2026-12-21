package fleetapi

import (
	"backend/internal/contextx"
	"backend/internal/mcpaccess"
	"strings"
)

func operationIdentityAllowed(op string, subject contextx.Subject) bool {
	if !contextx.HasIdentity(subject) || subject.APIKeyAppID != "" {
		return false
	}
	if subject.UserID > 0 {
		return true
	}
	return op == "nodesList" || op == "nodesGet" || op == "runtimeExecute"
}

// OperationAllowed is the shared Fleet admission check for MCP discovery and
// execution. Individual operations still validate the requested target.
func OperationAllowed(op string, subject contextx.Subject) bool {
	permission, scope := OperationAccess(op, subject)
	return operationIdentityAllowed(op, subject) && contextx.HasResource(subject, permission) &&
		(!subject.MCPRestricted || mcpaccess.Has(subject, scope))
}

// OperationAccess is shared by HTTP/MCP execution and tool discovery. Detailed
// domain permissions are additionally checked by the operation itself.
func OperationAccess(op string, subject contextx.Subject) (permission, scope string) {
	permission = "cluster.edge.manage"
	if strings.HasPrefix(op, "ssh") {
		permission = "fleet.ssh.manage"
	}
	if op == "connectionUsers" {
		permission = "iam.user.view"
	}
	if strings.HasPrefix(op, "controlGrants") || op == "connectionConfigure" || strings.HasPrefix(op, "connectionAccess") || op == "connectionCollectionsSave" {
		permission = "fleet.connection.manage"
	} else if op == "currentGet" {
		permission = "fleet.container.view"
	}
	if op == "localStorageGet" {
		permission = "uns.read"
	}
	scope = "fleet.manage"
	if permission != "cluster.edge.manage" {
		scope = "fleet.local"
	}
	if strings.HasPrefix(op, "ssh") {
		scope = "fleet.ssh"
	}
	if strings.HasPrefix(op, "controlGrants") {
		scope = "fleet.control.grant"
	}
	if op == "controlsCatalog" || strings.HasPrefix(op, "controlIntents") {
		scope = "fleet.control.read"
		if op == "controlIntentsCreate" || op == "controlIntentsConfirm" || mcpaccess.Has(subject, "fleet.control.write") {
			scope = "fleet.control.write"
		}
	}
	return permission, scope
}
