// EtherCAT 的只读对象只属于当前 Stream。
package sourcestream

import (
	"encoding/json"
	"strconv"
	"testing"

	"backend/internal/domain/sourcehealth"
	"backend/internal/repo"
	"backend/internal/streamexec"
	"backend/internal/testkit"
	"github.com/stretchr/testify/require"
)

func TestEtherCATReadPermissions(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := programV2ServiceContext("uns.source", "uns.read")
	def := SourceDefinition{Name: "CoE", Protocol: EtherCAT, RuntimeLocation: "local", Endpoint: "ethercat://local/0",
		Industrial: json.RawMessage(`{"points":[{"id":"deviceType","address":"0:0x1000:0:uint32"},{"id":"temperature","address":"1:0x6000:1:float32"}]}`)}
	require.Error(t, def.Validate())
	def.Industrial = json.RawMessage(`{}`)
	require.NoError(t, def.Validate())
	doc, err := json.Marshal(def)
	require.NoError(t, err)
	row, err := repo.NewSourceStreamRepo(store).CreateSource(ctx, repo.Source{ID: 9177, Name: def.Name, Protocol: string(EtherCAT), Document: string(doc)})
	require.NoError(t, err)
	history, err := repo.NewSourceHistoryRepo(store).History(ctx, strconv.FormatInt(row.ID, 10), 0, 1, false)
	require.NoError(t, err)
	require.Len(t, history.Revisions, 1)
	require.Equal(t, "ethercat", history.Revisions[0].Protocol)
	require.Equal(t, "verified", history.Revisions[0].Integrity)
	stub := &writebackStubRuntime{result: float64(0)}
	svc := New(stub, nil, "")
	t.Cleanup(svc.Close)
	const ref = "ethercat:deviceType"
	require.Empty(t, declaredDeviceResources(def, row.ConfigRevision))
	_, err = svc.EdgeResourceRead(ctx, row.ID, row.ConfigRevision, ref, EdgeResourceReadParams{}, 0)
	require.Error(t, err)
	check, err := svc.CheckSource(ctx, row.ID, sourcehealth.Data, 5000)
	require.NoError(t, err)
	require.Equal(t, "SOURCE_DATA_CHECK_UNSUPPORTED", check.ErrorCode)
	require.Empty(t, stub.invokes)
	bind := func(raw string) (SourceDefinition, error) {
		return programAcquiredSource(def, []string{ref}, map[string]json.RawMessage{"points": json.RawMessage(raw)})
	}
	for _, bad := range []string{`[]`, `[{"id":"other","address":"0:0x1000:0:uint32","count":1}]`, `[{"id":"deviceType","address":"0:0x1000:0:uint32","count":1,"writable":true}]`, `[{"id":"deviceType","address":"0:0x0000:0:uint32","count":1}]`} {
		_, err = bind(bad)
		require.Error(t, err, bad)
	}
	watch, err := bind(`[{"id":"deviceType","address":"0:0x1000:0:uint32","count":1}]`)
	require.NoError(t, err)
	resources := programAcquiredNativeResources(def, watch)
	require.Len(t, resources, 1)
	require.Equal(t, ref, resources[0].ID)
	require.Empty(t, programV2NativeActions(def, &resources[0]))
	_, err = programV2Operation(def, &resources[0], streamexec.ProgramCall{Kind: "source.write", ResourceRef: ref, Input: json.RawMessage(`{"value":1}`)})
	require.ErrorIs(t, err, streamexec.ErrSourceDenied)
	require.Nil(t, def.WatchIndustrial)
}
