package sourcestream

import (
	"strings"
	"testing"

	"backend/internal/streamexec"
	"github.com/stretchr/testify/require"
)

const canonicalMQTTPureSample = `module.exports = function (api) {
  const source = api.sources.use("mqtt");
  const output = api.uns.use({"collectionId":"perf","access":"write"});
  api.stream.onMessage({id: "collect", source: source, resourceRefs: ["mqtt:telemetry/value"]}, async function (context) {
    await output.write({recordId: "mqtt-sample", sample: {value: context.input.value}, time: context.receivedAt});
  });
};`

const generatedMQTTPureSample = `module.exports = api => {
  let src = api.sources.use('mqtt')
  let sink = api.uns.use({ access: 'write', collectionId: 'perf' })
  api.stream.onMessage({ id: 'collect', resourceRefs: ['mqtt:telemetry/value'], source: src }, async ctx => {
    const value = Number(ctx.input.value)
    const sample = { value }
    await sink.write({ sample, recordId: 'mqtt-sample', time: ctx.receivedAt })
  })
}`

const legacyEntryMQTTPureSample = `module.exports = api => {
  const source = api.sources.use({id: '17', resources: ['mqtt:telemetry/value']})
  const target = api.uns.use({collectionId: 'perf', access: 'write'})
  api.stream.onMessage({id: 'telemetry', source, resourceRefs: ['mqtt:telemetry/value']}, async ctx => {
    await target.write({recordId: 'sensor', sample: {value: ctx.input.value}, time: ctx.receivedAt})
  })
}`

func TestProgramWritesOnly(t *testing.T) {
	accepted := map[string]string{
		"canonical":            canonicalMQTTPureSample,
		"generated":            generatedMQTTPureSample,
		"legacy entry":         legacyEntryMQTTPureSample,
		"optional input field": strings.Replace(canonicalMQTTPureSample, "context.input.value", "context.input.sensor?.value", 1),
		"loop and several writes": `module.exports = api => {
  const source = api.sources.use("mqtt")
  const output = api.uns.use({collectionId: "perf", access: "write"})
  api.stream.onMessage({id: "collect", source, resourceRefs: ["mqtt:telemetry/value"]}, async ctx => {
    for (const tag of ctx.input.tags) {
      await output.write({recordId: tag.id, sample: {value: tag.value}, time: ctx.receivedAt})
    }
  })
}`,
	}
	for name, code := range accepted {
		require.True(t, programWritesOnly(code), name)
	}

	rejected := map[string]string{
		"optional source read":    strings.Replace(canonicalMQTTPureSample, "context.input.value", "source?.read('mqtt:telemetry/value')", 1),
		"optional source publish": strings.Replace(canonicalMQTTPureSample, "context.input.value", "source?.publish('mqtt:telemetry/value', 1)", 1),
		"optional host call":      strings.Replace(canonicalMQTTPureSample, "context.input.value", "fetch?.('https://example.com')", 1),
		"optional api escape":     strings.Replace(canonicalMQTTPureSample, "context.input.value", "api?.sources", 1),
		"source read": `module.exports = api => {
  const s = api.sources.use("mqtt")
  const o = api.uns.use({collectionId:"perf",access:"write"})
  api.stream.onMessage({id:"collect",source:s,resourceRefs:["mqtt:telemetry/value"]}, async c => {
    await o.write({recordId:"x", sample:{value:s.read("mqtt:telemetry/value")}})
  })
}`,
		"api escape": `module.exports = api => {
  const alias = api
  const s = alias.sources.use("mqtt")
  const o = alias.uns.use({collectionId:"perf",access:"write"})
  alias.stream.onMessage({id:"collect",source:s,resourceRefs:["mqtt:telemetry/value"]}, async c => {
    await o.write({recordId:"x", sample:{value:1}})
  })
}`,
		"require": `const fs = require("fs")
module.exports = api => {
  const s = api.sources.use("mqtt")
  const o = api.uns.use({collectionId:"perf",access:"write"})
  api.stream.onMessage({id:"collect",source:s,resourceRefs:["mqtt:telemetry/value"]}, async c => {
    await o.write({recordId:"x", sample:{value:1}})
  })
}`,
		"timer": `module.exports = api => {
  const s = api.sources.use("mqtt")
  const o = api.uns.use({collectionId:"perf",access:"write"})
  api.stream.onMessage({id:"collect",source:s,resourceRefs:["mqtt:telemetry/value"]}, async c => {
    setTimeout(() => {}, 1)
    await o.write({recordId:"x", sample:{value:1}})
  })
}`,
		"constructor": `module.exports = api => {
  const s = api.sources.use("mqtt")
  const o = api.uns.use({collectionId:"perf",access:"write"})
  api.stream.onMessage({id:"collect",source:s,resourceRefs:["mqtt:telemetry/value"]}, async c => {
    await o.write({recordId:"x", sample:{value:new Date()}})
  })
}`,
	}
	for name, code := range rejected {
		require.False(t, programWritesOnly(code), name)
	}
}

func TestBatchableSourcePlan(t *testing.T) {
	for name, code := range map[string]string{
		"canonical": canonicalMQTTPureSample,
		"generated": generatedMQTTPureSample,
		"legacy":    legacyEntryMQTTPureSample,
	} {
		t.Run(name, func(t *testing.T) {
			b := ProgramSourceBinding{Alias: "mqtt", SourceID: "17", ConfigRevision: 3, Resources: []string{"mqtt:telemetry/value"}}
			def := programV2Definition(code)
			def.ProgramSources = []ProgramSourceBinding{b}
			checked, err := streamexec.ExecuteProgram(t.Context(), streamexec.ProgramRequest{Code: code, SourceAliases: def.sourceAliases(), CheckOnly: true, TimeoutMs: 5000}, nil)
			require.NoError(t, err)
			plan := ExecutionPlan{
				ExecutionRef: ExecutionRef{EntryID: checked.Manifest.Entries[0].ID, SourceID: 17, SourceRevision: 3, VersionID: 11, StreamID: 12},
				Manifest:     &checked.Manifest,
				Definition:   def,
				Entry:        &checked.Manifest.Entries[0],
			}
			require.True(t, IsBatchableSourcePlan(plan))
			require.Equal(t, MaxRawSampleWindowSize, BatchCollectorInputBudget(plan))
		})
	}
}

func TestBatchableSourcePlanRejectsHostProgram(t *testing.T) {
	code := strings.Replace(legacyEntryMQTTPureSample, "await target.write({recordId: 'sensor', sample: {value: ctx.input.value}, time: ctx.receivedAt})", "await target.write({recordId: 'sensor', sample: {value: source.read('mqtt:telemetry/value')}, time: ctx.receivedAt})", 1)
	b := ProgramSourceBinding{Alias: "mqtt", SourceID: "17", ConfigRevision: 3, Resources: []string{"mqtt:telemetry/value"}}
	def := programV2Definition(code)
	def.ProgramSources = []ProgramSourceBinding{b}
	checked, err := streamexec.ExecuteProgram(t.Context(), streamexec.ProgramRequest{Code: code, SourceAliases: def.sourceAliases(), CheckOnly: true, TimeoutMs: 5000}, nil)
	require.NoError(t, err)
	plan := ExecutionPlan{
		ExecutionRef: ExecutionRef{EntryID: checked.Manifest.Entries[0].ID, SourceID: 17, SourceRevision: 3, VersionID: 11, StreamID: 12},
		Manifest:     &checked.Manifest,
		Definition:   def,
		Entry:        &checked.Manifest.Entries[0],
	}
	require.False(t, IsBatchableSourcePlan(plan))
}
