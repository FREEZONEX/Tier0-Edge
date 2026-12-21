package sourcestream

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"backend/internal/repo"
	"backend/internal/streamexec"
	"github.com/stretchr/testify/require"
)

func pointMQTTTestPlan(t *testing.T) ExecutionPlan {
	t.Helper()
	def := directOPCUAWindowFixture("history", "", "")
	def.ProgramSources[0].SourceID = "11"
	def.ProgramSources[1].SourceID = "22"
	def.ProgramSources[1].Resources = []string{"mqtt:qa/ua"}
	def.Script.Code = strings.Replace(def.Script.Code, "mqtt:factory/out", "mqtt:qa/ua", 1)
	return checkedPointMQTTTestPlan(t, def)
}

func checkedPointMQTTTestPlan(t *testing.T, def StreamDefinition) ExecutionPlan {
	t.Helper()
	require.NoError(t, def.indexPointOutput())
	require.NoError(t, def.indexOPCUAPointOptions())
	r, err := streamexec.ExecuteProgram(t.Context(), streamexec.ProgramRequest{CheckOnly: true, Code: def.Script.Code, SourceAliases: def.sourceAliases(), TimeoutMs: 5000}, nil)
	require.NoError(t, err)
	return ExecutionPlan{ExecutionRef: ExecutionRef{EntryID: "collect", SourceID: 11, SourceRevision: 1, StreamID: 33, VersionID: 44}, Definition: def, Manifest: &r.Manifest, Entry: &r.Manifest.Entries[0]}
}

func TestPointMQTTRecognizesOnlyGeneratedPublish(t *testing.T) {
	p := pointMQTTTestPlan(t)
	a, r, ok := p.PointMQTTTarget()
	require.True(t, ok)
	require.Equal(t, "action1", a)
	require.Equal(t, "mqtt:qa/ua", r)
	for _, changed := range []string{
		strings.Replace(p.Definition.Script.Code, ", point);", ", point.value);", 1),
		strings.Replace(p.Definition.Script.Code, "await mqtt.publish", "if (point.good) await mqtt.publish", 1),
		strings.Replace(p.Definition.Script.Code, "mqtt:qa/ua", "mqtt:qa/other", 1),
		strings.Replace(p.Definition.Script.Code, "if (!point.recordId", "if (true || !point.recordId", 1),
		strings.Replace(p.Definition.Script.Code, "mqtt:qa/ua", `mqtt:qa/\uD800`, 1),
		strings.Repeat(" ", streamexec.MaxCodeBytes) + p.Definition.Script.Code,
	} {
		q := p
		q.Definition.Script.Code = changed
		_, _, ok = q.PointMQTTTarget()
		require.False(t, ok)
	}
	p.Definition.Extensions["tier0Workflow"] = json.RawMessage("{}")
	_, _, ok = p.PointMQTTTarget()
	require.False(t, ok)
}

func TestPointMQTTMappedSubscription(t *testing.T) {
	def := pointMQTTTestPlan(t).Definition
	def.Script.Code = strings.NewReplacer(
		"  const output = "+standardOutput("history")+";", "  const outputs = ["+standardOutput("history")+", "+standardOutput("line")+"];",
		"    const record = ", "    const output = outputs[context.opcuaPoint?.output];\n    if (!output) return;\n    const record = ",
	).Replace(def.Script.Code)
	def.Extensions["opcuaPointOptions"] = json.RawMessage(`{"sourceId":"11","points":{"[\"urn:test\",\"s=temp\"]":{"name":"T","output":1}}}`)
	plan := checkedPointMQTTTestPlan(t, def)
	s := &Service{}
	plan.pointMQTT = &pointMQTTSubscription{program: plan.compilePointMQTT(), partitioned: CanPartitionCollectorPlan(plan)}
	require.NotNil(t, plan.pointMQTT.program)
	active := []ExecutionPlan{plan}
	s.indexActiveSourcePlans(active)
	p := active[0]
	require.True(t, p.HasPointMQTTSubscription())
	require.True(t, CanPartitionCollectorPlan(p))
	require.NotNil(t, p.resourceIndex)
	require.Same(t, p.resourceIndex, p.pointMQTT.resources)
	point := SourceInput{ResourceRef: "opcua:ns=2;s=temp", Data: map[string]any{"recordId": "k", "nodeId": "ns=2;s=temp", "namespaceUri": "urn:test", "sampleSchema": map[string]any{"type": "object"}, "sample": map[string]any{"value": 7}, "sampleTime": int64(555), "good": true, "value": 7, "reason": "window"}}
	raw, err := json.Marshal(point.Data)
	require.NoError(t, err)
	out, handled := p.pointMQTT.program.output(raw)
	require.True(t, handled)
	require.NotNil(t, out)
	require.Equal(t, "line", out.CollectionID)
	require.Contains(t, string(out.Data), `"name":"T"`)
	require.Equal(t, []SourceInput{point}, p.PointMQTTInputs([]SourceInput{point, point}))
	// Refresh the catalog after a reconnect. Suppress only a repeated window.
	active = []ExecutionPlan{plan}
	s.indexActiveSourcePlans(active)
	p = active[0]
	require.Empty(t, p.PointMQTTInputs([]SourceInput{point}))
	data := point.Data.(map[string]any)
	data["reason"] = "quality"
	require.Len(t, p.PointMQTTInputs([]SourceInput{point}), 1)
	data["reason"] = "window"
	data["sampleTime"] = int64(556)
	require.Len(t, p.PointMQTTInputs([]SourceInput{point}), 1)
	data["reason"] = "first"
	for _, key := range []string{"nodeId", "recordId", "good", "sampleSchema", "sample"} {
		old := data[key]
		data[key] = nil
		require.Empty(t, p.PointMQTTInputs([]SourceInput{point}), key)
		data[key] = old
	}
	for _, key := range []string{"sampleSchema", "sample"} {
		old := data[key]
		for _, malformed := range []any{false, 0, "invalid", []any{}, map[string]any(nil)} {
			data[key] = malformed
			require.Empty(t, p.PointMQTTInputs([]SourceInput{point}), key)
		}
		data[key] = old
	}
	// A bad quality notification can legitimately omit its sample.
	sample := data["sample"]
	data["good"] = false
	delete(data, "sample")
	require.Len(t, p.PointMQTTInputs([]SourceInput{point}), 1)
	data["good"], data["sample"] = true, sample
	data["nodeId"] = "ns=2;s=missing"
	raw, err = json.Marshal(data)
	require.NoError(t, err)
	out, handled = p.pointMQTT.program.output(raw)
	require.True(t, handled)
	require.Nil(t, out)
	require.Empty(t, p.PointMQTTInputs([]SourceInput{point}))
	plan.VersionID++
	plan.pointMQTT = &pointMQTTSubscription{program: plan.compilePointMQTT()}
	active = []ExecutionPlan{plan}
	s.indexActiveSourcePlans(active)
	require.NotSame(t, p.pointMQTT, active[0].pointMQTT)
}

func TestPointMQTTDetachedDurableReplayOnlyWritesStorage(t *testing.T) {
	f := sourceEventFixtureForProgram(t, deferredMQTTSources(true), directOPCUAWindowFixture)
	require.NoError(t, repo.ConfigureResourceEventPublisher(f.store.UnsDB(), func(context.Context, string, string, []byte) error { return nil }))
	service := New(f.runtime, deferredSessionExecutor{}, "")
	defer service.Close()
	service.SetProgramUNS(nil, f.sink)
	require.NoError(t, service.StartProgramExecutions(f.ctx))
	queue := newDeferredMQTTQueue(f.ctx, 1, deferredMQTTQueueMaxBytes, func(_ context.Context, job deferredMQTTJob) error { return ErrUnavailable })
	service.deferredMQTT = queue
	raw := f.raw
	raw.Plans[0].DetachedPointMQTT = true
	point := map[string]any{"recordId": strings.Repeat("00", 32), "nodeId": "ns=2;s=temp", "namespaceUri": "urn:test", "sampleSchema": map[string]any{"type": "object"}, "sample": map[string]any{"value": 7}, "sampleTime": raw.Input.ReceivedAt - 1, "good": true, "value": 7, "reason": "window"}
	raw.Input.Data = point
	raw.MessageID = repo.StreamDurableRawMessageID(bytes.Repeat([]byte{1}, 16))
	batch := repo.StreamDurableRawMessageID(bytes.Repeat([]byte{2}, 16))

	// The durable consumer can start before the watch catalog is loaded.
	require.Nil(t, service.pointSubscription(raw.Plans[0]))
	require.NoError(t, service.ProcessStandardCollectorBatch(f.ctx, batch, []RawInput{raw}, f.sink))
	require.EqualValues(t, 1, sourceEventCount(t, f, "public.uns_sample"))
	require.EqualValues(t, 1, sourceEventCount(t, f, "public.uns_stream_batch_receipt"))
	require.Zero(t, queue.rejected.Load())

	plans, err := service.NewActivePlanCatalog().Plans(f.ctx)
	require.NoError(t, err)
	require.True(t, plans[0].HasPointMQTTSubscription())
	require.NotNil(t, plans[0].pointMQTT.pin)
	supported, err := CollectorBatchStorageSupported(f.ctx, plans[0])
	require.NoError(t, err)
	require.True(t, supported)
	// Redelivery after the watch opens must reuse the cold write's receipt.
	require.NoError(t, service.ProcessStandardCollectorBatch(f.ctx, batch, []RawInput{raw}, f.sink))
	require.EqualValues(t, 1, sourceEventCount(t, f, "public.uns_sample"))

	// An unavailable MQTT queue must neither fail the write nor trigger a
	// second attempt when a consumer restarts with an unacknowledged frame.
	point["sampleTime"] = raw.Input.ReceivedAt
	raw.MessageID = repo.StreamDurableRawMessageID(bytes.Repeat([]byte{3}, 16))
	batch = repo.StreamDurableRawMessageID(bytes.Repeat([]byte{4}, 16))
	service.EnqueuePointMQTT(f.ctx, plans[0], []SourceInput{raw.Input, raw.Input})
	require.EqualValues(t, 2, queue.rejected.Load())
	for _, ctx := range []context.Context{f.ctx, WithPartitionedCollectorLane(f.ctx, 0)} {
		require.NoError(t, service.ProcessStandardCollectorBatch(ctx, batch, []RawInput{raw}, f.sink))
	}
	require.EqualValues(t, 2, sourceEventCount(t, f, "public.uns_sample"))
	require.EqualValues(t, 2, sourceEventCount(t, f, "public.uns_stream_batch_receipt"))
	require.Zero(t, queue.accepted.Load())
	require.EqualValues(t, 2, queue.rejected.Load())

	// A newly opened watch can receive only the last value of a preexisting
	// average. The historical check may suppress that exact key, never the
	// first live sample that raced ahead in the storage subscriber.
	key := repo.SampleKey{CollectionID: f.collection, RecordID: strings.Repeat("00", 32), Millis: raw.Input.ReceivedAt}
	next := key
	next.Millis++
	job := deferredMQTTJob{
		point: &pointMQTTBatch{openedAt: key.Millis + 1, cold: map[int]repo.SampleKey{0: key, 1: next}, resources: []string{"old", "new", "quality"}},
		calls: []streamexec.ProgramCall{{ID: 1}, {ID: 2}, {ID: 3}},
	}
	filtered := excludePriorWindows(f.ctx, job)
	require.Equal(t, []string{"new", "quality"}, filtered.point.resources)
	require.Equal(t, job.calls[1:], filtered.calls)
	require.Len(t, job.point.resources, 3)
	job.point.openedAt = key.Millis
	require.Len(t, excludePriorWindows(f.ctx, job).calls, 3)
}
