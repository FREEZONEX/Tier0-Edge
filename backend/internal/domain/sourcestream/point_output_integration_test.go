package sourcestream

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"backend/internal/repo"
	"backend/internal/streamexec"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Match the workflow editor: ID-based sourceBindings, a point trigger and a
// normal MQTT action. The output policy must not add a second entry or grant.
func TestPointOutputWorkflowDeployment(t *testing.T) {
	program := func() StreamDefinition {
		def := programV2Definition(`module.exports = api => {
  const source = api.sources.use({id:"8101",resources:["modbus:temp"]});
  const broker = api.sources.use({id:"8102",resources:["mqtt-publish"]});
  api.stream.onMessage({id:"trigger",source,resourceRefs:["modbus:temp"]},async ctx=>{
    await broker.publish("mqtt-publish",{topic:"factory/temp",payload:ctx.input});
  });
};`)
		def.ProgramSourceBindings = []ProgramSourceBinding{
			{SourceID: "8101", ConfigRevision: 1, Acquisition: map[string]json.RawMessage{
				"ranges": json.RawMessage(`[{"id":"temp","table":"holding-register","address":0,"quantity":2}]`),
			}},
			{SourceID: "8102", ConfigRevision: 1},
		}
		def.Extensions = map[string]json.RawMessage{"pointOutput": json.RawMessage(`{
			"policy":{"mode":"change","deadband":"absolute","threshold":0.1},
			"tags":[{"tagCode":"temp","resourceRef":"modbus:temp","name":"Temperature","dataType":"number","scale":0.1}]
		}`)}
		return def
	}
	f := sourceEventFixtureForProgram(t, func(t *testing.T, store *repo.Store, id int64) {
		r := repo.NewSourceStreamRepo(store)
		broker := connectionSource(mqttSource())
		broker.MQTT.PublishTopics = []string{"factory/temp"}
		for i, source := range []SourceDefinition{connectionSource(modbusSource()), broker} {
			document, err := json.Marshal(source)
			require.NoError(t, err)
			row, err := r.CreateSource(t.Context(), repo.Source{ID: id + int64(i), Name: source.Name, Protocol: string(source.Protocol), Document: string(document)})
			require.NoError(t, err)
			_, err = r.ChangeSource(t.Context(), row.ID, row.Revision, func(_ *gorm.DB, item *repo.Source) error {
				item.DesiredState, item.Health, item.Resources = "enabled", "healthy", "[]"
				return nil
			})
			require.NoError(t, err)
		}
	}, func(_, _, _ string) StreamDefinition { return program() })

	plans, err := f.service.Plans(f.ctx)
	require.NoError(t, err)
	require.Len(t, plans, 1)
	plan := plans[0]
	require.Equal(t, "trigger", plan.EntryID)
	require.EqualValues(t, 8101, plan.SourceID)
	require.Equal(t, []string{"modbus:temp"}, plan.Entry.ResourceRefs)
	require.Contains(t, plan.Manifest.Sources, streamexec.ProgramSource{ID: "8102", Resources: []string{"mqtt-publish"}})
	require.Empty(t, plan.Manifest.Topics)
	require.JSONEq(t, string(program().Extensions["pointOutput"]), string(plan.Definition.Extensions["pointOutput"]))

	// Two Streams may observe the same physical reading. A delivery in one
	// Stream must not suppress the first reading in the other.
	first, second := plan.NewPointOutput(), plan.NewPointOutput()
	require.NotNil(t, first)
	input := SourceInput{ResourceRef: "modbus:temp", Data: map[string]any{"values": []uint16{210, 0}}, ReceivedAt: 1234}
	now := time.UnixMilli(1234)
	out := first.Observe(input, now)
	require.Len(t, out, 1)
	require.Equal(t, 21.0, out[0].Data.(map[string]any)["value"])
	require.Equal(t, "temp", out[0].Data.(map[string]any)["recordId"])
	require.Empty(t, first.Observe(input, now))
	require.Equal(t, out, second.Observe(input, now))

	mqtt := programV2Definition(`module.exports = api => {
  const source = api.sources.use({id:"8102",resources:["mqtt:factory/in"]});
  api.stream.onMessage({id:"trigger",source,resourceRefs:["mqtt:factory/in"]},()=>{});
};`)
	mqtt.ProgramSourceBindings = []ProgramSourceBinding{{SourceID: "8102", ConfigRevision: 1, Acquisition: map[string]json.RawMessage{"qos": json.RawMessage("0")}}}
	mqtt.Extensions = map[string]json.RawMessage{"pointOutput": json.RawMessage(`{"policy":{"mode":"change"}}`)}
	_, _, err = f.service.Validate(f.ctx, mqtt, 0, true)
	require.ErrorContains(t, err, "extensions.pointOutput: unsupported")

	for _, ref := range []string{"modbus:undeclared", "s7:temp", "mqtt:factory/temp"} {
		def := program()
		def.Extensions["pointOutput"] = json.RawMessage(strings.Replace(string(def.Extensions["pointOutput"]), "modbus:temp", ref, 1))
		_, _, err := f.service.Validate(f.ctx, def, 0, true)
		require.ErrorContains(t, err, "extensions.pointOutput.tags", ref)
	}

	// The second alias points at the same PLC revision but a disjoint range.
	// Its declaration must not enlarge the resources of the trigger alias.
	aliased := program()
	aliased.ProgramSources, aliased.ProgramSourceBindings = aliased.ProgramSourceBindings, nil
	aliased.ProgramSources[0].Alias = "tags"
	aliased.ProgramSources[0].Resources = []string{"modbus:temp"}
	aliased.ProgramSources[1].Alias = "broker"
	aliased.ProgramSources[1].Resources = []string{"mqtt-publish"}
	aliased.ProgramSources = append(aliased.ProgramSources, ProgramSourceBinding{Alias: "other", SourceID: "8101", ConfigRevision: 1, Resources: []string{"modbus:other"},
		Acquisition: map[string]json.RawMessage{"ranges": json.RawMessage(`[{"id":"other","table":"holding-register","address":12,"quantity":1}]`)}})
	aliased.Script.Code = strings.NewReplacer(
		`api.sources.use({id:"8101",resources:["modbus:temp"]});`, `api.sources.use("tags"); api.sources.use("other");`,
		`api.sources.use({id:"8102",resources:["mqtt-publish"]});`, `api.sources.use("broker");`,
	).Replace(aliased.Script.Code)
	_, _, err = f.service.Validate(f.ctx, aliased, 0, true)
	require.NoError(t, err)
	aliased.Extensions["pointOutput"] = json.RawMessage(strings.Replace(string(aliased.Extensions["pointOutput"]), "modbus:temp", "modbus:other", 1))
	_, _, err = f.service.Validate(f.ctx, aliased, 0, true)
	require.ErrorContains(t, err, "extensions.pointOutput.tags")
	require.Zero(t, f.runtime.calls.Load())
}
