package contextx

func KeyPermissionRank(permission string) int {
	switch permission {
	case "read_only":
		return 1
	case "data_writer":
		return 2
	case "full_access":
		return 3
	default:
		return 0
	}
}

// KeyAllowsResource 只限制模式上限，不签发权限；持久授权及产品权限仍须校验。
func KeyAllowsResource(permission, resource string) bool {
	switch permission {
	case "full_access":
		return true
	case "data_writer":
		switch resource {
		case "uns.write", "uns.delete", "flow.manage", "asset.file.upload", "notifications.send", "stream.requests.write", "stream.messages.publish":
			return true
		}
	case "read_only":
	default:
		return false
	}
	switch resource {
	case "uns.agent.session:use": // Explicit grant only; personal POST commands also require writer mode.
		return true
	case "uns.read", "uns.source", "uns.stream", "uns.app.read", "flow.read", "asset.file.read", "asset.file.download", "launchpad.view", "openapi.base", "notifications.read", "platform.users.read", "platform.projects.members.read", "project.view", "stream.requests.read", "stream.requests.invoke", "stream.messages.subscribe":
		return true
	}
	return false
}
