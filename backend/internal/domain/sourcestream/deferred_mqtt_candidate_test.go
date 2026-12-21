package sourcestream

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"backend/internal/repo"
	"backend/internal/streamexec"
	"github.com/stretchr/testify/require"
)

func TestDeferredMQTTBatchCandidate(t *testing.T) {
	const collection = "10000000-0000-4000-8000-000000000001"
	code := `module.exports=api=>{const source=api.sources.use('points');const mqtt=api.sources.use('mqttout');const target=api.uns.use({collectionId:'10000000-0000-4000-8000-000000000001',access:'write'});api.stream.onMessage({id:'collect',source},async ctx=>{const p=ctx.input;await target.write({recordId:p.recordId,sample:p.sample});await mqtt.publish('mqtt:factory/out',{value:p.sample});});};`
	def := StreamDefinition{Name: "collector", Model: ProgramAccess, Script: ScriptDefinition{Code: code, TimeoutMs: 1000}, ProgramSources: []ProgramSourceBinding{
		{Alias: "points", SourceID: "1", ConfigRevision: 1, Resources: []string{"opcua:point"}},
		{Alias: "mqttout", SourceID: "2", ConfigRevision: 1, Resources: []string{"mqtt:factory/out"}},
	}}
	document, err := json.Marshal(def)
	require.NoError(t, err)
	manifest := streamexec.ProgramManifest{Sources: []streamexec.ProgramSource{{ID: "1", Resources: []string{"opcua:point"}}, {ID: "2", Resources: []string{"mqtt:factory/out"}}}, Topics: []streamexec.ProgramTopic{{CollectionID: collection, Access: "write"}}, Entries: []streamexec.ProgramEntry{{ID: "collect", Kind: "source-event", SourceID: "1", ResourceRefs: []string{"opcua:point"}}}}
	manifestJSON, err := json.Marshal(manifest)
	require.NoError(t, err)
	snapshots, err := json.Marshal([]repo.StreamSourceSnapshot{{Alias: "1", SourceID: 1, ConfigRevision: 1, Resources: []string{"opcua:point"}}, {Alias: "2", SourceID: 2, ConfigRevision: 1, Resources: []string{"mqtt:factory/out"}}})
	require.NoError(t, err)
	mqttDef := connectionSource(mqttSource())
	mqttDef.MQTT.AsyncPublish = true
	mqttJSON, err := json.Marshal(mqttDef)
	require.NoError(t, err)
	resources, err := json.Marshal([]NativeResource{{ID: "mqtt:factory/out", Models: []AccessModel{Subscribe}}})
	require.NoError(t, err)
	sources := []repo.Source{{ID: 1, Protocol: "opcua", ConfigRevision: 1}, {ID: 2, Protocol: "mqtt", ConfigRevision: 1, Document: string(mqttJSON), Resources: string(resources)}}
	version := repo.StreamVersion{ProgramManifest: string(manifestJSON), SourceManifest: string(snapshots), Document: string(document)}
	var description deferredProgramDescription
	require.Equal(t, map[string]streamexec.ProgramSource{"mqttout": manifest.Sources[1]}, deferredMQTTBatchCandidateWithDefinition(version, 1, sources, &description))
	require.Equal(t, def.Script.Code, description.code)
	require.Equal(t, def.sourceAliases(), description.aliases)
	parsed := def
	require.Equal(t, map[string]streamexec.ProgramSource{"mqttout": manifest.Sources[1]}, deferredMQTTBatchCandidate(version, 1, sources))
	require.Equal(t, map[string]streamexec.ProgramSource{"mqttout": manifest.Sources[1]}, deferredMQTTBatchCandidateUsingDefinition(version, 1, sources, &parsed, nil))
	declaredSource := sources[1]
	mqttDef.MQTT.PublishTopics = []string{"factory/out"}
	mqttJSON, err = json.Marshal(mqttDef)
	require.NoError(t, err)
	declaredSource.Document, declaredSource.Resources = string(mqttJSON), `[]`
	declaredSnapshots := []repo.StreamSourceSnapshot{{Alias: "1", SourceID: 1, ConfigRevision: 1, Resources: []string{"opcua:point"}}, {Alias: "2", SourceID: 2, ConfigRevision: 1, Resources: []string{"mqtt:factory/out"}, DeclaredResources: []string{"mqtt:factory/out"}}}
	declaredJSON, err := json.Marshal(declaredSnapshots)
	require.NoError(t, err)
	declaredVersion := version
	declaredVersion.SourceManifest = string(declaredJSON)
	require.Len(t, deferredMQTTBatchCandidate(declaredVersion, 1, []repo.Source{sources[0], declaredSource}), 1, "a frozen, explicitly configured publish topic does not require discovery")
	require.Nil(t, deferredMQTTResolveResource(declaredSource, mqttDef, nil, "mqtt:factory/out", nil), "an unfrozen topic cannot be synthesized")
	require.Nil(t, deferredMQTTResolveResource(declaredSource, mqttDef, nil, "mqtt:other", []string{"mqtt:other"}), "a topic outside the configured list cannot be synthesized")
	require.Nil(t, deferredMQTTResolveResource(declaredSource, mqttDef, []NativeResource{{ID: "mqtt:factory/out", Models: []AccessModel{Publish}}}, "mqtt:factory/out", []string{"mqtt:factory/out"}), "an observed non-publishable resource cannot be bypassed")
	changed := sources[1]
	changed.ConfigRevision++
	largeVersion := version
	largeVersion.Document += strings.Repeat(" ", 64<<10)
	require.Len(t, deferredMQTTBatchCandidate(largeVersion, 1, sources), 1)
	require.Nil(t, deferredMQTTBatchCandidate(largeVersion, 1, []repo.Source{sources[0], changed}), "a cache hit must recheck current source revisions")
	require.Nil(t, deferredMQTTBatchCandidate(version, 1, []repo.Source{sources[0], changed}))
	require.Nil(t, deferredMQTTBatchCandidateUsingDefinition(version, 1, []repo.Source{sources[0], changed}, &parsed, nil))
	def.Script.Code = strings.Replace(code, "await mqtt.publish(", "const receipt=await mqtt.publish(", 1)
	document, err = json.Marshal(def)
	require.NoError(t, err)
	version.Document = string(document)
	require.Nil(t, deferredMQTTBatchCandidate(version, 1, sources))
}

func TestDeferredProgramDescriptionCacheIsolation(t *testing.T) {
	refs := make([]string, 3000)
	for i := range refs {
		refs[i] = fmt.Sprintf("opcua:ns=2;s=plant.long.point.%05d", i)
	}
	def := StreamDefinition{Name: "collector", Model: ProgramAccess, Script: ScriptDefinition{Code: "module.exports = () => {};", TimeoutMs: 1000}, ProgramSources: []ProgramSourceBinding{
		{Alias: "points", SourceID: "1", ConfigRevision: 1, Resources: refs},
		{Alias: "mqttout", SourceID: "2", ConfigRevision: 1, Resources: []string{"mqtt:factory/out"}},
	}}
	raw, err := json.Marshal(def)
	require.NoError(t, err)
	require.Greater(t, len(raw), 64<<10)
	first, ok := cachedDeferredProgramDescription(string(raw))
	require.True(t, ok)
	mutated := first.aliases["points"]
	mutated.Resources[0] = "opcua:changed"
	first.aliases["points"] = mutated
	first.aliases["mqttout"] = streamexec.ProgramSource{ID: "other"}
	second, ok := cachedDeferredProgramDescription(string(raw))
	require.True(t, ok)
	require.Equal(t, refs[0], second.aliases["points"].Resources[0])
	require.Equal(t, "2", second.aliases["mqttout"].ID)
	def.Script.Code = "module.exports = () => 1;"
	changed, err := json.Marshal(def)
	require.NoError(t, err)
	third, ok := cachedDeferredProgramDescription(string(changed))
	require.True(t, ok)
	require.Equal(t, def.Script.Code, third.code)
}

func TestDeferredMQTTFrozenCandidate(t *testing.T) {
	def := connectionSource(mqttSource())
	def.MQTT.AsyncPublish = true
	document, err := json.Marshal(def)
	require.NoError(t, err)
	resources, err := json.Marshal([]NativeResource{{ID: "mqtt:factory/out", Models: []AccessModel{Subscribe}}})
	require.NoError(t, err)
	source := repo.Source{ID: 1, Protocol: string(MQTT), ConfigRevision: 2, Document: string(document), Resources: string(resources)}
	declared := streamexec.ProgramSource{ID: "1", Alias: "out", Resources: []string{"mqtt:factory/out"}}
	frozen := repo.StreamSourceSnapshot{Alias: declared.Key(), SourceID: 1, ConfigRevision: 2, Resources: declared.Resources}
	manifest, err := json.Marshal(streamexec.ProgramManifest{Sources: []streamexec.ProgramSource{declared}, Topics: []streamexec.ProgramTopic{}, Entries: []streamexec.ProgramEntry{{ID: "request", Kind: "request"}}})
	require.NoError(t, err)
	snapshots, err := json.Marshal([]repo.StreamSourceSnapshot{frozen})
	require.NoError(t, err)
	version := repo.StreamVersion{ProgramManifest: string(manifest), SourceManifest: string(snapshots)}
	require.NoError(t, version.ValidateProgramExecutionSource(source))
	var parsed SourceDefinition
	require.NoError(t, json.Unmarshal([]byte(source.Document), &parsed))
	var discovered []NativeResource
	require.NoError(t, source.DecodeProgramResources(&discovered))
	require.Len(t, discovered, 1)
	require.True(t, deferredMQTTSourceCandidate(source, parsed, discovered[0]))
	require.True(t, deferredMQTTFrozenCandidate(version, source, frozen, declared))
	for name, change := range map[string]func(*repo.Source, *repo.StreamSourceSnapshot, *streamexec.ProgramSource){
		"changed revision": func(s *repo.Source, _ *repo.StreamSourceSnapshot, _ *streamexec.ProgramSource) { s.ConfigRevision++ },
		"changed source":   func(s *repo.Source, _ *repo.StreamSourceSnapshot, _ *streamexec.ProgramSource) { s.ID++ },
		"changed alias":    func(_ *repo.Source, f *repo.StreamSourceSnapshot, _ *streamexec.ProgramSource) { f.Alias = "1:other" },
		"undeclared resource": func(_ *repo.Source, _ *repo.StreamSourceSnapshot, d *streamexec.ProgramSource) {
			d.Resources = []string{"mqtt:other"}
		},
		"resource removed":   func(s *repo.Source, _ *repo.StreamSourceSnapshot, _ *streamexec.ProgramSource) { s.Resources = `[]` },
		"invalid definition": func(s *repo.Source, _ *repo.StreamSourceSnapshot, _ *streamexec.ProgramSource) { s.Document = `{}` },
	} {
		t.Run(name, func(t *testing.T) {
			s, f, d := source, frozen, declared
			change(&s, &f, &d)
			require.False(t, deferredMQTTFrozenCandidate(version, s, f, d))
		})
	}
}

func TestDeferredMQTTSourceCandidate(t *testing.T) {
	def := connectionSource(mqttSource())
	def.MQTT.AsyncPublish = true
	source := repo.Source{ID: 1, Protocol: string(MQTT)}
	resource := NativeResource{ID: "mqtt:factory/out", Models: []AccessModel{Subscribe}}
	require.True(t, deferredMQTTSourceCandidate(source, def, resource))
	for name, change := range map[string]func(*repo.Source, *SourceDefinition, *NativeResource){
		"synchronous source": func(_ *repo.Source, d *SourceDefinition, _ *NativeResource) { d.MQTT.AsyncPublish = false },
		"qos 1":              func(_ *repo.Source, d *SourceDefinition, _ *NativeResource) { d.MQTT.QoS = 1 },
		"device identity":    func(_ *repo.Source, d *SourceDefinition, _ *NativeResource) { d.MQTT.DeviceIdentity = true },
		"sparkplug":          func(_ *repo.Source, d *SourceDefinition, _ *NativeResource) { d.MQTT.PayloadFormat = "sparkplug-b" },
		"server":             func(_ *repo.Source, d *SourceDefinition, _ *NativeResource) { d.Role = ServerRole },
		"builtin":            func(s *repo.Source, _ *SourceDefinition, _ *NativeResource) { s.Builtin = repo.LocalBrokerSource },
		"local broker":       func(_ *repo.Source, d *SourceDefinition, _ *NativeResource) { d.LocalBroker = true },
		"wildcard":           func(_ *repo.Source, _ *SourceDefinition, r *NativeResource) { r.ID = "mqtt:factory/#" },
		"unwritable":         func(_ *repo.Source, _ *SourceDefinition, r *NativeResource) { r.Models = []AccessModel{Publish} },
		"protocol mismatch":  func(s *repo.Source, _ *SourceDefinition, _ *NativeResource) { s.Protocol = string(OPCUA) },
		"invalid source":     func(s *repo.Source, _ *SourceDefinition, _ *NativeResource) { s.ID = 0 },
	} {
		t.Run(name, func(t *testing.T) {
			s, d, r := source, def, resource
			options := *def.MQTT
			d.MQTT = &options
			change(&s, &d, &r)
			require.False(t, deferredMQTTSourceCandidate(s, d, r))
		})
	}
}

func TestRoutedOPCUADeferredMQTTBatchPlan(t *testing.T) {
	def := fixedRecordFixture()
	def.Script.Code = strings.NewReplacer(
		`const output = api.uns.use({"collectionId":"history","access":"write"});`,
		`const outputs = [api.uns.use({"collectionId":"pressure","access":"write"}), api.uns.use({"collectionId":"flow","access":"write"})];
  const mqtt = api.sources.use("action1");`,
		`const record =`, `const output = outputs[context.opcuaPoint?.output];
    if (!output) return;
    const record =`,
		`time: point.sampleTime, quality});`, `time: point.sampleTime, quality});
    await mqtt.publish("mqtt:factory/out", point);`,
	).Replace(def.Script.Code)
	def.ProgramSources = append(def.ProgramSources, ProgramSourceBinding{Alias: "action1", SourceID: "2", ConfigRevision: 1, Resources: []string{"mqtt:factory/out"}})
	def.Extensions["opcuaPointOptions"] = json.RawMessage(`{"sourceId":"9","points":{"[\"urn:test\",\"s=Pressure\"]":{"output":0},"[\"urn:test\",\"s=Flow\"]":{"output":1}}}`)
	def.Extensions["pointOutput"] = json.RawMessage(`{"policy":{"mode":"change"}}`)
	require.NoError(t, def.indexOPCUAPointOptions())
	require.NoError(t, def.indexPointOutput())
	request := streamexec.ProgramRequest{Code: def.Script.Code, TimeoutMs: 1000, SourceAliases: def.sourceAliases(), CheckOnly: true}
	compiled, err := streamexec.ExecuteProgram(t.Context(), request, nil)
	require.NoError(t, err)
	require.Len(t, compiled.Manifest.Entries, 1)
	plan := ExecutionPlan{ExecutionRef: ExecutionRef{StreamID: 1, VersionID: 1, SourceID: 9, SourceRevision: 1, EntryID: "collect"}, Definition: def, Manifest: &compiled.Manifest, Entry: &compiled.Manifest.Entries[0]}
	require.NoError(t, plan.validatePointOutput(SourceDefinition{Protocol: OPCUA}))
	require.Equal(t, MaxRawSampleWindowSize, BatchCollectorInputBudget(plan))
	require.True(t, CanPartitionCollectorPlan(plan))
	request.CheckOnly, request.ExpectedManifest = false, &compiled.Manifest
	request.EntryID, request.WorkerScope = plan.EntryID, "collector"
	request.DeferredMQTTSources = map[string]streamexec.ProgramSource{"action1": request.SourceAliases["action1"]}
	var batch []streamexec.ProgramRequest
	for _, ref := range def.ProgramSources[0].Resources {
		request.Input = json.RawMessage(fmt.Sprintf(`{"recordId":%q,"sampleSchema":{},"namespaceUri":"urn:test","nodeId":%q,"good":true,"sample":{"value":1}}`, ref, strings.TrimPrefix(ref, "opcua:")))
		request.Context, err = collectorMemberContext(def, plan.ExecutionRef, RawInput{Input: SourceInput{ResourceRef: ref}}, request.Input)
		require.NoError(t, err)
		batch = append(batch, request)
	}
	results, err := (deferredSessionExecutor{}).ExecutePureProgramBatch(t.Context(), batch)
	require.NoError(t, err)
	require.Len(t, results, 2)
	for i, target := range []string{"pressure", "flow"} {
		require.Len(t, results[i].Outputs, 1)
		require.Equal(t, target, results[i].Outputs[0].CollectionID)
		require.Len(t, results[i].DeferredPublishes, 1)
		require.JSONEq(t, string(batch[i].Input), string(results[i].DeferredPublishes[0].Input))
	}
}
