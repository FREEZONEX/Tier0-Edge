package unsv2

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"

	"backend/internal/contextx"
	"backend/internal/domain/sourcestream"
	"backend/internal/domain/unsmeta"
	"backend/internal/operationcontract"
	"backend/internal/repo"
)

var requestGrantTokenPattern = regexp.MustCompile(`^cgs1\.[a-f0-9]{64}\.[a-f0-9]{64}$`)
var requestGrantDigestPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

type appRequestTargetRevision struct {
	Digest   string `json:"digest"`
	Revision int64  `json:"revision"`
}

type appRequestGrantInput struct {
	Code                  string                      `json:"code"`
	PrincipalKind         string                      `json:"principalKind"`
	PrincipalID           string                      `json:"principalID"`
	Active                int                         `json:"active"`
	Actions               []string                    `json:"actions"`
	ExpectedSnapshotToken string                      `json:"expectedSnapshotToken"`
	ExpectedBindingDigest *string                     `json:"expectedBindingDigest"`
	ExpectedCodeRevision  *int64                      `json:"expectedCodeRevision"`
	TargetRevisions       *[]appRequestTargetRevision `json:"targetRevisions"`
}

func validateRequestGrantVersion(input appRequestGrantInput, raw []byte) error {
	var fields map[string]json.RawMessage
	if err := Decode(raw, &fields); err != nil {
		return err
	}
	if _, snapshot := fields["expectedSnapshotToken"]; snapshot {
		if !requestGrantTokenPattern.MatchString(input.ExpectedSnapshotToken) {
			return invalid("expectedSnapshotToken", "An observed Request grant snapshot token is required")
		}
		for _, field := range []string{"expectedBindingDigest", "expectedCodeRevision", "targetRevisions"} {
			if _, mixed := fields[field]; mixed {
				return invalid(field, "Snapshot tokens and legacy revision fields are mutually exclusive")
			}
		}
		return nil
	}
	if input.ExpectedCodeRevision == nil || *input.ExpectedCodeRevision < 0 {
		return invalid("expectedCodeRevision", "An observed non-negative code revision is required")
	}
	if input.Active == 1 {
		if input.ExpectedBindingDigest == nil || !requestGrantDigestPattern.MatchString(*input.ExpectedBindingDigest) {
			return invalid("expectedBindingDigest", "Activation requires the observed immutable binding digest")
		}
	} else if *input.ExpectedCodeRevision == 0 || input.ExpectedBindingDigest != nil && *input.ExpectedBindingDigest != "" {
		return invalid("grant", "Revocation requires a positive code revision and no binding digest")
	}
	seen := map[string]bool{}
	if input.TargetRevisions != nil {
		for _, target := range *input.TargetRevisions {
			if !requestGrantDigestPattern.MatchString(target.Digest) || target.Revision < 0 || input.Active == 2 && target.Revision == 0 || seen[target.Digest] {
				return invalid("targetRevisions", "Supply distinct target digests and observed revisions; revoked targets require positive revisions")
			}
			seen[target.Digest] = true
		}
	}
	return nil
}

func (s *Service) authorizeAppRequest(ctx context.Context, appID string, actions []string, targets []repo.ProgramRequestTarget) error {
	actor, ok := contextx.SubjectFrom(ctx)
	if !ok || actor.APIKeyUsageType != repo.APIKeyUsageAppData || actor.APIKeyAppID != appID || s.refresh == nil {
		return sourcestream.ErrForbidden
	}
	current, err := s.refresh(ctx, actor)
	if err != nil {
		return sourcestream.ErrForbidden
	}
	if current.APIKeyID != actor.APIKeyID || current.APIKeyAppID != appID || current.APIKeyUsageType != repo.APIKeyUsageAppData {
		return sourcestream.ErrForbidden
	}
	checked := contextx.WithSubject(ctx, current)
	for _, action := range actions {
		if CheckAppPlatformPermission(checked, action) != nil {
			return sourcestream.ErrForbidden
		}
	}
	err = checkAppRequestData(checked, appID, targets)
	var fault *Fault
	if errors.As(err, &fault) && (fault.Code == "FORBIDDEN" || fault.Code == "UNAUTHENTICATED") {
		return sourcestream.ErrForbidden
	}
	return err
}

// The code grant never replaces the App's independent Collection permission.
// Program handles may read/write both records and samples, so authorization
// covers both when that Collection has samples.
func checkAppRequestData(ctx context.Context, appID string, targets []repo.ProgramRequestTarget) error {
	var app AppData
	needsData := false
	for _, target := range targets {
		needsData = needsData || target.Kind == "data"
	}
	if !needsData {
		return nil
	}
	_, app, err := appDefinition(ctx, appID)
	if err != nil {
		return err
	}
	for _, target := range targets {
		if target.Kind != "data" {
			continue
		}
		row, err := meta(ctx, "collection", target.CollectionID, false)
		if err != nil {
			return err
		}
		var collection unsmeta.Document
		if json.Unmarshal(row.Data, &collection) != nil {
			return sourcestream.ErrForbidden
		}
		action := "read"
		resource := "uns.read"
		if target.Action == "write" {
			action = "write"
			resource = "uns.write"
		}
		permissions := []string{"record:" + action}
		if collection.SampleSchema != nil {
			permissions = append(permissions, "sample:"+action)
		}
		allowed := []string{}
		for _, grant := range app.Collections {
			if grant.CollectionID == target.CollectionID {
				allowed = append(allowed, grant.Permissions...)
			}
		}
		for _, permission := range permissions {
			if !slices.Contains(allowed, permission) {
				return sourcestream.ErrForbidden
			}
		}
		if require(ctx, resource) != nil {
			return sourcestream.ErrForbidden
		}
	}
	return nil
}

func requestGrantView(input appRequestGrantInput, grant repo.RequestGrant, policy repo.ProgramRequestPolicy, binding, status string, recipient []string, eligible bool) map[string]any {
	flag := func(value bool) int {
		if value {
			return 1
		}
		return 2
	}
	targets := []map[string]any{}
	for _, target := range policy.Targets {
		active := false
		revision := int64(0)
		for _, saved := range grant.Targets {
			active = active || grant.Active && grant.BindingDigest == binding && saved.Digest == target.Digest && saved.Action == target.Action
			if saved.Digest == target.Digest {
				revision = grant.Revision
			}
		}
		kind := target.Kind
		if kind == "source" {
			kind = "device"
		}
		targets = append(targets, map[string]any{"digest": target.Digest, "action": target.Action, "revision": revision, "active": flag(active), "current": 1, "kind": kind, "reference": target.Reference})
	}
	for _, saved := range grant.Targets {
		found := false
		for _, target := range policy.Targets {
			found = found || target.Digest == saved.Digest
		}
		if !found {
			targets = append(targets, map[string]any{"digest": saved.Digest, "action": saved.Action, "revision": grant.Revision, "active": flag(grant.Active), "current": 2, "kind": "", "reference": ""})
		}
	}
	return map[string]any{"code": input.Code, "principalKind": input.PrincipalKind, "principalID": input.PrincipalID, "status": status, "bindingDigest": binding, "snapshotToken": grant.SnapshotToken(binding), "recipientEligible": flag(eligible), "recipientActions": recipient, "activationSupported": flag(status == "active" && policy.UnsupportedReason == "" && binding != ""), "registered": flag(grant.Revision > 0), "revision": grant.Revision, "active": flag(grant.Active), "actions": grant.Actions, "targets": targets, "createdPrincipal": grant.CreatedPrincipal, "updatedPrincipal": grant.UpdatedPrincipal, "createdTime": grant.CreatedTime, "updatedTime": grant.UpdatedTime}
}

func (s *Service) executeRequestGrant(ctx context.Context, op ResourceOperation, raw []byte) (any, error) {
	checked, err := s.refreshAppStreamPolicyManager(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := validateResourceRequest(op, raw); err != nil {
		return nil, err
	}
	var input appRequestGrantInput
	if Decode(raw, &input) != nil || !operationcontract.ValidRequestCode(input.Code) {
		return nil, invalid("principalKind/code", "A supported principal and valid Request code are required")
	}
	if input.PrincipalKind != "user" {
		return nil, problem("FORBIDDEN", "App request grants are unavailable on Edge")
	}
	return s.executeUserRequestGrant(checked, op, raw)
}
