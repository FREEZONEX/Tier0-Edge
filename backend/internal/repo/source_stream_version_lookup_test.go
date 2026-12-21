package repo_test

import (
	"context"
	"testing"

	"backend/internal/repo"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestProgramReleaseNumbersMatchIndividualHistory(t *testing.T) {
	r, store, stream, version := programV2Fixture(t)
	ctx := context.Background()
	later := version
	later.ID++
	require.NoError(t, store.CommonDB().Create(&later).Error)
	other := stream
	other.ID += 100
	other.Name = "another-program"
	other.ActiveVersion = later.ID + 100
	require.NoError(t, store.CommonDB().Create(&other).Error)
	otherVersion := version
	otherVersion.ID = other.ActiveVersion
	otherVersion.StreamID = other.ID
	require.NoError(t, store.CommonDB().Create(&otherVersion).Error)
	require.NoError(t, store.UnsDB().Create(&repo.UnsMeta{
		Kind: "source_plan", ID: "deployment-with-a-string-id", Revision: 1,
		Data: []byte(`{"streamId":"another-stream","programManifest":{}}`),
	}).Error)
	targets := []repo.ProgramReleaseTarget{
		{StreamID: stream.ID, VersionID: version.ID},
		{StreamID: stream.ID, VersionID: later.ID},
		{StreamID: other.ID, VersionID: otherVersion.ID},
		{StreamID: stream.ID, VersionID: later.ID},
		{StreamID: stream.ID, VersionID: later.ID + 1},
	}
	got, err := r.ProgramReleaseNumbers(ctx, targets)
	require.NoError(t, err)
	require.Len(t, got, 3)
	for _, target := range targets[:3] {
		want, err := r.ReleaseNumber(ctx, target.StreamID, target.VersionID)
		require.NoError(t, err)
		require.Equal(t, want, got[target])
	}
	require.NotContains(t, got, targets[4])
	empty, err := r.ProgramReleaseNumbers(ctx, nil)
	require.NoError(t, err)
	require.Empty(t, empty)
	_, err = r.ProgramReleaseNumbers(ctx, []repo.ProgramReleaseTarget{{StreamID: 0, VersionID: 1}})
	require.ErrorIs(t, err, repo.ErrInvalidArgument)
	_, err = r.ProgramReleaseNumbers(ctx, make([]repo.ProgramReleaseTarget, 201))
	require.ErrorIs(t, err, repo.ErrInvalidArgument)
}

func TestProgramVersionLookupPreservesIdentityAndHistoryWithMixedMetadata(t *testing.T) {
	r, store, stream, version := programV2Fixture(t)
	ctx := context.Background()
	var projected repo.StreamVersion
	require.NoError(t, store.UnsDB().Where("id=? AND stream_id=?", version.ID, stream.ID).Take(&projected).Error)
	// Modern metadata identities need not be numeric or belong to this
	// program. Looking up one deployment must not convert unrelated payloads.
	require.NoError(t, store.UnsDB().Create(&repo.UnsMeta{
		Kind: "source_plan", ID: "deployment-with-a-string-id", Revision: 1,
		Data: []byte(`{"streamId":"another-stream","programManifest":{},"sourceRevision":"external-version"}`),
	}).Error)
	got, err := r.Version(ctx, stream.ID, version.ID)
	require.NoError(t, err)
	require.Equal(t, projected, got)
	_, err = r.Version(ctx, stream.ID+1, version.ID)
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)
	require.NoError(t, store.UnsDB().Model(&repo.Stream{}).Where("id=?", stream.ID).Update("deleted_at", 1).Error)
	got, err = r.Version(ctx, stream.ID, version.ID)
	require.NoError(t, err, "immutable history remains readable after deleting the parent")
	require.Equal(t, projected, got)
}
