package sourcestream

import (
	"context"
	"testing"

	"backend/internal/contextx"
	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/stretchr/testify/require"
)

func TestEngineerEditAndPublishWithinExistingBindings(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	s := New(nil, programV2RealExecutor{}, "")
	t.Cleanup(s.Close)
	caller := func(action string, site bool) context.Context {
		return contextx.WithSubject(context.Background(), contextx.Subject{AuthType: "fleetTask",
			FleetTask:    &contextx.FleetTaskSubject{NodeID: "local", Scope: "runtime.execute", GrantID: "23/0/", EngineerAction: action, EngineerSiteWide: site},
			ResourceKeys: map[string]struct{}{"uns.source": {}, "uns.stream.manage": {}, "uns.read": {}}})
	}
	def := programV2Definition(`module.exports=api=>api.stream.onRequest({id:"echo"},ctx=>ctx.input);`)
	view, err := s.SaveStream(caller("edit", true), 0, 0, def)
	require.NoError(t, err)
	id := view["id"].(int64)
	changed := def
	changed.Script.Code = `module.exports=api=>{
		const sibling=api.sources.use({id:"8212",resources:["opcua:ns=2;s=Sibling"]});
		api.stream.onRequest({id:"echo"},()=>sibling.read("opcua:ns=2;s=Sibling"));
	};`
	edit := caller("edit", false)
	_, err = s.SaveStream(edit, id, 1, changed)
	require.ErrorIs(t, err, ErrForbidden)
	def.Name = "Assigned Stream"
	view, err = s.SaveStream(edit, id, 1, def)
	require.NoError(t, err)
	deploy := caller("deploy", false)
	view, err = s.Deploy(deploy, id, view["revision"].(int64), 0, 0)
	require.NoError(t, err)
	v, err := repo.NewSourceStreamRepo(store).Version(deploy, id, view["activeVersion"].(int64))
	require.NoError(t, err)
	require.True(t, v.EngineerAcquisition())
	_, err = v.ProgramV2Manifest()
	require.NoError(t, err)
}
