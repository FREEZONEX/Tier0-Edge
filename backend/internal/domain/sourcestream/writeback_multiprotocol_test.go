package sourcestream

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"testing"
	"time"

	"backend/internal/domain/audit"
	"backend/internal/repo"
	"backend/internal/streamexec"
	"backend/internal/testkit"
	"github.com/stretchr/testify/require"
)

type writebackStubRuntime struct {
	invokes []struct {
		sourceID int64
		def      RuntimeSource
		ref      string
		input    any
	}
	result any
	err    error
}

func (r *writebackStubRuntime) Probe(context.Context, int64, RuntimeSource, Credential) error {
	return nil
}

func (r *writebackStubRuntime) Discover(context.Context, int64, RuntimeSource, Credential, string) ([]NativeResource, error) {
	return nil, nil
}

func (r *writebackStubRuntime) Invoke(_ context.Context, sourceID int64, def RuntimeSource, _ Credential, ref string, input any) (any, error) {
	r.invokes = append(r.invokes, struct {
		sourceID int64
		def      RuntimeSource
		ref      string
		input    any
	}{sourceID: sourceID, def: def, ref: ref, input: input})
	if r.err != nil {
		return nil, r.err
	}
	if r.result != nil {
		return r.result, nil
	}
	return map[string]any{"receipt": "operation-accepted", "statusCode": "Good"}, nil
}

func TestFieldbusProtocolsNativeActionsAndOperations(t *testing.T) {
	s7 := SourceDefinition{
		Name: "S7 PLC", Protocol: S7, Endpoint: "s7://192.168.1.10:102", RuntimeLocation: "local",
		S7: &S7Options{
			Rack: 0, Slot: 1, PollIntervalMs: 1000,
			Points: []S7Point{
				{ID: "setpoint", Area: "db", DBNumber: 1, Start: 0, Size: 4, DataType: "float32", Writable: true},
				{ID: "temp", Area: "db", DBNumber: 1, Start: 4, Size: 4, DataType: "float32", Writable: false},
			},
		},
	}
	require.NoError(t, s7.Validate())
	s7Writable := s7.S7.Points[0].NativeResource()
	s7ReadOnly := s7.S7.Points[1].NativeResource()
	require.Equal(t, []string{"source.read", "source.write"}, programV2NativeActions(s7, &s7Writable))
	require.Equal(t, []string{"source.read"}, programV2NativeActions(s7, &s7ReadOnly))
	op, err := programV2Operation(s7, &s7Writable, streamexec.ProgramCall{Kind: "source.write", ResourceRef: "s7:setpoint", Input: json.RawMessage(`{"value":42.5}`)})
	require.NoError(t, err)
	require.Equal(t, "write", op.(map[string]any)["operation"])
	_, err = programV2Operation(s7, &s7ReadOnly, streamexec.ProgramCall{Kind: "source.write", ResourceRef: "s7:temp", Input: json.RawMessage(`{"value":42.5}`)})
	require.ErrorIs(t, err, streamexec.ErrSourceDenied)

	knx := SourceDefinition{
		Name: "KNX GW", Protocol: KNXnet, Endpoint: "knxnet-ip://192.168.1.20:3671", RuntimeLocation: "local",
		KNX: &KNXOptions{
			PollIntervalMs: 1000,
			Points: []KNXPoint{
				{ID: "lamp", GroupAddress: "1/2/3", DPT: "1.001", Writable: true},
				{ID: "lux", GroupAddress: "1/2/4", DPT: "9.001", Writable: false},
			},
		},
	}
	require.NoError(t, knx.Validate())
	knxWritable := knx.KNX.Points[0].NativeResource()
	knxReadOnly := knx.KNX.Points[1].NativeResource()
	require.Equal(t, []string{"source.read", "source.write"}, programV2NativeActions(knx, &knxWritable))
	require.Equal(t, []string{"source.read"}, programV2NativeActions(knx, &knxReadOnly))
	_, err = programV2Operation(knx, &knxWritable, streamexec.ProgramCall{Kind: "source.write", ResourceRef: "knx:lamp", Input: json.RawMessage(`{"value":true}`)})
	require.NoError(t, err)
	_, err = programV2Operation(knx, &knxReadOnly, streamexec.ProgramCall{Kind: "source.write", ResourceRef: "knx:lux", Input: json.RawMessage(`{"value":100}`)})
	require.ErrorIs(t, err, streamexec.ErrSourceDenied)

	bacnet := SourceDefinition{
		Name: "BACnet HVAC", Protocol: BACnet, Endpoint: "bacnet-ip://192.168.1.30:47808", RuntimeLocation: "local",
		BACnet: &BACnetOptions{
			DeviceInstance: 1001, PollIntervalMs: 1000,
			Points: []BACnetPoint{
				{ID: "damper", ObjectType: 1, Instance: 1, Property: 85, Writable: true},
				{ID: "sensor", ObjectType: 0, Instance: 1, Property: 85, Writable: false},
			},
		},
	}
	require.NoError(t, bacnet.Validate())
	bacWritable := bacnet.BACnet.Points[0].NativeResource()
	bacReadOnly := bacnet.BACnet.Points[1].NativeResource()
	require.Equal(t, []string{"source.read", "source.write"}, programV2NativeActions(bacnet, &bacWritable))
	require.Equal(t, []string{"source.read"}, programV2NativeActions(bacnet, &bacReadOnly))
	_, err = programV2Operation(bacnet, &bacWritable, streamexec.ProgramCall{Kind: "source.write", ResourceRef: "bacnet:damper", Input: json.RawMessage(`{"value":65.0}`)})
	require.NoError(t, err)
	_, err = programV2Operation(bacnet, &bacReadOnly, streamexec.ProgramCall{Kind: "source.write", ResourceRef: "bacnet:sensor", Input: json.RawMessage(`{"value":20.0}`)})
	require.ErrorIs(t, err, streamexec.ErrSourceDenied)
}

func TestBrowseableOPCUAAndConnectionOnlyMQTTWritebackAndAudit(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := programV2ServiceContext("uns.stream.manage", "uns.stream.execute", "uns.source", "uns.read", "uns.write")
	r := repo.NewSourceStreamRepo(store)

	// 1. Browseable OPC UA Client Source (empty nodeIds, empty discovered resources)
	opcDef := SourceDefinition{
		Name: "Browseable OPC UA", Protocol: OPCUA, Role: ClientRole, Endpoint: "opc.tcp://127.0.0.1:4840", RuntimeLocation: "local",
		OPCUA: &OPCUAOptions{SecurityMode: "None", SecurityPolicy: "None", SamplingIntervalMs: 1000, NodeIDs: []string{}},
	}
	opcRaw, err := json.Marshal(opcDef)
	require.NoError(t, err)
	opcSource, err := r.CreateSource(ctx, repo.Source{ID: 9101, Name: opcDef.Name, Protocol: string(OPCUA), Document: string(opcRaw)})
	require.NoError(t, err)
	require.NoError(t, r.ObserveSource(ctx, opcSource.ID, opcSource.Revision, "healthy", "", nil))

	stub := &writebackStubRuntime{}
	svc := New(stub, programV2RealExecutor{}, "")
	t.Cleanup(svc.Close)

	streamDef := programV2Definition(`module.exports = api => {
  const source = api.sources.use({ id: "9101", resources: ["opcua:ns=2;s=Tank.ValveOpen"] });
  api.stream.onRequest({ id: "writeback" }, async ctx => {
    return await source.write("opcua:ns=2;s=Tank.ValveOpen", { value: ctx.input.value });
  });
};`)
	streamDef.Name = "OPC UA Valve Writeback"
	rawDoc := programV2Raw(t, streamDef)
	saved, err := svc.saveProgramV2(ctx, 0, 0, streamDef, rawDoc)
	require.NoError(t, err)
	streamRow, err := r.Stream(ctx, saved["id"].(int64))
	require.NoError(t, err)
	deployed, err := svc.deployProgramV2(ctx, streamRow, streamRow.Revision, 0, streamDef, rawDoc)
	require.NoError(t, err)
	versionID := deployed["activeVersion"].(int64)
	version, err := r.Version(ctx, streamRow.ID, versionID)
	require.NoError(t, err)
	manifest, err := version.ProgramV2Manifest()
	require.NoError(t, err)
	snapshots, err := version.Sources()
	require.NoError(t, err)
	require.Equal(t, []string{"opcua:ns=2;s=Tank.ValveOpen"}, snapshots[0].DeclaredResources)

	runID := "wb-run-opcua-1"
	require.NoError(t, store.UnsDB().Create(&repo.StreamRun{
		ID: runID, StreamID: streamRow.ID, VersionID: versionID, EntryID: "writeback",
		Model: "program", Status: "processing", Summary: "{}", CreatedAt: time.Now().UnixMilli(),
	}).Error)
	host, err := svc.ProgramV2Host(ctx, manifest, snapshots, runID, "writeback", nil, false, nil, nil)
	require.NoError(t, err)

	// Allowed write to declared node injects scoped NodeIDs into RuntimeSource
	resp, err := host(ctx, streamexec.ProgramCall{
		ID: 1, Kind: "source.write", SourceID: "9101",
		ResourceRef: "opcua:ns=2;s=Tank.ValveOpen", Input: json.RawMessage(`{"value":true}`),
	})
	require.NoError(t, err)
	require.Contains(t, string(resp), `"operation-accepted"`)
	require.Len(t, stub.invokes, 1)
	require.Equal(t, []string{"ns=2;s=Tank.ValveOpen"}, stub.invokes[0].def.OPCUA.NodeIDs)

	// Undeclared node is still strictly denied
	_, err = host(ctx, streamexec.ProgramCall{
		ID: 2, Kind: "source.write", SourceID: "9101",
		ResourceRef: "opcua:ns=2;s=Tank.Other", Input: json.RawMessage(`{"value":false}`),
	})
	require.ErrorIs(t, err, streamexec.ErrSourceDenied)

	// Verify structured writeback audit event was enqueued and persists cleanly to audit_log
	var outboxEvents []repo.OutboxEvent
	require.NoError(t, store.CommonDB().Where("event_type = ?", audit.OutboxEventType).Find(&outboxEvents).Error)
	require.Len(t, outboxEvents, 1)
	require.Contains(t, string(outboxEvents[0].Payload), `streamDeviceWriteback`)
	require.NoError(t, audit.New(ctx).Consume(ctx, outboxEvents[0]))
	var streamAuditLogs []repo.AuditLog
	require.NoError(t, store.CommonDB().Where("res_type = ? AND detail LIKE ?", audit.ResTypeUNS, "%streamDeviceWriteback%").Find(&streamAuditLogs).Error)
	require.Len(t, streamAuditLogs, 1)
	require.Contains(t, streamAuditLogs[0].DetailJSON, `"opcua:ns=2;s=Tank.ValveOpen"`)
	require.Contains(t, streamAuditLogs[0].DetailJSON, `"protocol":"opcua"`)

	// 2. Connection-only MQTT Source publish writeback
	mqttDef := mqttSource()
	mqttDef.Name = "Connection-only MQTT"
	mqttDef.MQTT.TopicFilters, mqttDef.MQTT.Subscriptions = nil, nil
	mqttRaw, err := json.Marshal(mqttDef)
	require.NoError(t, err)
	mqttSource, err := r.CreateSource(ctx, repo.Source{ID: 9102, Name: mqttDef.Name, Protocol: string(MQTT), Document: string(mqttRaw)})
	require.NoError(t, err)
	require.NoError(t, r.ObserveSource(ctx, mqttSource.ID, mqttSource.Revision, "healthy", "", nil))

	mqttStream := programV2Definition(`module.exports = api => {
  const source = api.sources.use({ id: "9102", resources: ["mqtt:factory/line1/cmd"] });
  api.stream.onRequest({ id: "publishCmd" }, async ctx => {
    return await source.publish("mqtt:factory/line1/cmd", ctx.input.payload);
  });
};`)
	mqttStream.Name = "MQTT Command Writeback"
	_, _, err = svc.compileProgramV2(ctx, mqttStream, true)
	require.NoError(t, err)

	// Wildcard publish topic must still be rejected
	mqttWildcard := programV2Definition(`module.exports = api => {
  const source = api.sources.use({ id: "9102", resources: ["mqtt:factory/+/cmd"] });
  api.stream.onRequest({ id: "publishCmd" }, async ctx => {
    return await source.publish("mqtt:factory/+/cmd", {});
  });
};`)
	_, _, err = svc.compileProgramV2(ctx, mqttWildcard, false)
	require.ErrorContains(t, err, "missingOrUnsupported")
}

func TestConnectionOnlyFieldbusStreamOwnedTagTableAndWriteback(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := programV2ServiceContext("uns.stream.manage", "uns.stream.execute", "uns.source", "uns.read", "uns.write")
	r := repo.NewSourceStreamRepo(store)

	// Connection-only S7 Source (no points declared on Source!)
	s7Def := SourceDefinition{
		Name: "Connection-only S7", Protocol: S7, Endpoint: "s7://192.168.1.10:102", RuntimeLocation: "local",
		S7: &S7Options{Rack: 0, Slot: 1},
	}
	require.NoError(t, s7Def.Validate())
	s7Raw, err := json.Marshal(s7Def)
	require.NoError(t, err)
	s7Src, err := r.CreateSource(ctx, repo.Source{ID: 9201, Name: s7Def.Name, Protocol: string(S7), Document: string(s7Raw)})
	require.NoError(t, err)
	require.NoError(t, r.ObserveSource(ctx, s7Src.ID, s7Src.Revision, "healthy", "", nil))

	stub := &writebackStubRuntime{}
	svc := New(stub, programV2RealExecutor{}, "")
	t.Cleanup(svc.Close)

	// 1. Tag Table collection Stream declares S7 points in sources[0].acquisition.points
	collectDef := programV2Definition(`module.exports = api => {
  const source = api.sources.use("tags");
  api.stream.onMessage({ id: "collect", source, resourceRefs: ["s7:temp", "s7:setpoint"] }, async ctx => {
    return ctx.input;
  });
};`)
	collectDef.Name = "S7 Stream Tag Table"
	collectDef.ProgramSources = []ProgramSourceBinding{{
		Alias:          "tags",
		SourceID:       "9201",
		ConfigRevision: s7Src.ConfigRevision,
		Resources:      []string{"s7:temp", "s7:setpoint"},
		Acquisition: map[string]json.RawMessage{
			"pollIntervalMs": json.RawMessage(`1500`),
			"points": json.RawMessage(`[
				{"id":"temp","area":"db","dbNumber":1,"start":0,"size":4,"dataType":"float32","unit":"°C"},
				{"id":"setpoint","area":"db","dbNumber":1,"start":4,"size":4,"dataType":"float32","writable":true,"unit":"°C"}
			]`),
		},
	}}
	collectRaw := programV2Raw(t, collectDef)
	savedCollect, err := svc.saveProgramV2(ctx, 0, 0, collectDef, collectRaw)
	require.NoError(t, err)
	require.NotZero(t, savedCollect["id"])

	// Verify programWatchSource constructs an effective S7 runtime source with stream-declared points
	manifest, snapshots, err := svc.compileProgramV2(ctx, collectDef, false)
	require.NoError(t, err)
	require.Equal(t, []string{"s7:temp", "s7:setpoint"}, snapshots[0].DeclaredResources)
	plan := ExecutionPlan{
		ExecutionRef: ExecutionRef{SourceID: 9201, SourceRevision: s7Src.ConfigRevision},
		Definition:   collectDef, Manifest: &manifest, Entry: &manifest.Entries[0],
	}
	effectiveWatch, err := plan.programWatchSource(s7Def)
	require.NoError(t, err)
	require.Equal(t, 1500, effectiveWatch.S7.PollIntervalMs)
	require.Len(t, effectiveWatch.S7.Points, 2)
	require.Empty(t, s7Def.S7.Points, "Source definition remains connection-only")

	// 2. Writeback Stream on connection-only S7 Source declares writable point in acquisition.points
	wbDef := programV2Definition(`module.exports = api => {
  const device = api.sources.use("device");
  api.stream.onRequest({ id: "writeback" }, async ctx => {
    return await device.write("s7:setpoint", { value: ctx.input.value });
  });
};`)
	wbDef.Name = "S7 Stream Writeback"
	wbDef.ProgramSources = []ProgramSourceBinding{{
		Alias:          "device",
		SourceID:       "9201",
		ConfigRevision: s7Src.ConfigRevision,
		Resources:      []string{"s7:setpoint"},
		Acquisition: map[string]json.RawMessage{
			"points": json.RawMessage(`[{"id":"setpoint","area":"db","dbNumber":1,"start":4,"size":4,"dataType":"float32","writable":true}]`),
		},
	}}
	wbRaw := programV2Raw(t, wbDef)
	savedWB, err := svc.saveProgramV2(ctx, 0, 0, wbDef, wbRaw)
	require.NoError(t, err)
	wbStreamRow, err := r.Stream(ctx, savedWB["id"].(int64))
	require.NoError(t, err)
	deployedWB, err := svc.deployProgramV2(ctx, wbStreamRow, wbStreamRow.Revision, 0, wbDef, wbRaw)
	require.NoError(t, err)
	wbVersionID := deployedWB["activeVersion"].(int64)
	wbVersion, err := r.Version(ctx, wbStreamRow.ID, wbVersionID)
	require.NoError(t, err)
	wbManifest, err := wbVersion.ProgramV2Manifest()
	require.NoError(t, err)
	wbSnapshots, err := wbVersion.Sources()
	require.NoError(t, err)
	runID := "s7-stream-wb-1"
	require.NoError(t, store.UnsDB().Create(&repo.StreamRun{
		ID: runID, StreamID: wbStreamRow.ID, VersionID: wbVersionID, EntryID: "writeback",
		Model: "program", Status: "processing", Summary: "{}", CreatedAt: time.Now().UnixMilli(),
	}).Error)
	host, err := svc.ProgramV2Host(ctx, wbManifest, wbSnapshots, runID, "writeback", nil, false, nil, nil)
	require.NoError(t, err)
	resp, err := host(ctx, streamexec.ProgramCall{
		ID: 1, Kind: "source.write", SourceID: "9201",
		ResourceRef: "s7:setpoint", Input: json.RawMessage(`{"value":55.5}`),
	})
	require.NoError(t, err)
	require.Contains(t, string(resp), `"operation-accepted"`)
	require.Len(t, stub.invokes, 1)
	require.Len(t, stub.invokes[0].def.S7.Points, 1)
	require.Equal(t, "setpoint", stub.invokes[0].def.S7.Points[0].ID)

	// 3. Connection-only Modbus TCP Source with Stream-declared ranges
	mbDef := SourceDefinition{
		Name: "Connection-only Modbus", Protocol: ModbusTCP, Endpoint: "tcp://192.168.1.11:502", RuntimeLocation: "local",
		Modbus: &ModbusOptions{UnitID: 1},
	}
	require.NoError(t, mbDef.Validate())
	effectiveMB, err := programAcquiredSource(mbDef, []string{"modbus:pressure"}, map[string]json.RawMessage{
		"pollIntervalMs": json.RawMessage(`2000`),
		"ranges":         json.RawMessage(`[{"id":"pressure","table":"holding-register","address":10,"quantity":2,"writable":true}]`),
	})
	require.NoError(t, err)
	require.Len(t, effectiveMB.Modbus.Ranges, 1)
	require.Equal(t, 2000, effectiveMB.Modbus.PollIntervalMs)
	mbRes := programAcquiredNativeResources(mbDef, effectiveMB)
	require.Len(t, mbRes, 1)
	require.Equal(t, "modbus:pressure", mbRes[0].ID)
}

func TestLocalBrokerStreamPublish(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := programV2ServiceContext("uns.stream.manage", "uns.stream.execute", "uns.source", "uns.read", "uns.write")
	r := repo.NewSourceStreamRepo(store)
	stub := &writebackStubRuntime{result: map[string]any{"receipt": "broker-accepted"}}
	svc := New(stub, programV2RealExecutor{}, "")
	t.Cleanup(svc.Close)
	const endpoint = "mqtt://127.0.0.1:1883"
	require.NoError(t, svc.ConfigureLocalBroker(ctx, endpoint))
	sources, _, err := r.ListSources(ctx, repo.SourceFilter{Search: "Local Broker"})
	require.NoError(t, err)
	require.Len(t, sources, 1)
	src := sources[0]
	id := strconv.FormatInt(src.ID, 10)
	const topic = "factory/line1/temp"
	const ref = "mqtt:" + topic
	// Older catalogs expose observed business topics as receive-only.
	catalog := `[{"id":"mqtt:factory/line1/temp","name":"temp","models":["publish"]}]`
	require.NoError(t, r.ObserveSource(ctx, src.ID, src.Revision, "healthy", "", &catalog))
	program := func(target string) StreamDefinition {
		return programV2Definition(fmt.Sprintf(`module.exports = api => {
			const broker = api.sources.use({id:%q, resources:[%q]});
			api.stream.onRequest({id:"publish"}, async ctx => broker.publish(%q, ctx.input));
		};`, id, target, target))
	}
	for _, target := range []string{"mqtt:factory/#", "mqtt:factory/+", "mqtt:$SYS/status", "mqtt:fleet/v1/command"} {
		_, _, err := svc.compileProgramV2(ctx, program(target), false)
		require.ErrorContains(t, err, "missingOrUnsupported")
	}
	def := program(ref)
	manifest, snapshots, err := svc.compileProgramV2(ctx, def, true)
	require.NoError(t, err)
	require.Equal(t, []string{ref}, snapshots[0].DeclaredResources)
	call := streamexec.ProgramCall{ID: 1, Kind: "source.publish", SourceID: id, ResourceRef: ref, Input: json.RawMessage(`{"temp":23.5}`)}
	preview, err := svc.ProgramV2Host(ctx, manifest, snapshots, "", "publish", nil, true, nil, nil)
	require.NoError(t, err)
	result, err := preview(ctx, call)
	require.NoError(t, err)
	require.Contains(t, string(result), `"dispatched":false`)
	require.Empty(t, stub.invokes)

	raw := programV2Raw(t, def)
	saved, err := svc.saveProgramV2(ctx, 0, 0, def, raw)
	require.NoError(t, err)
	stream, err := r.Stream(ctx, saved["id"].(int64))
	require.NoError(t, err)
	active, err := svc.deployProgramV2(ctx, stream, stream.Revision, 0, def, raw)
	require.NoError(t, err)
	version, err := r.Version(ctx, stream.ID, active["activeVersion"].(int64))
	require.NoError(t, err)
	manifest, err = version.ProgramV2Manifest()
	require.NoError(t, err)
	snapshots, err = version.Sources()
	require.NoError(t, err)
	// A later browse may remove the topic from the observed catalog.
	catalog = "[]"
	require.NoError(t, r.ObserveSource(ctx, src.ID, src.Revision, "healthy", "", &catalog))
	const run = "local-broker-publish"
	require.NoError(t, store.UnsDB().Create(&repo.StreamRun{ID: run, StreamID: stream.ID, VersionID: active["activeVersion"].(int64), EntryID: "publish", Model: "program", Status: "processing", Summary: "{}", CreatedAt: time.Now().UnixMilli()}).Error)
	host, err := svc.ProgramV2Host(ctx, manifest, snapshots, run, "publish", nil, false, nil, nil)
	require.NoError(t, err)
	result, err = host(ctx, call)
	require.NoError(t, err)
	require.Contains(t, string(result), "broker-accepted")
	require.Len(t, stub.invokes, 1)
	require.True(t, stub.invokes[0].def.LocalBroker)
	require.Equal(t, endpoint, stub.invokes[0].def.Endpoint)
	require.Equal(t, topic, stub.invokes[0].def.LocalBrokerPublishTopic)
	require.Equal(t, map[string]any{"temp": 23.5}, stub.invokes[0].input)
	for _, invalid := range []struct{ kind, ref string }{{"source.publish", "mqtt:factory/other"}, {"source.invoke", ref}} {
		call.ID++
		call.Kind, call.ResourceRef = invalid.kind, invalid.ref
		_, err := host(ctx, call)
		require.ErrorIs(t, err, streamexec.ErrSourceDenied)
	}
	require.Len(t, stub.invokes, 1)
}
