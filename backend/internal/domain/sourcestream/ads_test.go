package sourcestream

import (
	"backend/internal/streamexec"
	"context"
	"encoding/json"
	"testing"
	"time"

	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/stretchr/testify/require"
)

func TestADSStreamOwnsPoints(t *testing.T) {
	conn := SourceDefinition{Name: "PLC", Protocol: ADS, RuntimeLocation: "local", Endpoint: "tcp://127.0.0.1:48898",
		Industrial: json.RawMessage(`{"sourceNetId":"1.2.3.4.1.1","targetNetId":"5.6.7.8.1.1","sourcePort":32905,"targetPort":851}`)}
	require.NoError(t, conn.Validate())
	require.False(t, conn.Supports(Subscribe))
	legacy := conn
	legacy.Industrial = json.RawMessage(`{"sourceNetId":"1.2.3.4.1.1","targetNetId":"5.6.7.8.1.1","sourcePort":32905,"targetPort":851,"points":[{"id":"a","address":"0x4020:0","count":2}]}`)
	require.Error(t, legacy.Validate())
	refs := []string{"ads:a"}
	bind := func(raw string) (SourceDefinition, error) {
		return programAcquiredSource(conn, refs, map[string]json.RawMessage{"points": json.RawMessage(raw), "pollIntervalMs": json.RawMessage("1200")})
	}
	for _, bad := range []string{`[]`, `[{"id":"other","address":"0x4020:0","count":2,"dataType":"INT"}]`, `[{"id":"a","address":"0x4020:0","count":2,"dataType":"INT","writable":true}]`, `[{"id":"a","address":"0x4020:0","count":2}]`, `[{"id":"a","address":"symbol:MAIN.a","count":1,"dataType":"REAL"}]`} {
		_, err := bind(bad)
		require.Error(t, err, bad)
	}
	a, err := bind(`[{"id":"a","address":"symbol:MAIN.a","count":2,"dataType":"INT"}]`)
	require.NoError(t, err)
	b, err := bind(`[{"id":"a","address":"0x4020:0","count":4,"dataType":"REAL"}]`)
	require.NoError(t, err)
	acquisition := map[string]json.RawMessage{
		"points": json.RawMessage(`[{"id":"a","address":"symbol:MAIN.motor[-1].name","count":16,"dataType":"WSTRING"}]`),
		"method": json.RawMessage(`"subscribe"`),
	}
	sub, err := programAcquiredSource(conn, refs, acquisition)
	require.NoError(t, err)
	require.Equal(t, "subscribe", sub.WatchIndustrial.Method)
	require.Empty(t, a.WatchIndustrial.Method)
	acquisition["pollIntervalMs"] = json.RawMessage("60001")
	_, err = programAcquiredSource(conn, refs, acquisition)
	require.Error(t, err)
	acquisition["method"] = json.RawMessage(`"poll"`)
	_, err = programAcquiredSource(conn, refs, acquisition)
	require.NoError(t, err)
	acquisition["method"] = json.RawMessage(`"push"`)
	_, err = programAcquiredSource(conn, refs, acquisition)
	require.Error(t, err)
	require.Nil(t, conn.WatchIndustrial)
	require.Equal(t, "symbol:MAIN.a", a.WatchIndustrial.Points[0].Address)
	require.Equal(t, 1200, a.WatchIndustrial.PollIntervalMs)
	require.Equal(t, "REAL", b.WatchIndustrial.Points[0].DataType)
	doc, err := json.Marshal(a)
	require.NoError(t, err)
	require.NotContains(t, string(doc), "MAIN.a")
	resources := programAcquiredNativeResources(conn, a)
	require.Len(t, resources, 1)
	require.Equal(t, refs[0], resources[0].ID)
	require.Empty(t, programV2NativeActions(conn, &resources[0]))
	store, _ := testkit.NewTestDB(t)
	ctx := programV2ServiceContext("uns.source", "uns.read")
	row, err := repo.NewSourceStreamRepo(store).CreateSource(ctx, repo.Source{ID: 9181, Name: conn.Name, Protocol: "ads", Document: string(doc)})
	require.NoError(t, err)
	svc := New(&writebackStubRuntime{}, nil, "")
	t.Cleanup(svc.Close)
	_, err = svc.Discover(ctx, row.ID, row.Revision, "ads:symbols:")
	require.ErrorIs(t, err, ErrForbidden)
	_, err = svc.Discover(programV2ServiceContext("uns.source", "uns.source.manage"), row.ID, row.Revision, "ads:symbols:")
	require.NoError(t, err)
	_, err = svc.Discover(ctx, row.ID, row.Revision+1, "ads:symbols:")
	require.ErrorIs(t, err, repo.ErrConflict)
}

func TestADSPointSampleTime(t *testing.T) {
	tag := pointOutputTag{ResourceRef: "ads:speed", DataType: "integer"}
	input := SourceInput{ResourceRef: tag.ResourceRef, ReceivedAt: 1200, Data: 21}
	require.Equal(t, int64(1200), tag.reading(input).SampleTime)
	input.PointSampleTime = 900
	require.Equal(t, int64(900), tag.reading(input).SampleTime)
	input.PointStatus = "BadDecodingError"
	require.Equal(t, int64(900), tag.reading(input).SampleTime)
	require.Equal(t, int64(1200), input.ReceivedAt)
}

type adsPreviewRuntime struct {
	sourceEventTestRuntime
	calls []string
}

func (r *adsPreviewRuntime) PollOnce(ctx context.Context, id int64, source RuntimeSource, cred Credential, emit func(SourceInput) error) error {
	r.calls = append(r.calls, source.WatchIndustrial.Method)
	return emit(SourceInput{ResourceRef: "ads:a", Data: 21, ReceivedAt: 1200})
}

func (r *adsPreviewRuntime) Watch(ctx context.Context, id int64, source RuntimeSource, cred Credential, emit func(SourceInput) error) error {
	return r.PollOnce(ctx, id, source, cred, emit)
}

func TestADSPreviewReadOnly(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := programV2ServiceContext("uns.read", "uns.source", "uns.source.manage", "uns.stream.execute")
	source := SourceDefinition{Name: "preview", Protocol: ADS, RuntimeLocation: "local", Endpoint: "tcp://127.0.0.1:48898", Industrial: json.RawMessage(`{"sourceNetId":"1.2.3.4.1.1","targetNetId":"5.6.7.8.1.1","sourcePort":32905,"targetPort":851}`)}
	doc, err := json.Marshal(source)
	require.NoError(t, err)
	row, err := repo.NewSourceStreamRepo(store).CreateSource(ctx, repo.Source{ID: 9181, Name: source.Name, Protocol: "ads", Document: string(doc)})
	require.NoError(t, err)
	rt := &adsPreviewRuntime{}
	svc := New(rt, nil, "")
	t.Cleanup(svc.Close)
	def := programV2Definition("")
	def.ProgramSources = []ProgramSourceBinding{{Alias: "tags", SourceID: "9181", Resources: []string{"ads:a"}, ConfigRevision: row.ConfigRevision, Acquisition: map[string]json.RawMessage{"method": json.RawMessage(`"subscribe"`), "points": json.RawMessage(`[{"id":"a","address":"symbol:MAIN.a","count":2,"dataType":"INT"}]`)}}}
	def.Extensions = map[string]json.RawMessage{"pointOutput": json.RawMessage(`{"policy":{"mode":"every"},"tags":[{"tagCode":"a","name":"test","resourceRef":"ads:a","address":"symbol:MAIN.a","dataType":"integer","scale":2,"offset":1}]}`)}
	require.NoError(t, def.indexPointOutput())
	entry := streamexec.ProgramEntry{ID: "preview", Kind: "source-event", SourceID: "9181", ResourceRefs: []string{"ads:a"}}
	m := streamexec.ProgramManifest{Entries: []streamexec.ProgramEntry{entry}, Sources: []streamexec.ProgramSource{{ID: "9181", Resources: entry.ResourceRefs}}}
	poll := json.RawMessage(`"poll"`)
	for _, subject := range []context.Context{programV2ServiceContext("uns.stream.execute"), programV2ServiceContext("uns.source.manage")} {
		_, err = svc.previewTags(subject, def, m, entry, poll, true)
		require.ErrorIs(t, err, ErrForbidden)
	}
	for _, method := range []string{`"poll"`, `"subscribe"`} {
		view, err := svc.previewTags(ctx, def, m, entry, json.RawMessage(method), true)
		require.NoError(t, err)
		require.Equal(t, false, view["sideEffects"])
		data, err := json.Marshal(view["result"])
		require.NoError(t, err)
		require.Contains(t, string(data), `"raw":21`)
		require.Contains(t, string(data), `"value":43`)
	}
	def.ProgramSources[0].ConfigRevision++
	_, err = svc.previewTags(ctx, def, m, entry, poll, true)
	require.ErrorIs(t, err, repo.ErrConflict)
	entry.ResourceRefs = make([]string, 65)
	_, err = svc.previewTags(ctx, def, m, entry, poll, true)
	require.Error(t, err)
	require.Equal(t, []string{"poll", "subscribe"}, rt.calls)
}

func TestADSDeclaredWritebackPublishesWithoutDiscovery(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := programV2ServiceContext("uns.stream.manage", "uns.stream.execute", "uns.source", "uns.read", "uns.write")
	r := repo.NewSourceStreamRepo(store)
	definition := SourceDefinition{Name: "ADS targets", Protocol: ADS, Endpoint: "tcp://127.0.0.1:48898", RuntimeLocation: "local", Industrial: json.RawMessage(`{"sourceNetId":"1.2.3.4.1.1","targetNetId":"5.6.7.8.1.1","sourcePort":32905,"targetPort":801,"writePoints":[{"id":"set","address":"symbol:.DB3[1]","dataType":"DINT","count":4}]}`)}
	require.True(t, definition.Supports(Subscribe))
	for _, ref := range []string{"ads:set", "ads:write:other", "ads:symbol:.DB3[1]"} {
		_, err := programAcquiredSource(definition, []string{ref}, nil)
		require.Error(t, err)
	}
	require.NoError(t, definition.Validate())
	raw, err := json.Marshal(definition)
	require.NoError(t, err)
	source, err := r.CreateSource(ctx, repo.Source{ID: 9401, Name: definition.Name, Protocol: string(ADS), Document: string(raw)})
	require.NoError(t, err)
	require.Equal(t, "[]", source.Resources, "the Source has never refreshed Data inputs")
	require.NoError(t, r.ObserveSource(ctx, source.ID, source.Revision, "healthy", "", nil))

	stub := &writebackStubRuntime{}
	svc := New(stub, programV2RealExecutor{}, "")
	t.Cleanup(svc.Close)
	streamDef := programV2Definition(`module.exports = api => {
  const source = api.sources.use({ id: "9401", resources: ["ads:write:set"] });
  api.stream.onRequest({ id: "writeback" }, async ctx => source.write("ads:write:set", { value: ctx.input.value }));
};`)
	streamDef.Name = "ADS Writeback"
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
	require.Equal(t, []string{"ads:write:set"}, snapshots[0].Resources)
	require.Empty(t, snapshots[0].DeclaredResources)

	runID := "ads-wb-run-1"
	require.NoError(t, store.UnsDB().Create(&repo.StreamRun{
		ID: runID, StreamID: streamRow.ID, VersionID: versionID, EntryID: "writeback",
		Model: "program", Status: "processing", Summary: "{}", CreatedAt: time.Now().UnixMilli(),
	}).Error)
	host, err := svc.ProgramV2Host(ctx, manifest, snapshots, runID, "writeback", nil, false, nil, nil)
	require.NoError(t, err)
	_, err = host(ctx, streamexec.ProgramCall{ID: 2, Kind: "source.write", SourceID: "9401", ResourceRef: "ads:write:set", Input: json.RawMessage(`{"value":12,"address":"symbol:.other"}`)})
	require.Error(t, err)
	require.Empty(t, stub.invokes)
	resp, err := host(ctx, streamexec.ProgramCall{
		ID: 1, Kind: "source.write", SourceID: "9401",
		ResourceRef: "ads:write:set", Input: json.RawMessage(`{"value":4321}`),
	})
	require.NoError(t, err)
	require.Contains(t, string(resp), `"operation-accepted"`)
	require.Len(t, stub.invokes, 1)
	payload := stub.invokes[0].input.(map[string]any)
	require.Equal(t, "write", payload["operation"])
	require.Equal(t, json.RawMessage("4321"), payload["value"])
}
