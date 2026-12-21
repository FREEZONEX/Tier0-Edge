package unsv2

import (
	"context"

	"backend/internal/contextx"
	"backend/internal/repo"
)

func appStreamPolicyManager(ctx context.Context) error {
	actor, ok := contextx.SubjectFrom(ctx)
	if !ok || !contextx.HasIdentity(actor) || actor.MCPRestricted || actor.APIKeyUsageType == repo.APIKeyUsageAppData || actor.APIKeyAppID != "" {
		return problem("FORBIDDEN", "Stream request access requires a platform manager")
	}
	session := actor.AuthType == "session" && actor.APIKeyID == 0
	key := actor.AuthType == "apiKey" && actor.APIKeyID > 0 && actor.APIKeyPermission == repo.APIKeyPermissionFull && (actor.KeyType == "personal" || actor.KeyType == "agent" || actor.KeyType == "service")
	if !session && !key {
		return problem("FORBIDDEN", "Stream request access requires a manager session or full_access key")
	}
	return require(ctx, "uns.write", "stream.requests.manage")
}

func (s *Service) refreshAppStreamPolicyManager(ctx context.Context) (context.Context, error) {
	if err := appStreamPolicyManager(ctx); err != nil {
		return ctx, err
	}
	if s.refresh == nil {
		return ctx, problem("TEMPORARILY_UNAVAILABLE", "current manager authority is unavailable")
	}
	actor, _ := contextx.SubjectFrom(ctx)
	current, err := s.refresh(ctx, actor)
	if err != nil {
		return ctx, problem("FORBIDDEN", "Stream request manager authority was revoked")
	}
	checked := contextx.WithSubject(ctx, current)
	return checked, appStreamPolicyManager(checked)
}
