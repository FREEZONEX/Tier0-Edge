package repo

import (
	"context"
	"slices"

	"backend/internal/contextx"
)

// Stream visibility is bound to one interactive request, so background collection
// and its existing App capabilities keep their own authorization boundaries.
type streamVisibilityKey struct{}

func WithHiddenStreams(ctx context.Context, ids []int64) context.Context {
	return context.WithValue(ctx, streamVisibilityKey{}, ids)
}
func HiddenStreams(ctx context.Context) []int64 {
	ids, _ := ctx.Value(streamVisibilityKey{}).([]int64)
	return ids
}
func StreamHidden(ctx context.Context, id int64) bool {
	return slices.Contains(HiddenStreams(ctx), id)
}

func streamVisibilityUser(ctx context.Context) (int64, bool) {
	actor, ok := contextx.SubjectFrom(ctx)
	return actor.UserID, ok && actor.FleetTask == nil && actor.APIKeyAppID == ""
}

// For a single target, honor the bound Fleet decision or query that row only.
func CallerCanAccessStream(ctx context.Context, nodeID string, id int64) (bool, error) {
	if ids, bound := ctx.Value(streamVisibilityKey{}).([]int64); bound {
		return !slices.Contains(ids, id), nil
	}
	userID, interactive := streamVisibilityUser(ctx)
	if !interactive {
		return true, nil
	}
	return StreamAccessAllowed(ctx, userID, nodeID, id)
}

func BindStreamVisibility(ctx context.Context, nodeID string) (context.Context, error) {
	if _, bound := ctx.Value(streamVisibilityKey{}).([]int64); bound {
		return ctx, nil
	}
	userID, interactive := streamVisibilityUser(ctx)
	if !interactive {
		return ctx, nil
	}
	ids, err := RestrictedStreamIDs(ctx, userID, nodeID)
	if err != nil {
		return nil, err
	}
	return WithHiddenStreams(ctx, ids), nil
}
