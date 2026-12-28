package sourcestream

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"backend/internal/industrialread"
	"backend/internal/repo"
	"backend/internal/streamexec"
	"backend/internal/testkit"

	"github.com/stretchr/testify/require"
)

func TestProgramWatchSourceSupportsSourceOwnedIndustrialProtocols(t *testing.T) {
	for _, protocol := range []Protocol{"dlt645", "ethernet-ip", "mc-slmp", "fins", "iec104", "serial-line", "mt-sics", "modbus-rtu", "heidenhain-lsv2"} {
		t.Run(string(protocol), func(t *testing.T) {
			spec, ok := industrialread.Lookup(string(protocol))
			require.True(t, ok)
			var options struct {
				Points []struct {
					ID string `json:"id"`
				} `json:"points"`
			}
			require.NoError(t, json.Unmarshal(spec.ExampleOptions, &options))
			require.NotEmpty(t, options.Points)
			ref := string(protocol) + ":" + options.Points[0].ID
			source := SourceDefinition{
				Name:            "Source-owned " + string(protocol),
				Protocol:        protocol,
				Endpoint:        fmt.Sprintf("%s://127.0.0.1:%d", spec.Network, spec.DefaultPort),
				RuntimeLocation: "local",
				Role:            ClientRole,
				Industrial:      spec.ExampleOptions,
			}
			require.NoError(t, source.Validate())

			binding := ProgramSourceBinding{Alias: "device", SourceID: "8101", ConfigRevision: 1, Resources: []string{ref}}
			definition := StreamDefinition{
				Name: "Industrial watch", Model: ProgramAccess,
				Script:         ScriptDefinition{Code: "module.exports=api=>{};", TimeoutMs: 1000},
				ProgramSources: []ProgramSourceBinding{binding},
			}
			manifest := streamexec.ProgramManifest{
				Sources: []streamexec.ProgramSource{{ID: "8101", Alias: "device", Resources: []string{ref}}},
				Entries: []streamexec.ProgramEntry{{ID: "read", Kind: "source-event", SourceID: "8101", SourceAlias: "device", ResourceRefs: []string{ref}}},
			}
			plan := ExecutionPlan{
				ExecutionRef: ExecutionRef{SourceID: 8101, SourceRevision: 1},
				Definition:   definition, Manifest: &manifest, Entry: &manifest.Entries[0],
			}
			effective, err := plan.programWatchSource(source)
			require.NoError(t, err)
			require.Equal(t, []string{options.Points[0].ID}, industrialOptionPointIDs(t, effective.Industrial))
			require.Nil(t, effective.WatchIndustrial)

			missing := ExecutionPlan{
				ExecutionRef: ExecutionRef{SourceID: 8101, SourceRevision: 1},
				Definition:   definition, Manifest: &manifest, Entry: &manifest.Entries[0],
			}
			missing.Definition.ProgramSources = []ProgramSourceBinding{binding}
			missing.Definition.ProgramSources[0].Resources = []string{string(protocol) + ":missing"}
			missing.Manifest = &streamexec.ProgramManifest{
				Sources: []streamexec.ProgramSource{{ID: "8101", Alias: "device", Resources: []string{string(protocol) + ":missing"}}},
				Entries: []streamexec.ProgramEntry{{ID: "read", Kind: "source-event", SourceID: "8101", SourceAlias: "device", ResourceRefs: []string{string(protocol) + ":missing"}}},
			}
			missing.Entry = &missing.Manifest.Entries[0]
			_, err = missing.programWatchSource(source)
			require.Error(t, err)
		})
	}
}

func industrialOptionPointIDs(t *testing.T, raw json.RawMessage) []string {
	t.Helper()
	var options struct {
		Points []struct {
			ID string `json:"id"`
		} `json:"points"`
	}
	require.NoError(t, json.Unmarshal(raw, &options))
	ids := make([]string, 0, len(options.Points))
	for _, point := range options.Points {
		ids = append(ids, point.ID)
	}
	return ids
}

func TestIndustrialWatchFiltersUnselectedPoints(t *testing.T) {
	source := SourceDefinition{
		Name: "FINS points", Protocol: FINS, Endpoint: "udp://127.0.0.1:9600",
		RuntimeLocation: "local", Role: ClientRole,
		Industrial: json.RawMessage(`{"sourceNode":10,"destinationNode":20,"points":[{"id":"a","address":"DM:1"},{"id":"b","address":"DM:2"},{"id":"c","address":"DM:3"}]}`),
	}
	req := require.New(t)
	filtered, err := filterIndustrialWatchPoints(source, []string{"fins:a", "fins:c"})
	req.NoError(err)
	req.Equal([]string{"a", "c"}, industrialOptionPointIDs(t, filtered.Industrial))
	req.Contains(string(filtered.Industrial), `"sourceNode":10`)
	req.Equal([]string{"a", "b", "c"}, industrialOptionPointIDs(t, source.Industrial), "filtering must not mutate the Source")
	_, err = filterIndustrialWatchPoints(source, []string{"fins:missing"})
	req.Error(err)
	_, err = filterIndustrialWatchPoints(source, []string{"fins:a", "fins:a"})
	req.Error(err)

	refs := []string{"fins:a", "fins:c"}
	binding := ProgramSourceBinding{Alias: "device", SourceID: "8101", ConfigRevision: 1, Resources: refs}
	definition := StreamDefinition{
		Name: "Industrial watch", Model: ProgramAccess,
		Script:         ScriptDefinition{Code: "module.exports=api=>{};", TimeoutMs: 1000},
		ProgramSources: []ProgramSourceBinding{binding},
	}
	manifest := streamexec.ProgramManifest{
		Sources: []streamexec.ProgramSource{{ID: "8101", Alias: "device", Resources: refs}},
		Entries: []streamexec.ProgramEntry{{ID: "read", Kind: "source-event", SourceID: "8101", SourceAlias: "device", ResourceRefs: refs}},
	}
	plan := ExecutionPlan{
		ExecutionRef: ExecutionRef{SourceID: 8101, SourceRevision: 1},
		Definition:   definition, Manifest: &manifest, Entry: &manifest.Entries[0],
	}
	effective, err := plan.programWatchSource(source)
	req.NoError(err)
	req.Equal([]string{"a", "c"}, industrialOptionPointIDs(t, effective.Industrial))
}

func TestModbusRTUDeclaredPointsPublishWatchAndRead(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := programV2ServiceContext("uns.stream.manage", "uns.stream.execute", "uns.source", "uns.read")
	r := repo.NewSourceStreamRepo(store)
	definition := SourceDefinition{
		Name: "Modbus RTU blocks", Protocol: ModbusRTU, Endpoint: "tcp://127.0.0.1:4001", RuntimeLocation: "local",
		Industrial: json.RawMessage(`{"unitId":1,"points":[
			{"id":"co-0","address":"coil:0","count":2,"writable":true},
			{"id":"di-0","address":"discrete:0","count":2},
			{"id":"hr-0","address":"holding:0","count":2},
			{"id":"ir-0","address":"input:0","count":2}
		]}`),
	}
	require.NoError(t, definition.Validate())
	raw, err := json.Marshal(definition)
	require.NoError(t, err)
	source, err := r.CreateSource(ctx, repo.Source{ID: 9501, Name: definition.Name, Protocol: string(ModbusRTU), Document: string(raw)})
	require.NoError(t, err)
	require.Equal(t, "[]", source.Resources, "the Source has never refreshed Data inputs")
	require.NoError(t, r.ObserveSource(ctx, source.ID, source.Revision, "healthy", "", nil))

	stub := &writebackStubRuntime{result: []uint16{4660}}
	svc := New(stub, programV2RealExecutor{}, "")
	t.Cleanup(svc.Close)
	svc.SetAsyncReady(func() bool { return true })

	catalog, err := svc.EdgeResourceCatalog(ctx, source.ID, source.ConfigRevision)
	require.NoError(t, err)
	resources := catalog.(map[string]any)["resources"].([]edgeResource)
	refs := make([]string, 0, len(resources))
	for _, resource := range resources {
		refs = append(refs, resource.ResourceRef)
	}
	require.Equal(t, []string{"modbus-rtu:co-0", "modbus-rtu:di-0", "modbus-rtu:hr-0", "modbus-rtu:ir-0"}, refs)

	read, err := svc.EdgeResourceRead(ctx, source.ID, source.ConfigRevision, "modbus-rtu:hr-0", EdgeResourceReadParams{}, 1000)
	require.NoError(t, err)
	require.Equal(t, []any{map[string]any{"value": []any{float64(4660)}}}, read.(map[string]any)["items"])
	require.Len(t, stub.invokes, 1)
	require.Equal(t, "modbus-rtu:hr-0", stub.invokes[0].ref)
	require.Equal(t, map[string]any{"operation": "read"}, stub.invokes[0].input)

	streamDef := programV2Definition(`module.exports = api => {
  const source = api.sources.use("device");
  api.stream.onMessage({ id: "read", source, resourceRefs: ["modbus-rtu:hr-0", "modbus-rtu:ir-0"] }, () => {});
};`)
	streamDef.Name = "Modbus RTU Declared Points"
	streamDef.ProgramSources = []ProgramSourceBinding{{
		Alias: "device", SourceID: "9501", ConfigRevision: source.ConfigRevision,
		Resources: []string{"modbus-rtu:hr-0", "modbus-rtu:ir-0"},
	}}
	manifest, snapshots, err := svc.compileProgramV2(ctx, streamDef, false)
	require.NoError(t, err)
	require.Len(t, manifest.Sources, 1)
	require.Equal(t, []string{"modbus-rtu:hr-0", "modbus-rtu:ir-0"}, snapshots[0].Resources)
	require.Empty(t, snapshots[0].DeclaredResources)

	rawDoc := programV2Raw(t, streamDef)
	saved, err := svc.saveProgramV2(ctx, 0, 0, streamDef, rawDoc)
	require.NoError(t, err)
	streamRow, err := r.Stream(ctx, saved["id"].(int64))
	require.NoError(t, err)
	_, err = svc.deployProgramV2(ctx, streamRow, streamRow.Revision, 0, streamDef, rawDoc)
	require.NoError(t, err)

	readDef := programV2Definition(`module.exports = api => {
  const source = api.sources.use("device");
  api.stream.onRequest({ id: "read" }, async ctx => source.read("modbus-rtu:hr-0"));
};`)
	readDef.Name = "Modbus RTU Request Read"
	readDef.ProgramSources = streamDef.ProgramSources
	readRaw := programV2Raw(t, readDef)
	savedRead, err := svc.saveProgramV2(ctx, 0, 0, readDef, readRaw)
	require.NoError(t, err)
	readStream, err := r.Stream(ctx, savedRead["id"].(int64))
	require.NoError(t, err)
	deployed, err := svc.deployProgramV2(ctx, readStream, readStream.Revision, 0, readDef, readRaw)
	require.NoError(t, err)
	versionID := deployed["activeVersion"].(int64)
	version, err := r.Version(ctx, readStream.ID, versionID)
	require.NoError(t, err)
	readManifest, err := version.ProgramV2Manifest()
	require.NoError(t, err)
	readSnapshots, err := version.Sources()
	require.NoError(t, err)

	stub.invokes = nil
	runID := "modbus-rtu-read-run-1"
	require.NoError(t, store.UnsDB().Create(&repo.StreamRun{
		ID: runID, StreamID: readStream.ID, VersionID: versionID, EntryID: "read",
		Model: "program", Status: "processing", Summary: "{}", CreatedAt: time.Now().UnixMilli(),
	}).Error)
	host, err := svc.ProgramV2Host(ctx, readManifest, readSnapshots, runID, "read", nil, false, nil, nil)
	require.NoError(t, err)
	resp, err := host(ctx, streamexec.ProgramCall{
		ID: 1, Kind: "source.read", SourceID: "9501", ResourceRef: "modbus-rtu:hr-0",
	})
	require.NoError(t, err)
	require.Contains(t, string(resp), "4660")
	require.Len(t, stub.invokes, 1)
	require.Equal(t, "modbus-rtu:hr-0", stub.invokes[0].ref)
}
