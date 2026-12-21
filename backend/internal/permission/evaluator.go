package permission

import (
	"context"
	"net/http"

	"backend/internal/contextx"
	domainlicense "backend/internal/domain/license"
	"backend/internal/repo"
)

type Evaluator struct {
	iam *repo.IAMRepo
}

func New(ctx context.Context) *Evaluator {
	return &Evaluator{iam: repo.NewIAMRepo(ctx)}
}

func (e *Evaluator) Allow(ctx context.Context, subject contextx.Subject, actionType, method, path string) (bool, string, error) {
	if e == nil || e.iam == nil {
		return false, "", nil
	}
	matches, err := e.iam.MatchAction(ctx, actionType, method, path)
	if err != nil {
		return false, "", err
	}
	if len(matches) == 0 {
		return false, "", nil
	}
	for _, match := range matches {
		// Installed-App entry points admit workspace members. The
		// catalog and reverse proxy both enforce each App's business roles.
		if match.ResourceKey == "uns.app.read" && subject.AuthType == "session" && !subject.MCPRestricted &&
			(match.ActionValue == "/apps/**" || match.ActionValue == "/api/core/app-runtime/apps" || match.ActionValue == "/api/core/app-runtime/apps/:appId/media/:kind" || match.ActionValue == "/api/core/app-runtime/apps/:appId/open") {
			if !domainlicense.Default().CapabilityAllowed("app") {
				return false, match.ResourceKey, nil
			}
			member, err := repo.IsActiveWorkspaceMember(ctx, subject.UserID)
			return member, match.ResourceKey, err
		}
		if AllowsResource(subject, match.ResourceKey) {
			return true, match.ResourceKey, nil
		}
		// Both settings forms use the notification directory with a local session.
		if actionType == "api" && method == http.MethodGet && path == "/api/core/notify/recipient-options" &&
			match.ResourceKey == "notify.manage" && path == match.ActionValue && subject.AuthType == "session" && !subject.MCPRestricted {
			for _, key := range []string{"uns.stream.manage", "cluster.edge.manage"} {
				if AllowsResource(subject, key) {
					return true, key, nil
				}
			}
		}
		// A local alarm rule has one owner. The handler separately checks the
		// permission of the exact Source or Stream specified in the request.
		if actionType == "api" && method == http.MethodPost && path == match.ActionValue &&
			subject.AuthType == "session" && !subject.MCPRestricted {
			switch {
			case path == "/api/core/v2/fleet/alarms/local/rules/get" && match.ResourceKey == "uns.stream":
				if AllowsResource(subject, "uns.source") {
					return true, "uns.source", nil
				}
			case path == "/api/core/v2/fleet/alarms/local/rules/put" && match.ResourceKey == "uns.stream.manage":
				if AllowsResource(subject, "uns.source.manage") {
					return true, "uns.source.manage", nil
				}
			}
		}
		// Cloud request management includes discovery, but never invocation or
		// write effects. Keep the route's real seed match and authenticated
		// role/key intersection; no synthetic read scope or path bypass.
		if match.ResourceKey == "stream.requests.read" && AllowsResource(subject, "stream.requests.manage") {
			return true, "stream.requests.manage", nil
		}
	}
	// The route stays gated by its enabled seed action above; any resource the
	// contract publishes for it admits the caller, not only the one stored.
	for _, key := range repo.PlatformV2SharedRouteResources(actionType, method, path) {
		if AllowsResource(subject, key) {
			return true, key, nil
		}
	}
	return false, matches[0].ResourceKey, nil
}

func (e *Evaluator) IsAdmin(ctx context.Context, subject contextx.Subject) (bool, error) {
	if e == nil || e.iam == nil {
		return false, nil
	}
	return e.iam.IsAdmin(ctx, subject.UserID)
}

func AllowsResource(subject contextx.Subject, resourceKey string) bool {
	return contextx.HasResource(subject, resourceKey) && domainlicense.Default().AllowResource(resourceKey)
}

func IsReadMethod(method string) bool {
	return method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions
}
