package auth

import (
	"context"
	"strings"
	"time"

	"backend/internal/contextx"
	"backend/internal/mcpaccess"
	"backend/internal/repo"
)

// OAuth publications retain the grant and publication-time scope ceiling.
// Revocation, expiry, a disabled client or current RBAC denial stops access;
// refreshing a publication never converts consent into the owner's session.
func (s *Service) resolveProgramOAuthAuthority(ctx context.Context, ref repo.ProgramAuthorityRef) (contextx.Subject, error) {
	if ref.ID <= 0 || ref.GrantID == "" || len(ref.Scopes) == 0 {
		return contextx.Subject{}, errUnauthorized
	}
	store := repo.NewMcpOAuthRepo(ctx)
	grant, err := store.Grant(ctx, ref.GrantID, false)
	if err != nil {
		return contextx.Subject{}, programAuthorityError(err)
	}
	if grant.UserID != ref.ID || grant.RevokedAt != 0 || grant.ExpiresAt <= time.Now().UnixMilli() {
		return contextx.Subject{}, errUnauthorized
	}
	if _, err = store.Client(ctx, grant.ClientID); err != nil {
		return contextx.Subject{}, programAuthorityError(err)
	}
	user, keys, actions, err := s.loadUserAccess(ctx, ref.ID)
	if err != nil {
		return contextx.Subject{}, programAuthorityError(err)
	}
	ceiling := make(map[string]bool, len(ref.Scopes))
	for _, scope := range ref.Scopes {
		ceiling[scope] = true
	}
	scopes := []string{}
	for _, scope := range strings.Fields(grant.Scope) {
		if ceiling[scope] {
			scopes = append(scopes, scope)
		}
	}
	subject := contextx.Subject{UserID: user.ID, UserName: user.UserName, Email: user.Email, AuthType: "mcpOAuth", MCPGrantID: grant.GrantID, ResourceKeys: toSet(keys), UIActions: actions}
	subject = mcpaccess.Constrain(subject, scopes)
	if len(subject.ResourceKeys) == 0 {
		return contextx.Subject{}, errUnauthorized
	}
	return subject, nil
}
