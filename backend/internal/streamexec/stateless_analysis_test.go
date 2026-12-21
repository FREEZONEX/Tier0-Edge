package streamexec

import (
	"strings"
	"testing"

	"github.com/dop251/goja/parser"
	"github.com/stretchr/testify/require"
)

func TestPointKeyedDeferredMQTTCollectorWithRecordAndSample(t *testing.T) {
	code := `module.exports = function (api) { const source = api.sources.use('points'); const mqttout = api.sources.use('mqttout'); const output = api.uns.use({collectionId:'example', access:'write'}); api.stream.onMessage({id:'collect', source}, async function (ctx) { const p=ctx.input; if (!p || !p.recordId || !p.sampleSchema || !p.good || !p.sample) return; await output.write({recordId:p.recordId,mode:'upsert',record:{name:p.name||p.nodeId,nodeId:p.nodeId,namespaceUri:p.namespaceUri,dataType:p.dataType,valueRank:p.valueRank,unit:p.engineeringUnit?.symbol||'',sampleSchema:p.sampleSchema},sample:p.sample,time:p.sampleTime,quality:p.statusCode||'Good'}); await mqttout.publish('mqtt:factory/out',{pointId:p.recordId,sample:p.sample,time:p.sampleTime,quality:p.statusCode||'Good'}); }); };`
	require.True(t, StatelessDeferredMQTTProgram(code, map[string]bool{"mqttout": true}))
	require.True(t, PointKeyedDeferredMQTTProgram(code, map[string]bool{"mqttout": true}))
}

func TestPointKeyedDeferredMQTTProgram(t *testing.T) {
	code := `module.exports=api=>{const source=api.sources.use('points');const mqtt=api.sources.use('out');const output=api.uns.use({collectionId:'example',access:'write'});api.stream.onMessage({id:'collect',source},async ctx=>{const p=ctx.input;await output.write({recordId:p.recordId,sample:p.sample});await mqtt.publish('mqtt:factory/out',p.sample);});};`
	aliases := map[string]bool{"out": true}
	require.True(t, PointKeyedDeferredMQTTProgram(code, aliases))
	for _, changed := range []string{
		strings.Replace(code, "recordId:p.recordId", "recordId:'shared'", 1),
		strings.Replace(code, "recordId:p.recordId", "recordId:p.other", 1),
		strings.Replace(code, "await mqtt.publish(", "const receipt=await mqtt.publish(", 1),
	} {
		require.False(t, PointKeyedDeferredMQTTProgram(changed, aliases))
	}
	require.False(t, PointKeyedDeferredMQTTProgram(code, nil))
}

func TestStatelessDeferredMQTTProgram(t *testing.T) {
	code := `module.exports = function(api) {
		const source = api.sources.use('points');
		const mqtt = api.sources.use('mqttout');
		const output = api.uns.use({collectionId:'example',access:'write'});
		api.stream.onMessage({id:'collect',source}, async function(ctx) {
			const p=ctx.input;
			await output.write({recordId:p.recordId,sample:p.sample});
			await mqtt.publish('mqtt:factory/data',{value:p.sample});
		});
	};`
	allowed := map[string]bool{"mqttout": true}
	require.True(t, StatelessDeferredMQTTProgram(code, allowed))
	require.False(t, StatelessSourceProgram(code))
	require.False(t, StatelessDeferredMQTTProgram(code, nil))
	for name, altered := range map[string]string{
		"result observed":       strings.Replace(code, "await mqtt.publish(", "const receipt = await mqtt.publish(", 1),
		"result returned":       strings.Replace(code, "await mqtt.publish(", "return await mqtt.publish(", 1),
		"result in condition":   strings.Replace(code, "await mqtt.publish('mqtt:factory/data',{value:p.sample});", "if (await mqtt.publish('mqtt:factory/data',{value:p.sample})) return;", 1),
		"source handle escapes": strings.Replace(code, "const p=ctx.input;", "const p=ctx.input; const alias=mqtt;", 1),
		"other operation":       strings.Replace(code, "mqtt.publish(", "mqtt.write(", 1),
		"dynamic topic":         strings.Replace(code, "'mqtt:factory/data'", "p.topic", 1),
		"wildcard topic":        strings.Replace(code, "'mqtt:factory/data'", "'mqtt:factory/#'", 1),
		"unawaited publication": strings.Replace(code, "await mqtt.publish(", "mqtt.publish(", 1),
		"second publication":    strings.Replace(code, "await mqtt.publish('mqtt:factory/data',{value:p.sample});", "await mqtt.publish('mqtt:factory/data',{value:p.sample}); await mqtt.publish('mqtt:factory/data',{value:p.sample});", 1),
		"input publish":         strings.Replace(code, "mqtt.publish(", "source.publish(", 1),
		"unbound source":        strings.Replace(code, "use('mqttout')", "use('other')", 1),
	} {
		t.Run(name, func(t *testing.T) { require.False(t, StatelessDeferredMQTTProgram(altered, allowed)) })
	}
}

func TestStatelessSourceProgram(t *testing.T) {
	code := `module.exports = function(api) {
		const source = api.sources.use('points');
		const output = api.uns.use({collectionId:'example',access:'write'});
		api.stream.onMessage({id:'collect',source}, async function(ctx) {
			const p=ctx.input;
			if (!p || !p.recordId || !p.sample) return;
			await output.write({recordId:p.recordId,mode:'upsert',record:{unit:p.unit?.symbol||''},sample:p.sample,time:p.time});
		});
	};`
	require.True(t, StatelessSourceProgram(code))
	require.True(t, PointKeyedSourceProgram(code))
	require.True(t, PointKeyedSourceProgram(strings.Replace(code, "recordId:p.recordId,mode", "recordId:ctx.input.recordId,mode", 1)))
	for name, altered := range map[string]string{
		"constant record":    strings.Replace(code, "recordId:p.recordId,mode", "recordId:'fixed',mode", 1),
		"other field":        strings.Replace(code, "recordId:p.recordId,mode", "recordId:p.other,mode", 1),
		"conditional record": strings.Replace(code, "recordId:p.recordId,mode", "recordId:p.recordId||'fallback',mode", 1),
		"duplicate record":   strings.Replace(code, "recordId:p.recordId,mode", "recordId:p.recordId,recordId:'fixed',mode", 1),
		"case alias record":  strings.Replace(code, "recordId:p.recordId,mode", "recordId:p.recordId,RecordID:'fixed',mode", 1),
		"shorthand alias":    strings.Replace(strings.Replace(code, "const p=ctx.input;", "const p=ctx.input; const RecordID='fixed';", 1), "recordId:p.recordId,mode", "recordId:p.recordId,RecordID,mode", 1),
		"missing record":     strings.Replace(code, "recordId:p.recordId,mode", "mode", 1),
		"block-scoped alias": strings.Replace(code, "const p=ctx.input;", "{ const p=ctx.input; }", 1),
		"shadowed alias":     strings.Replace(code, "await output.write({recordId:p.recordId,mode:'upsert',record:{unit:p.unit?.symbol||''},sample:p.sample,time:p.time});", "{ const p=ctx.input.other; await output.write({recordId:p.recordId}); }", 1),
	} {
		t.Run(name, func(t *testing.T) {
			require.False(t, PointKeyedSourceProgram(altered))
		})
	}
	require.False(t, StatelessSourceProgram(strings.Repeat(" ", MaxCodeBytes+1)))
	for name, altered := range map[string]string{
		"mutable outer":     strings.Replace(code, "const source =", "let source =", 1),
		"mutate input":      strings.Replace(code, "await output.write", "p.value=1; await output.write", 1),
		"mutable local":     strings.Replace(code, "const p=", "let p=", 1),
		"source operation":  strings.Replace(code, "await output.write", "await source.read('x'); await output.write", 1),
		"computed property": strings.Replace(code, "p.recordId", "p['recordId']", 1),
		"prototype access":  strings.Replace(code, "p.recordId", "p.constructor", 1),
		"global clock":      strings.Replace(code, "p.time", "Date.now()", 1),
		"write alias":       strings.Replace(code, "await output.write", "const f=output.write; await f", 1),
		"extra effect":      strings.Replace(code, "await output.write", "fetch('https://example.com'); await output.write", 1),
		"try registration":  strings.Replace(strings.Replace(code, "api.stream.onMessage", "try { api.stream.onMessage", 1), "\t\t});", "\t\t}); } catch(e) {}", 1),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parser.ParseFile(nil, "test.js", altered, 0)
			require.NoError(t, err)
			require.False(t, StatelessSourceProgram(altered))
		})
	}
}
