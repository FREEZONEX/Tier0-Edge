package unsv2

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"backend/internal/contextx"
	"backend/internal/permission"
	"backend/internal/repo"
	"gorm.io/gorm"
)

// Users retain their current unified RBAC. This management projection does not
// activate a second authorization model, create a grant, or alter discovery,
// execution, receipt replay or recovery for directly privileged users.
func (s *Service) executeUserRequestGrant(ctx context.Context, op ResourceOperation, raw []byte) (any, error) {
	if err := appStreamPolicyManager(ctx); err != nil {
		return nil, err
	}
	var input appRequestGrantInput
	if err := Decode(raw, &input); err != nil {
		return nil, err
	}
	id, err := strconv.ParseInt(input.PrincipalID, 10, 64)
	if input.PrincipalKind != "user" || err != nil || id <= 0 || strconv.FormatInt(id, 10) != input.PrincipalID {
		return nil, invalid("principalID", "canonical positive local user ID required")
	}
	if op.Name == "streamRequestGrantSet" {
		if input.Active == 1 {
			return nil, problem("FORBIDDEN", "User Request authority is governed by current RBAC; user grants cannot be activated")
		}
		if input.Active != 2 || len(input.Actions) != 0 {
			return nil, invalid("grant", "Revocation requires active=2 and empty actions")
		}
		if err := validateRequestGrantVersion(input, raw); err != nil {
			return nil, err
		}
		// Enterprise has never persisted user Request grants. Do not turn an
		// absent row into a successful revocation or store a no-op tombstone.
		return nil, problem("NOT_FOUND", "No stored user Request grant exists")
	}
	if op.Name != "streamRequestGrantGet" || s.refresh == nil {
		return nil, problem("TEMPORARILY_UNAVAILABLE", "Current user authority is unavailable")
	}
	var view map[string]any
	err = repo.GetUnsConn(ctx).WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		bound := repo.WithUnsTransaction(ctx, tx)
		r := repo.NewSourceStreamRepo(tx)
		if err := r.LockRequestGrant(bound, "user:"+input.PrincipalID, input.Code); err != nil {
			return err
		}
		_, definition, err := r.Operation(bound, input.Code)
		if errors.Is(err, repo.ErrNotFound) || err == nil && definition.DeclarationKind != "request" {
			return problem("NOT_FOUND", "Request not found")
		}
		if err != nil {
			return err
		}
		streamID, streamErr := strconv.ParseInt(definition.Binding.StreamID, 10, 64)
		versionID, versionErr := strconv.ParseInt(definition.Binding.DeploymentVersion, 10, 64)
		if streamErr != nil || versionErr != nil || streamID <= 0 || versionID <= 0 {
			return problem("TEMPORARILY_UNAVAILABLE", "Published Request binding unavailable")
		}
		version, err := r.Version(bound, streamID, versionID)
		if err != nil {
			return err
		}
		policy, binding, err := version.ProgramRequestPolicy(definition.Binding.EntryID)
		if err != nil {
			return err
		}
		// Refresh a local session identity through the same member/RBAC resolver
		// used by actual requests. The manager remains the authenticated actor.
		recipient, recipientErr := s.refresh(bound, contextx.Subject{UserID: id, AuthType: "session"})
		eligible := recipientErr == nil && contextx.HasIdentity(recipient) && recipient.UserID == id && recipient.APIKeyID == 0 &&
			recipient.APIKeyAppID == "" && recipient.FleetTask == nil && !recipient.MCPRestricted && recipient.AuthType == "session"
		actions := []string{}
		manager, _ := contextx.SubjectFrom(ctx)
		if eligible {
			for _, action := range []string{"stream.requests.read", "stream.requests.invoke", "stream.requests.write"} {
				if permission.AllowsResource(recipient, action) && permission.AllowsResource(manager, action) {
					actions = append(actions, action)
				}
			}
		}
		status := definition.Status
		if status == "disabled" {
			status = "inactive"
		}
		view = requestGrantView(input, repo.RequestGrant{Actions: []string{}, Targets: []repo.RequestTargetGrant{}}, policy, binding, status, actions, eligible)
		view["principalKind"], view["activationSupported"] = "user", 2
		// A user-scoped version token is not a credential and cannot activate
		// an authorization row. Keep its namespace distinct from App grants.
		digest, _ := json.Marshal([]any{"enterprise-user-request-rbac/v1", input.Code, input.PrincipalID, binding})
		sum := sha256.Sum256(digest)
		if binding == "" {
			binding = strings.Repeat("0", 64)
		}
		view["snapshotToken"] = "cgs1." + binding + "." + hex.EncodeToString(sum[:])
		return nil
	})
	return view, err
}
