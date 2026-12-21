package notify

import (
	"context"
	"net/url"
	"strings"
	"unicode"

	"backend/internal/repo"
)

// 消息中的路径是 App 内部路径，不允许外部地址、跨 App 路由或多层编码逃逸。
// 真正打开仍由现有 Native App 网关再次验证角色、入口和运行状态。
func safeNativeNotificationPath(id, value string) bool {
	if validateLink(value) != nil {
		return false
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.IsAbs() || parsed.Host != "" || parsed.Fragment != "" || !strings.HasPrefix(parsed.Path, "/") {
		return false
	}
	probe := parsed.Path
	for depth := 0; depth < 5; depth++ {
		if strings.HasPrefix(probe, "//") || strings.Contains(probe, "\\") {
			return false
		}
		for _, r := range probe {
			if unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
				return false
			}
		}
		for _, segment := range strings.Split(probe, "/") {
			if segment == "." || segment == ".." {
				return false
			}
		}
		base := "/apps/" + id
		if strings.HasPrefix(probe, "/apps/") && probe != base && !strings.HasPrefix(probe, base+"/") {
			return false
		}
		decoded, err := url.PathUnescape(probe)
		if err != nil {
			return false
		}
		if decoded == probe {
			return true
		}
		probe = decoded
	}
	return false
}

func (s *Service) enrichNativeMessage(ctx context.Context, userID int64, item *repo.UserMessageItem) {
	if item.Source.NativeAppID == "" || s.nativeApps == nil {
		return
	}
	name, icon, available, err := s.nativeApps.NotificationApp(ctx, item.Source.NativeAppID, userID)
	if err != nil {
		return
	} // 应用不可用不隐藏消息，也不授予打开权限。
	if name != "" {
		item.Source.SourceName = name
	}
	item.Source.NativeIconAssetID, item.Source.NativeAvailable = icon, available
}
