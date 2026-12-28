package sourcestream

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"backend/internal/repo"
	"backend/internal/streamexec"
	"backend/internal/testkit"
	"github.com/stretchr/testify/require"
)

func TestOPCDALegacyMixedItemIdsAreCanonicalized(t *testing.T) {
	var source SourceDefinition
	require.NoError(t, json.Unmarshal([]byte(`{"name":"DA","protocol":"opcda","endpoint":"opcda://device","runtimeLocation":"local","opcda":{"clsid":"D9A0B0C1-5E21-49C7-9C0E-2D7B6A1F0001","itemIds":["opcda:Random.Real8","opcda:Bucket Brigade.Int4","Random.Real8"],"writableItemIds":["opcda:Bucket Brigade.Int4"]}}`), &source))
	require.Equal(t, []string{"Random.Real8", "Bucket Brigade.Int4"}, source.OPCDA.ItemIDs)
	require.Equal(t, []string{"Bucket Brigade.Int4"}, source.OPCDA.WritableItemIDs)

	var legitimate SourceDefinition
	require.NoError(t, json.Unmarshal([]byte(`{"name":"DA","protocol":"opcda","endpoint":"opcda://device","runtimeLocation":"local","opcda":{"clsid":"D9A0B0C1-5E21-49C7-9C0E-2D7B6A1F0001","itemIds":["opcda:Vendor.Point"]}}`), &legitimate))
	require.Equal(t, []string{"opcda:Vendor.Point"}, legitimate.OPCDA.ItemIDs)
}

func TestOPCDAOnlyAllowsDeclaredReadOnlyResources(t *testing.T) {
	source := SourceDefinition{Protocol: OPCDA, OPCDA: &OPCDAOptions{ItemIDs: []string{"point.one"}}}
	resource := &NativeResource{ID: "opcda:point.one", Models: []AccessModel{Publish, Subscribe, RequestReply}}
	if _, err := programV2ResourceDefinition(source, resource); err != nil {
		t.Fatal(err)
	}
	if got := programV2NativeActions(source, resource); !reflect.DeepEqual(got, []string{"source.read"}) {
		t.Fatalf("unexpected actions: %v", got)
	}
	resource.ID = "opcda:other"
	if _, err := programV2ResourceDefinition(source, resource); err != streamexec.ErrSourceDenied {
		t.Fatalf("undeclared resource: %v", err)
	}
	if actions := programV2NativeActions(source, resource); len(actions) != 0 {
		t.Fatalf("undeclared resource received actions: %v", actions)
	}
	if err := validateSharedCredentialKind(source, Credential{Kind: "basic"}); err != nil {
		t.Fatalf("basic credential rejected: %v", err)
	}
	if err := validateSharedCredentialKind(source, Credential{Kind: "custom"}); err == nil {
		t.Fatal("custom credentials accepted")
	}
	source.OPCDA.WritableItemIDs = []string{"point.one"}
	writable := &NativeResource{ID: "opcda:point.one", Models: []AccessModel{Publish, Subscribe, RequestReply}}
	if got := programV2NativeActions(source, writable); !reflect.DeepEqual(got, []string{"source.read", "source.write"}) {
		t.Fatalf("unexpected writable actions: %v", got)
	}
	if _, err := programV2Operation(source, writable, streamexec.ProgramCall{Kind: "source.write", ResourceRef: "opcda:point.one", Input: json.RawMessage(`{"value":42}`)}); err != nil {
		t.Fatalf("writable operation rejected: %v", err)
	}
	operation, err := programV2Operation(source, writable, streamexec.ProgramCall{Kind: "source.write", ResourceRef: "opcda:point.one", Input: json.RawMessage(`{"value":42,"valueType":"r8"}`)})
	if err != nil {
		t.Fatalf("writable operation with valueType rejected: %v", err)
	}
	payload := operation.(map[string]any)
	if payload["valueType"] != "r8" || string(payload["value"].(json.RawMessage)) != "42" {
		t.Fatalf("unexpected typed write operation: %#v", payload)
	}
	for _, invalid := range []string{`{"value":42,"extra":1}`, `{"value":42,"valueType":1}`, `{"valueType":"r8"}`, `{"value":42,"valueType":""}`} {
		if _, err := programV2Operation(source, writable, streamexec.ProgramCall{Kind: "source.write", ResourceRef: "opcda:point.one", Input: json.RawMessage(invalid)}); err != streamexec.ErrSourceDenied {
			t.Fatalf("invalid write payload %s returned %v", invalid, err)
		}
	}
	readOnly := &NativeResource{ID: "opcda:point.one", Models: []AccessModel{Publish, RequestReply}}
	if _, err := programV2Operation(source, readOnly, streamexec.ProgramCall{Kind: "source.write", ResourceRef: "opcda:point.one", Input: json.RawMessage(`{"value":42}`)}); err != streamexec.ErrSourceDenied {
		t.Fatalf("read-only resource accepted write: %v", err)
	}
	invalid := SourceDefinition{
		Name: "bad writable", Protocol: OPCDA, Endpoint: "opcda://127.0.0.1", RuntimeLocation: "local",
		OPCDA: &OPCDAOptions{CLSID: "D9A0B0C1-5E21-49C7-9C0E-2D7B6A1F0001", ItemIDs: []string{"point.one"}, WritableItemIDs: []string{"point.two"}},
	}
	if invalid.Validate() == nil {
		t.Fatal("writable item outside itemIds accepted")
	}
}

func TestOPCDAAcquisitionRestrictsPointsAndPreservesSource(t *testing.T) {
	source := SourceDefinition{Protocol: OPCDA, OPCDA: &OPCDAOptions{CLSID: "D9A0B0C1-5E21-49C7-9C0E-2D7B6A1F0001", ItemIDs: []string{"point.one", "point.two"}, PollIntervalMs: 1000}}
	acquisition := map[string]json.RawMessage{"pollIntervalMs": json.RawMessage(`2000`)}
	effective, err := programAcquiredSource(source, []string{"opcda:point.two"}, acquisition)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(effective.OPCDA.ItemIDs, []string{"point.two"}) || effective.OPCDA.PollIntervalMs != 2000 {
		t.Fatalf("unexpected selection: %+v", effective.OPCDA)
	}
	if !reflect.DeepEqual(source.OPCDA.ItemIDs, []string{"point.one", "point.two"}) || source.OPCDA.PollIntervalMs != 1000 {
		t.Fatalf("source was mutated: %+v", source.OPCDA)
	}
	for _, refs := range [][]string{{"opcda:unknown"}, {"point.one"}, {"opcda:point.one", "opcda:point.one"}} {
		if _, err := programAcquiredSource(source, refs, nil); err == nil {
			t.Fatalf("accepted invalid resources: %v", refs)
		}
	}
	if _, err := programAcquiredSource(source, []string{"opcda:point.one"}, map[string]json.RawMessage{"pollIntervalMs": json.RawMessage(`100`)}); err == nil {
		t.Fatal("accepted a poll interval shorter than one second")
	}
}

func TestOPCDADeclaredWritebackPublishesWithoutDiscovery(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := programV2ServiceContext("uns.stream.manage", "uns.stream.execute", "uns.source", "uns.read", "uns.write")
	r := repo.NewSourceStreamRepo(store)
	definition := SourceDefinition{
		Name: "OPC DA whitelist", Protocol: OPCDA, Endpoint: "opcda://127.0.0.1", RuntimeLocation: "local",
		OPCDA: &OPCDAOptions{
			CLSID:           "D9A0B0C1-5E21-49C7-9C0E-2D7B6A1F0001",
			ItemIDs:         []string{"Bucket Brigade.Int4", "Bucket Brigade.Boolean"},
			WritableItemIDs: []string{"Bucket Brigade.Int4", "Bucket Brigade.Boolean"},
		},
	}
	require.NoError(t, definition.Validate())
	raw, err := json.Marshal(definition)
	require.NoError(t, err)
	source, err := r.CreateSource(ctx, repo.Source{ID: 9401, Name: definition.Name, Protocol: string(OPCDA), Document: string(raw)})
	require.NoError(t, err)
	require.Equal(t, "[]", source.Resources, "the Source has never refreshed Data inputs")
	require.NoError(t, r.ObserveSource(ctx, source.ID, source.Revision, "healthy", "", nil))

	stub := &writebackStubRuntime{}
	svc := New(stub, programV2RealExecutor{}, "")
	t.Cleanup(svc.Close)
	streamDef := programV2Definition(`module.exports = api => {
  const source = api.sources.use({ id: "9401", resources: ["opcda:Bucket Brigade.Int4"] });
  api.stream.onRequest({ id: "writeback" }, async ctx => source.write("opcda:Bucket Brigade.Int4", { value: ctx.input.value }));
};`)
	streamDef.Name = "OPC DA Writeback"
	rawDoc := programV2Raw(t, streamDef)
	saved, err := svc.saveProgramV2(ctx, 0, 0, streamDef, rawDoc)
	require.NoError(t, err)
	streamRow, err := r.Stream(ctx, saved["id"].(int64))
	require.NoError(t, err)
	deployed, err := svc.deployProgramV2(ctx, streamRow, streamRow.Revision, 0, streamDef, rawDoc)
	require.NoError(t, err, "declared writable points must publish before Data inputs Browse")
	versionID := deployed["activeVersion"].(int64)
	version, err := r.Version(ctx, streamRow.ID, versionID)
	require.NoError(t, err)
	manifest, err := version.ProgramV2Manifest()
	require.NoError(t, err)
	snapshots, err := version.Sources()
	require.NoError(t, err)
	require.Equal(t, []string{"opcda:Bucket Brigade.Int4"}, snapshots[0].Resources)
	require.Empty(t, snapshots[0].DeclaredResources)

	runID := "opcda-wb-run-1"
	require.NoError(t, store.UnsDB().Create(&repo.StreamRun{
		ID: runID, StreamID: streamRow.ID, VersionID: versionID, EntryID: "writeback",
		Model: "program", Status: "processing", Summary: "{}", CreatedAt: time.Now().UnixMilli(),
	}).Error)
	host, err := svc.ProgramV2Host(ctx, manifest, snapshots, runID, "writeback", nil, false, nil, nil)
	require.NoError(t, err)
	resp, err := host(ctx, streamexec.ProgramCall{
		ID: 1, Kind: "source.write", SourceID: "9401",
		ResourceRef: "opcda:Bucket Brigade.Int4", Input: json.RawMessage(`{"value":4321}`),
	})
	require.NoError(t, err)
	require.Contains(t, string(resp), `"operation-accepted"`)
	require.Len(t, stub.invokes, 1)
	payload := stub.invokes[0].input.(map[string]any)
	require.Equal(t, "write", payload["operation"])
	require.Equal(t, json.RawMessage("4321"), payload["value"])
}

func TestOPCDASourceUpdateRequiresReverificationBeforeDeploy(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := programV2ServiceContext("uns.stream.manage", "uns.stream.execute", "uns.source", "uns.read", "uns.write")
	r := repo.NewSourceStreamRepo(store)
	definition := SourceDefinition{
		Name: "OPC DA update", Protocol: OPCDA, Endpoint: "opcda://127.0.0.1", RuntimeLocation: "local",
		OPCDA: &OPCDAOptions{
			CLSID: "D9A0B0C1-5E21-49C7-9C0E-2D7B6A1F0001", ItemIDs: []string{"Bucket Brigade.Int4"},
		},
	}
	require.NoError(t, definition.Validate())
	raw, err := json.Marshal(definition)
	require.NoError(t, err)
	source, err := r.CreateSource(ctx, repo.Source{ID: 9403, Name: definition.Name, Protocol: string(OPCDA), Document: string(raw)})
	require.NoError(t, err)
	require.NoError(t, r.ObserveSource(ctx, source.ID, source.Revision, "healthy", "", nil))

	stub := &writebackStubRuntime{}
	svc := New(stub, programV2RealExecutor{}, "")
	t.Cleanup(svc.Close)
	svc.SetAsyncReady(func() bool { return true })

	definition.OPCDA.ItemIDs = []string{"Bucket Brigade.Int4", "Bucket Brigade.Boolean"}
	updated, err := svc.UpdateSource(ctx, source.ID, source.Revision, definition, "")
	require.NoError(t, err)
	require.Equal(t, "unverified", updated["health"])
	require.NotContains(t, updated, "connectionCheck", "changed configuration cannot reuse the old verification")
	require.Greater(t, updated["configRevision"].(int64), source.ConfigRevision)

	streamDef := programV2Definition(`module.exports = api => {
  const source = api.sources.use({ id: "9403", resources: ["opcda:Bucket Brigade.Int4"] });
  api.stream.onRequest({ id: "read" }, async () => source.read("opcda:Bucket Brigade.Int4"));
};`)
	streamDef.Name = "OPC DA reverify"
	rawDoc := programV2Raw(t, streamDef)
	saved, err := svc.saveProgramV2(ctx, 0, 0, streamDef, rawDoc)
	require.NoError(t, err)
	streamRow, err := r.Stream(ctx, saved["id"].(int64))
	require.NoError(t, err)
	_, err = svc.deployProgramV2(ctx, streamRow, streamRow.Revision, 0, streamDef, rawDoc)
	var unhealthy *repo.SourceNotHealthyError
	require.ErrorAs(t, err, &unhealthy)
	require.Equal(t, source.ID, unhealthy.ID)
	require.Contains(t, unhealthy.Error(), "Check its connection")

	_, err = svc.Probe(ctx, source.ID, nil, 1000)
	require.NoError(t, err)
	_, err = svc.deployProgramV2(ctx, streamRow, streamRow.Revision, 0, streamDef, rawDoc)
	require.NoError(t, err)
}
