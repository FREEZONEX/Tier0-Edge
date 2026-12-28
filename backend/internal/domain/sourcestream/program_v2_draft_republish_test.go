package sourcestream

import (
	"testing"

	"backend/internal/repo"
	"backend/internal/testkit"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestProgramDraftDeployUsesCurrentSourceRevisionAndKeepsRollbackFenced(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := programV2ServiceContext("uns.stream.manage", "uns.source", "uns.read")
	programV2SourceFixture(t, store, 8101)
	s := New(nil, programV2RealExecutor{}, "")
	defer s.Close()

	def := programV2Definition(`module.exports=api=>{const source=api.sources.use('sensor');api.stream.onRequest({id:'writeback'},()=>({ok:true}));};`)
	def.ProgramSources = []ProgramSourceBinding{{
		Alias: "sensor", SourceID: "8101", ConfigRevision: 1, Resources: []string{"opcua:ns=2;s=temp"},
	}}
	created, err := s.saveProgramV2(ctx, 0, 0, def, programV2Raw(t, def))
	require.NoError(t, err)
	streamID := created["id"].(int64)
	r := repo.NewSourceStreamRepo(store)
	stream, err := r.Stream(ctx, streamID)
	require.NoError(t, err)
	view, err := s.Deploy(ctx, streamID, stream.Revision, 0, 0)
	require.NoError(t, err)
	firstVersion := view["activeVersion"].(int64)

	// Revoking and restoring a Source permission (or any Source configuration
	// save) advances configRevision while the Stream draft remains unchanged.
	source, err := r.Source(ctx, 8101)
	require.NoError(t, err)
	_, err = r.ChangeSource(ctx, 8101, source.Revision, func(_ *gorm.DB, item *repo.Source) error {
		item.ConfigRevision++
		item.Health = "healthy"
		item.DesiredState = "enabled"
		return nil
	})
	require.NoError(t, err)

	stream, err = r.Stream(ctx, streamID)
	require.NoError(t, err)
	view, err = s.Deploy(ctx, streamID, stream.Revision, 0, 0)
	require.NoError(t, err, "publishing the existing draft must bind the current Source configuration")
	require.NotEqual(t, "needs-redeploy", view["executionState"])
	secondVersion := view["activeVersion"].(int64)
	require.NotEqual(t, firstVersion, secondVersion)
	version, err := r.Version(ctx, streamID, secondVersion)
	require.NoError(t, err)
	snapshots, err := version.Sources()
	require.NoError(t, err)
	require.Len(t, snapshots, 1)
	require.EqualValues(t, 2, snapshots[0].ConfigRevision)

	// Rolling back to a historical release must not silently rebind its frozen
	// Source contract after the Source configuration changed.
	stream, err = r.Stream(ctx, streamID)
	require.NoError(t, err)
	_, err = s.Deploy(ctx, streamID, stream.Revision, 0, firstVersion)
	require.ErrorIs(t, err, repo.ErrConflict)
}
