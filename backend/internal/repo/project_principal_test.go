package repo_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"backend/internal/repo"
	"backend/internal/svc/svctest"
	"backend/internal/testkit"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func aliasTestApp(projectID int64, key string, manifest json.RawMessage) repo.ProjectApp {
	return repo.ProjectApp{ProjectID: projectID, AppKey: key, Name: key, SiteType: "dynamic", Status: "active", ManifestJSON: manifest}
}

func TestProjectAppPrincipalIdentity(t *testing.T) {
	service := svctest.NewTestServiceContext(t)
	ctx := svctest.CtxWithUser(1)
	db := service.App.Store.CommonDB()
	r := repo.NewProjectRepo(db)
	firstProject := testkit.Insert(t, db, &repo.Project{ProjectKey: "principal-one", Name: "One", Status: "active", OwnerUserID: 1})
	secondProject := testkit.Insert(t, db, &repo.Project{ProjectKey: "principal-two", Name: "Two", Status: "active", OwnerUserID: 1})
	sourceID := uuid.NewString()
	manifest := json.RawMessage(fmt.Sprintf(`{"sourceAppId":%q,"app_id":%q}`, sourceID, sourceID))
	first, err := r.CreateProjectApp(ctx, aliasTestApp(firstProject.ID, "first", manifest))
	require.NoError(t, err)
	principal, err := uuid.Parse(first.AppPrincipalID)
	require.NoError(t, err)
	require.NotEqual(t, uuid.Nil, principal)
	require.NotEqual(t, sourceID, first.AppPrincipalID)
	copy := aliasTestApp(secondProject.ID, "copy", manifest)
	copy.AppPrincipalID = first.AppPrincipalID
	second, err := r.CreateProjectApp(ctx, copy)
	require.NoError(t, err)
	require.NotEmpty(t, second.AppPrincipalID)
	require.NotEqual(t, first.AppPrincipalID, second.AppPrincipalID, "same package cannot share an installation's authority")
	resolved, err := r.GetProjectAppByPrincipalID(ctx, first.AppPrincipalID)
	require.NoError(t, err)
	require.Equal(t, first.ID, resolved.ID)
	require.Equal(t, firstProject.ID, resolved.ProjectID)
	reserved, err := r.ProjectAppPrincipalReserved(ctx, first.AppPrincipalID)
	require.NoError(t, err)
	require.True(t, reserved)
	for _, invalid := range []string{"", "1", sourceID[:8], strings.ToUpper(first.AppPrincipalID), uuid.Nil.String()} {
		_, err = r.GetProjectAppByPrincipalID(ctx, invalid)
		require.ErrorIs(t, err, repo.ErrInvalidArgument)
	}
	_, err = r.GetProjectAppByPrincipalID(ctx, sourceID)
	require.ErrorIs(t, err, repo.ErrNotFound)
	for _, id := range []string{"", "1", uuid.Nil.String(), sourceID} {
		reserved, err := r.ProjectAppPrincipalReserved(ctx, id)
		require.NoError(t, err)
		require.False(t, reserved)
	}
	first.Name, first.AppPrincipalID = "Updated", second.AppPrincipalID
	updated, err := r.UpdateProjectApp(ctx, first.ID, first)
	require.NoError(t, err)
	require.Equal(t, resolved.AppPrincipalID, updated.AppPrincipalID, "replace/import updates preserve the installation identity")
	require.Error(t, db.Exec("UPDATE project_app SET app_principal_id = ? WHERE id = ?", uuid.NewString(), first.ID).Error,
		"the database rejects identity reassignment even outside the normal repo update")
	require.NoError(t, r.DeleteProjectApp(ctx, first.ProjectID, first.ID, 1))
	_, err = r.GetProjectAppByPrincipalID(ctx, resolved.AppPrincipalID)
	require.ErrorIs(t, err, repo.ErrNotFound)
	reserved, err = r.ProjectAppPrincipalReserved(ctx, strings.ToUpper(resolved.AppPrincipalID))
	require.NoError(t, err)
	require.True(t, reserved, "deleted App identities remain reserved in every UUID spelling")
	replacement, err := r.CreateProjectApp(ctx, aliasTestApp(firstProject.ID, "replacement", manifest))
	require.NoError(t, err)
	require.NotEqual(t, resolved.AppPrincipalID, replacement.AppPrincipalID)
	require.NotEqual(t, second.AppPrincipalID, replacement.AppPrincipalID)
}
