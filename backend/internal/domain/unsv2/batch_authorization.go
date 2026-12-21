package unsv2

import (
	"context"

	"backend/internal/contextx"
	"backend/internal/permission"
)

type batchResourceLicensesKey struct{}

type collectionWriteScope struct {
	action       string
	collectionID string
	read         bool
}

// Use one decision per Collection and action for a sequential authorization
// pass. The checker captures the authenticated context only for that pass.
// Execution, status reads and replays start with fresh checkers.
func batchMutationAuthorizer(ctx context.Context, count int) func(Change) error {
	if count < 2 {
		return func(change Change) error { return mutationPermissions(ctx, change) }
	}
	ctx = withAppWriteGrantSnapshot(ctx, count)
	ctx = context.WithValue(ctx, batchResourceLicensesKey{}, make(map[string]bool))
	allowed := make(map[collectionWriteScope]bool)
	return func(change Change) error {
		scope, scoped := collectionScopeForWrite(change)
		if !scoped {
			return mutationPermissions(ctx, change)
		}
		if allowed[scope] {
			return nil
		}
		if err := mutationPermissions(ctx, change); err != nil {
			return err
		}
		allowed[scope] = true
		return nil
	}
}

func collectionScopeForWrite(change Change) (collectionWriteScope, bool) {
	if change.Kind != "" || change.ManagedBy != nil || change.CollectionID.ID == "" ||
		change.CollectionID.Ref != "" || len(change.Bindings) != 0 {
		return collectionWriteScope{}, false
	}
	switch change.Action {
	case "sample.append", "record.create", "record.replace", "record.update", "record.modify", "record.delete", "record.restore":
	default:
		return collectionWriteScope{}, false
	}
	// A legacy update or a returned Record snapshot also requires read access.
	read := change.ReturnDocument != "" || change.Action == "record.modify" ||
		(change.Action == "record.update" && len(change.Update) == 0)
	return collectionWriteScope{action: change.Action, collectionID: change.CollectionID.ID, read: read}, true
}

func batchResourceAllowed(ctx context.Context, subject contextx.Subject, resource string) bool {
	licenses, _ := ctx.Value(batchResourceLicensesKey{}).(map[string]bool)
	if licenses == nil {
		return permission.AllowsResource(subject, resource)
	}
	// Only the product License decision is cached. The subject still needs the
	// resource grant from the authenticated API Key or role at the point of use.
	if !contextx.HasResource(subject, resource) {
		return false
	}
	if allowed, checked := licenses[resource]; checked {
		return allowed
	}
	allowed := permission.AllowsResource(subject, resource)
	licenses[resource] = allowed
	return allowed
}
