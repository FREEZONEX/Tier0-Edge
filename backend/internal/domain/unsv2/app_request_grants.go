package unsv2

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"backend/internal/contextx"
	"backend/internal/domain/sourcestream"
	"backend/internal/domain/unsmeta"
	"backend/internal/operationcontract"
	"backend/internal/repo"
	"github.com/google/uuid"
	"gorm.io/gorm"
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

// Enterprise stores the exact target closure with one grant revision. That
// revision protects every stored target; a new current target has revision 0.
// Activation covers the current closure; revocation covers every stored target
// without resolving the current publication, recipient or Source.
func compareRequestGrantRevisions(input appRequestGrantInput, prior repo.RequestGrant, policy repo.ProgramRequestPolicy, binding string) error {
	if input.ExpectedCodeRevision == nil || *input.ExpectedCodeRevision != prior.Revision {
		return problem("VERSION_CONFLICT", "Request grant code revision changed")
	}
	expected := map[string]int64{}
	if input.Active == 1 {
		if input.ExpectedBindingDigest == nil || *input.ExpectedBindingDigest != binding {
			return problem("VERSION_CONFLICT", "Request grant binding changed")
		}
		for _, target := range policy.Targets {
			expected[target.Digest] = 0
		}
	}
	for _, target := range prior.Targets {
		if _, current := expected[target.Digest]; current || input.Active == 2 {
			expected[target.Digest] = prior.Revision
		}
	}
	observed := map[string]int64{}
	if input.TargetRevisions != nil {
		for _, target := range *input.TargetRevisions {
			observed[target.Digest] = target.Revision
		}
	}
	if len(observed) != len(expected) {
		return problem("VERSION_CONFLICT", "Request grant target set changed")
	}
	for digest, revision := range expected {
		if value, present := observed[digest]; !present || value != revision {
			return problem("VERSION_CONFLICT", "Request grant target revision changed")
		}
	}
	return nil
}

func requestGrantActions(actions []string) bool {
	if len(actions) == 0 || len(actions) > 3 {
		return false
	}
	seen := map[string]bool{}
	for _, action := range actions {
		if seen[action] || !slices.Contains([]string{"stream.requests.read", "stream.requests.invoke", "stream.requests.write"}, action) {
			return false
		}
		seen[action] = true
	}
	return !seen["stream.requests.write"] || seen["stream.requests.invoke"]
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
	err = checkAppRequestData(checked, appID, targets, true)
	var fault *Fault
	if errors.As(err, &fault) && (fault.Code == "FORBIDDEN" || fault.Code == "UNAUTHENTICATED") {
		return sourcestream.ErrForbidden
	}
	return err
}

// The code grant never replaces the App's independent Collection permission.
// Program handles may read/write both records and samples, so authorization
// covers both when that Collection has samples.
func checkAppRequestData(ctx context.Context, appID string, targets []repo.ProgramRequestTarget, keyBound bool) error {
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
		if keyBound && require(ctx, resource) != nil {
			return sourcestream.ErrForbidden
		}
	}
	return nil
}

func (s *Service) requestGrantRecipient(ctx context.Context, appID string) ([]string, error) {
	if err := nativeAppStreamAdmission(ctx, appID); err != nil {
		return nil, err
	}
	_, app, err := appDefinition(ctx, appID)
	if err != nil {
		return nil, err
	}
	actions := []string{}
	for _, action := range []string{"stream.requests.read", "stream.requests.invoke", "stream.requests.write"} {
		if slices.Contains(app.PlatformPermissions, action) {
			actions = append(actions, action)
		}
	}
	return actions, nil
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
	return map[string]any{"code": input.Code, "principalKind": "app", "principalID": input.PrincipalID, "status": status, "bindingDigest": binding, "snapshotToken": grant.SnapshotToken(binding), "recipientEligible": flag(eligible), "recipientActions": recipient, "activationSupported": flag(status == "active" && policy.UnsupportedReason == "" && binding != ""), "registered": flag(grant.Revision > 0), "revision": grant.Revision, "active": flag(grant.Active), "actions": grant.Actions, "targets": targets, "createdPrincipal": grant.CreatedPrincipal, "updatedPrincipal": grant.UpdatedPrincipal, "createdTime": grant.CreatedTime, "updatedTime": grant.UpdatedTime}
}

func (s *Service) executeAppRequestGrant(ctx context.Context, op ResourceOperation, raw []byte) (any, error) {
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
	if input.PrincipalKind == "user" {
		return s.executeUserRequestGrant(checked, op, raw)
	}
	if input.PrincipalKind != "app" {
		return nil, invalid("principalKind", "App or user principal required")
	}
	if s.sourceRuntime == nil {
		return nil, problem("TEMPORARILY_UNAVAILABLE", "Request runtime is unavailable")
	}
	appID, err := uuid.Parse(input.PrincipalID)
	if err != nil || appID == uuid.Nil || appID.String() != input.PrincipalID {
		return nil, invalid("principalID", "canonical local App UUID required")
	}
	setting := op.Name == "streamRequestGrantSet"
	if setting && (input.Active != 1 && input.Active != 2 || input.Active == 1 && !requestGrantActions(input.Actions) || input.Active == 2 && len(input.Actions) != 0) {
		return nil, invalid("grant", "An active grant requires actions and an observed concurrency version; revocation requires empty actions")
	}
	if setting {
		if err := validateRequestGrantVersion(input, raw); err != nil {
			return nil, err
		}
	}
	var result any
	err = repo.GetUnsConn(checked).WithContext(checked).Transaction(func(tx *gorm.DB) error {
		txctx := repo.WithUnsTransaction(checked, tx)
		r := repo.NewSourceStreamRepo(tx)
		if err := r.LockRequestGrant(txctx, input.PrincipalID, input.Code); err != nil {
			return err
		}
		current, err := s.refreshAppStreamPolicyManager(txctx)
		if err != nil {
			return err
		}
		old, err := r.RequestGrant(current, input.PrincipalID, input.Code)
		if err != nil {
			return err
		}
		var def repo.OperationDefinition
		var version repo.StreamVersion
		var policy repo.ProgramRequestPolicy
		binding, status := "", "inactive"
		recipient := []string{}
		eligible := false
		if !setting || input.Active == 1 {
			def, version, policy, binding, err = s.sourceRuntime.RequestGrantPlan(current, input.Code)
			if err == nil {
				status = "active"
			} else if !errors.Is(err, repo.ErrNotFound) && !errors.Is(err, sourcestream.ErrControlInactive) {
				return err
			}
			recipient, err = s.requestGrantRecipient(current, input.PrincipalID)
			eligible = err == nil
			if recipient == nil {
				recipient = []string{}
			}
		} else {
			binding = old.BindingDigest
			if input.ExpectedSnapshotToken != "" {
				binding = strings.Split(input.ExpectedSnapshotToken, ".")[1]
			}
		}
		if !setting {
			result = requestGrantView(input, old, policy, binding, status, recipient, eligible)
			return nil
		}
		if input.Active == 2 && old.Revision == 0 {
			return problem("NOT_FOUND", "Request grant not found")
		}
		if input.ExpectedSnapshotToken != "" {
			if old.SnapshotToken(binding) != input.ExpectedSnapshotToken {
				return problem("VERSION_CONFLICT", "Request grant snapshot changed")
			}
		} else if err := compareRequestGrantRevisions(input, old, policy, binding); err != nil {
			return err
		}
		next := old
		if input.Active == 1 {
			if status != "active" || binding == "" || policy.UnsupportedReason != "" || !eligible {
				return problem("FORBIDDEN", "Request or App is not eligible for activation")
			}
			for _, action := range input.Actions {
				if !slices.Contains(recipient, action) || require(current, action) != nil {
					return problem("FORBIDDEN", "Requested actions exceed current manager or App authority")
				}
			}
			if err := s.sourceRuntime.CheckRequestGrantRelease(current, version, def.Binding.EntryID); err != nil {
				return err
			}
			for _, target := range policy.Targets {
				permissions := []string{"uns.read"}
				if target.Kind == "source" {
					permissions = append(permissions, "uns.source")
				}
				if target.Effect == "write" {
					permissions = append(permissions, "uns.write")
				}
				if err := require(current, permissions...); err != nil {
					return err
				}
				if target.Kind == "source" {
					source, err := r.Source(current, target.SourceID)
					if err != nil {
						return err
					}
					if err = version.ValidateProgramExecutionSource(source); err != nil {
						return err
					}
				}
			}
			if err := checkAppRequestData(current, input.PrincipalID, policy.Targets, false); err != nil {
				return err
			}
			manifest, err := version.ProgramV2Manifest()
			if err != nil {
				return err
			}
			bindings, err := version.ProgramV2Bindings()
			if err != nil {
				return err
			}
			if err := repo.ValidateProgramV2Bindings(current, manifest, bindings); err != nil {
				return err
			}
			next = repo.RequestGrant{AppID: input.PrincipalID, Code: input.Code, BindingDigest: binding, StreamID: def.Binding.StreamID, VersionID: def.Binding.DeploymentVersion, EntryID: def.Binding.EntryID, Active: true, Actions: append([]string{}, input.Actions...), Targets: []repo.RequestTargetGrant{}}
			slices.Sort(next.Actions)
			for _, target := range policy.Targets {
				next.Targets = append(next.Targets, repo.RequestTargetGrant{Digest: target.Digest, Action: target.Action})
			}
		} else {
			next.Active = false
		}
		actor, _ := contextx.SubjectFrom(current)
		next.UpdatedPrincipal = "user:" + strconv.FormatInt(actor.UserID, 10)
		if actor.APIKeyID > 0 {
			next.UpdatedPrincipal = "api_key:" + strconv.FormatInt(actor.APIKeyID, 10)
		}
		next, err = r.PutRequestGrant(current, next, old)
		if err != nil {
			return err
		}
		result = requestGrantView(input, next, policy, binding, status, recipient, eligible)
		return nil
	})
	return result, err
}

func (s *Service) executeAppStreamAccess(ctx context.Context, op ResourceOperation, raw []byte) (any, error) {
	checked, err := s.refreshAppStreamPolicyManager(ctx)
	if err != nil {
		return nil, err
	}
	if s.sourceRuntime == nil {
		return nil, problem("TEMPORARILY_UNAVAILABLE", "Request runtime is unavailable")
	}
	if _, err := validateResourceRequest(op, raw); err != nil {
		return nil, err
	}
	var request struct {
		AppID           string `json:"appId"`
		StreamID        string `json:"streamId"`
		Page            int    `json:"page"`
		Size            int    `json:"size"`
		IncludeInactive int    `json:"includeInactive"`
	}
	if err := Decode(raw, &request); err != nil {
		return nil, err
	}
	id, err := uuid.Parse(request.AppID)
	if err != nil || id == uuid.Nil || id.String() != request.AppID {
		return nil, invalid("appId", "canonical local App UUID required")
	}
	if request.Page == 0 {
		request.Page = 1
	}
	if request.Size == 0 {
		request.Size = 20
	}
	if request.IncludeInactive == 0 {
		request.IncludeInactive = 2
	}
	if request.Page < 1 || request.Page > 100000 || request.Size < 1 || request.Size > 100 || request.IncludeInactive != 1 && request.IncludeInactive != 2 {
		return nil, invalid("pagination", "invalid pagination")
	}
	if request.StreamID != "" {
		id, err := strconv.ParseInt(request.StreamID, 10, 64)
		if err != nil || id <= 0 || strconv.FormatInt(id, 10) != request.StreamID {
			return nil, invalid("streamId", "positive decimal identifier required")
		}
	}
	grants, total, err := repo.NewSourceStreamRepo(checked).AppRequestGrants(checked, request.AppID, request.StreamID, request.Page, request.Size, request.IncludeInactive == 1)
	if err != nil {
		return nil, err
	}
	recipient, recipientErr := s.requestGrantRecipient(checked, request.AppID)
	items := []map[string]any{}
	for _, grant := range grants {
		configured := 2
		reasons := []string{}
		if grant.Active {
			configured = 1
		} else {
			reasons = append(reasons, "grant_revoked")
		}
		if recipientErr != nil {
			reasons = append(reasons, "recipient_unavailable")
		}
		item := map[string]any{"code": grant.Code, "streamId": grant.StreamID, "streamName": "", "entryId": grant.EntryID, "entryName": "", "actions": grant.Actions, "configuredActive": configured, "revision": grant.Revision, "state": "blocked"}
		def, version, policy, binding, err := s.sourceRuntime.RequestGrantPlan(checked, grant.Code)
		if err != nil {
			reasons = append(reasons, "stream_inactive")
		} else {
			item["entryName"] = def.Name
			var streamDoc struct {
				Name string `json:"name"`
			}
			_ = json.Unmarshal([]byte(version.Document), &streamDoc)
			item["streamName"] = streamDoc.Name
			if policy.UnsupportedReason != "" || binding != grant.BindingDigest || s.sourceRuntime.CheckRequestGrantRelease(checked, version, def.Binding.EntryID) != nil {
				reasons = append(reasons, "binding_unavailable")
			}
			if checkAppRequestData(checked, request.AppID, policy.Targets, false) != nil {
				reasons = append(reasons, "target_unavailable")
			}
			for _, action := range grant.Actions {
				if !slices.Contains(recipient, action) {
					reasons = append(reasons, "recipient_unavailable")
					break
				}
			}
			for _, target := range policy.Targets {
				if target.Kind != "source" {
					continue
				}
				source, err := repo.NewSourceStreamRepo(checked).Source(checked, target.SourceID)
				if err != nil || version.ValidateProgramExecutionSource(source) != nil {
					reasons = append(reasons, "target_unavailable")
					break
				}
			}
			manifest, merr := version.ProgramV2Manifest()
			bindings, berr := version.ProgramV2Bindings()
			if merr != nil || berr != nil || repo.ValidateProgramV2Bindings(checked, manifest, bindings) != nil {
				reasons = append(reasons, "target_unavailable")
			}
		}
		slices.Sort(reasons)
		reasons = slices.Compact(reasons)
		if len(reasons) == 0 {
			item["state"] = "available"
		}
		item["blockedReasons"] = reasons
		items = append(items, item)
	}
	return map[string]any{"items": items, "page": request.Page, "size": request.Size, "total": total}, nil
}
