package appinstall

import (
	"context"
	"time"

	"backend/internal/contextx"
	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
)

// Work history follows the App management catalog, including stopped and not-yet-installed Apps.
func appWorkUser(ctx context.Context) (int64, error) {
	actor, _ := contextx.SubjectFrom(ctx)
	if !sessionPermission(ctx, "uns.app.manage") {
		return 0, forbiddenRequest("App management permission required")
	}
	member, err := repo.IsActiveWorkspaceMember(ctx, actor.UserID)
	if err != nil {
		return 0, err
	}
	if !member {
		return 0, forbiddenRequest("App access is forbidden")
	}
	return actor.UserID, nil
}

func (m *Management) WorkList(ctx context.Context, view string, page int) (repo.NativeAppWorkPage, error) {
	userID, err := appWorkUser(ctx)
	if err != nil {
		return repo.NativeAppWorkPage{}, err
	}
	if (view != "recent" && view != "favorite") || page < 1 || page > 1000000 {
		return repo.NativeAppWorkPage{}, invalidRequest("Invalid work list or page")
	}
	return repo.NewNativeAppWorkRepo(ctx).List(ctx, userID, view, page, 8)
}

func (m *Management) UpdateWork(ctx context.Context, appID, action string) error {
	userID, err := appWorkUser(ctx)
	if err != nil {
		return err
	}
	if !unsmeta.ValidID(appID) {
		return invalidRequest("Invalid App identity")
	}
	store := repo.NewNativeAppWorkRepo(ctx)
	switch action {
	case "visit":
		return store.Record(ctx, userID, appID, "recent", 5*time.Minute)
	case "activity":
		return store.Record(ctx, userID, appID, "recent", 0)
	case "favorite":
		return store.Record(ctx, userID, appID, "favorite", 0)
	case "remove":
		return store.Remove(ctx, userID, appID, "recent")
	case "unfavorite":
		return store.Remove(ctx, userID, appID, "favorite")
	default:
		return invalidRequest("Invalid work action")
	}
}
