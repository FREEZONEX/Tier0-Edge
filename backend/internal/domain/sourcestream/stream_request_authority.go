package sourcestream

import (
	"context"
	"errors"
	"strconv"

	"backend/internal/contextx"
	"backend/internal/permission"
	"backend/internal/repo"
	"backend/internal/streamexec"
)

type streamRequestAuthorityKey struct{}
type requestCallerAccessKey struct{}

type requestEntryKind string

const (
	requestEntryStream      requestEntryKind = "streamEntry"
	requestEntryControl     requestEntryKind = "control"
	requestEntryRequest     requestEntryKind = "streamRequest"
	requestEntryControlRead requestEntryKind = "controlRead"
	requestEntryRequestRead requestEntryKind = "streamRequestRead"
)

func requestCallerContext(ctx context.Context, kind requestEntryKind) context.Context {
	return context.WithValue(ctx, requestCallerAccessKey{}, kind)
}

func requestCallerEntry(ctx context.Context) requestEntryKind {
	kind, _ := ctx.Value(requestCallerAccessKey{}).(requestEntryKind)
	return kind
}

func operationRequestEntry(ctx context.Context, receipt bool) requestEntryKind {
	if isStreamRequestContext(ctx) {
		if receipt {
			return requestEntryRequestRead
		}
		return requestEntryRequest
	}
	if receipt {
		return requestEntryControlRead
	}
	return requestEntryControl
}

func (s *Service) authorizeRequestEntry(ctx context.Context, write bool) error {
	switch requestCallerEntry(ctx) {
	case requestEntryControlRead, requestEntryRequestRead:
		return s.operationAccess(ctx, "control.read")
	case requestEntryControl, requestEntryRequest:
		if write {
			return s.operationAccess(ctx, "control.read", "control.execute", "control.write")
		}
		return s.operationAccess(ctx, "control.read", "control.execute")
	case requestEntryStream:
		subject, _ := contextx.SubjectFrom(ctx)
		if permission.AllowsResource(subject, "uns.write") && permission.AllowsResource(subject, "uns.stream.execute") {
			return nil
		}
	}
	return ErrForbidden
}

func (s *Service) withRequestAuthority(ctx context.Context, version repo.StreamVersion, entryID string, requireActive bool) (context.Context, error) {
	var manifest streamexec.ProgramManifest
	if plan := rawSourcePlan(ctx, version); plan != nil {
		manifest = plan.manifest
	} else {
		var err error
		manifest, err = version.ProgramV2Manifest()
		if err != nil {
			return ctx, err
		}
	}
	for _, entry := range manifest.Entries {
		if entry.ID == entryID && entry.Request != nil {
			guard := func(callCtx context.Context) error {
				if requireActive {
					stream, err := repo.NewSourceStreamRepo(callCtx).Stream(callCtx, version.StreamID)
					if err != nil {
						return err
					}
					if stream.Status != "enabled" || stream.ActiveVersion != version.ID {
						return ErrForbidden
					}
				}
				if err := s.checkRequestRelease(callCtx, version, entryID); err != nil {
					return err
				}
				if err := s.checkRequestCaller(callCtx, manifest, entry.Request.SideEffect == "write"); err != nil {
					return err
				}
				actions := []string{"stream.requests.invoke"}
				if requestCallerEntry(callCtx) == requestEntryControlRead || requestCallerEntry(callCtx) == requestEntryRequestRead {
					return s.checkAppRequestGrant(callCtx, version, entryID, "stream.requests.read")
				}
				if entry.Request.SideEffect == "write" {
					actions = append(actions, "stream.requests.write")
				}
				return s.checkAppRequestGrant(callCtx, version, entryID, actions...)
			}
			if err := guard(ctx); err != nil {
				return ctx, err
			}
			return context.WithValue(ctx, streamRequestAuthorityKey{}, guard), nil
		}
	}
	if isStreamRequestContext(ctx) {
		return ctx, repo.ErrNotFound
	}
	return ctx, nil
}

// A publication belongs to its immutable release. Authority remains audit
// provenance; losing the publisher's login or Key does not revoke the release.
func (s *Service) checkRequestRelease(ctx context.Context, version repo.StreamVersion, entryID string) error {
	plan, err := version.ProgramExecutionPlan()
	if errors.Is(err, repo.ErrNotFound) {
		return nil // Historical publications keep their original execution path.
	}
	if err != nil {
		return err
	}
	if version.ActivatedAt <= 0 {
		return ErrForbidden
	}
	r := repo.NewSourceStreamRepo(ctx)
	stored, err := r.Version(ctx, version.StreamID, version.ID)
	if err != nil {
		return err
	}
	current, err := stored.ProgramExecutionPlan()
	if err != nil || stored.ActivatedAt <= 0 || current.Digest != plan.Digest {
		return ErrForbidden
	}
	manifest, err := version.ProgramV2Manifest()
	if err != nil {
		return err
	}
	found := false
	for _, entry := range manifest.Entries {
		found = found || entry.ID == entryID && entry.Request != nil
	}
	if !found {
		return repo.ErrNotFound
	}
	for _, contract := range plan.Sources {
		source, err := r.Source(ctx, contract.SourceID)
		if err != nil {
			return err
		}
		if err = version.ValidateProgramExecutionSource(source); err != nil {
			return err
		}
	}
	bindings, err := version.ProgramV2Bindings()
	if err != nil {
		return err
	}
	return repo.ValidateProgramV2Bindings(ctx, manifest, bindings)
}

// Refresh the caller, never the publisher. App grants already refresh their
// own Key; Fleet tasks retain their exact control grant and expiry checks.
func (s *Service) checkRequestCaller(ctx context.Context, manifest streamexec.ProgramManifest, write bool) error {
	previous, ok := contextx.SubjectFrom(ctx)
	if !ok {
		return ErrForbidden
	}
	if previous.FleetTask != nil || previous.APIKeyUsageType == repo.APIKeyUsageAppData {
		return nil
	}
	if !contextx.HasIdentity(previous) || previous.APIKeyAppID != "" || s.programAuthority == nil {
		return ErrForbidden
	}
	ref := repo.ProgramAuthorityRef{Kind: "user", ID: previous.UserID}
	if previous.AuthType == "mcpOAuth" {
		if !previous.MCPRestricted || previous.MCPGrantID == "" || previous.APIKeyID != 0 {
			return ErrForbidden
		}
		ref = repo.ProgramAuthorityRef{Kind: "mcp_oauth", ID: previous.UserID, GrantID: previous.MCPGrantID, Scopes: append([]string(nil), previous.MCPScopes...)}
	} else if previous.MCPRestricted {
		return ErrForbidden
	} else if previous.APIKeyID > 0 {
		if previous.AuthType != "apiKey" {
			return ErrForbidden
		}
		ref = repo.ProgramAuthorityRef{Kind: "api_key", ID: previous.APIKeyID}
	} else if previous.AuthType != "session" {
		return ErrForbidden
	}
	current, err := s.programAuthority(ctx, ref)
	if err != nil {
		return err
	}
	if !contextx.HasIdentity(current) || current.FleetTask != nil || current.MCPRestricted != previous.MCPRestricted || current.MCPGrantID != previous.MCPGrantID || current.APIKeyAppID != "" || current.APIKeyUsageType == repo.APIKeyUsageAppData ||
		current.UserID != previous.UserID || current.APIKeyID != previous.APIKeyID || current.AuthType != previous.AuthType || previous.KeyType != "" && current.KeyType != previous.KeyType {
		return ErrForbidden
	}
	checked := contextx.WithSubject(ctx, current)
	if err := s.authorizeRequestEntry(checked, write); err != nil {
		return err
	}
	// A completed receipt remains a read; it does not reacquire execution rights.
	if requestCallerEntry(ctx) == requestEntryControlRead || requestCallerEntry(ctx) == requestEntryRequestRead {
		return nil
	}
	for _, reference := range manifest.Topics {
		if reference.Readable() && !permission.AllowsResource(current, "uns.read") || write && reference.Writable() && !permission.AllowsResource(current, "uns.write") {
			return ErrForbidden
		}
	}
	return nil
}

func (s *Service) checkRequestBinding(ctx context.Context, r *repo.SourceStreamRepo, binding repo.OperationBinding) error {
	streamID, err := strconv.ParseInt(binding.StreamID, 10, 64)
	if err != nil || streamID <= 0 {
		return repo.ErrInvalidArgument
	}
	versionID, err := strconv.ParseInt(binding.DeploymentVersion, 10, 64)
	if err != nil || versionID <= 0 {
		return repo.ErrInvalidArgument
	}
	version, err := r.Version(ctx, streamID, versionID)
	if err != nil {
		return err
	}
	return s.checkRequestRelease(ctx, version, binding.EntryID)
}

func checkRequestExecution(ctx context.Context) error {
	if guard, ok := ctx.Value(streamRequestAuthorityKey{}).(func(context.Context) error); ok {
		return guard(ctx)
	}
	return nil
}

func hasRequestExecutionGuard(ctx context.Context) bool {
	_, ok := ctx.Value(streamRequestAuthorityKey{}).(func(context.Context) error)
	return ok
}
