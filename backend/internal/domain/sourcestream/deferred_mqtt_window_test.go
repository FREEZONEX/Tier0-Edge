package sourcestream

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
	"backend/internal/streamexec"
	"github.com/stretchr/testify/require"
)

const directOPCUAWorkflow = `{"version":1,"trigger":{"collector":"opcua"},"actions":[{"kind":"device-write","operation":"publish","payload":{"kind":"field","step":"trigger","path":""}}]}`

func directOPCUAWindowFixture(collection, _, _ string) StreamDefinition {
	def := fixedRecordFixture()
	def.Script.Code = strings.NewReplacer(
		`"history"`, fmt.Sprintf("%q", collection),
		`  api.stream.onMessage(`, `  const mqtt = api.sources.use("action1");
  api.stream.onMessage(`,
		`time: point.sampleTime, quality});`, `time: point.sampleTime, quality});
    await mqtt.publish("mqtt:factory/out", point);`,
	).Replace(def.Script.Code)
	def.ProgramSources[0].SourceID = "8101"
	def.ProgramSources[0].Resources = []string{"opcua:ns=2;s=temp"}
	def.ProgramSources[0].Acquisition["namespaceUris"] = json.RawMessage(`{"2":"urn:test"}`)
	def.ProgramSources = append(def.ProgramSources, ProgramSourceBinding{Alias: "action1", SourceID: "8102", ConfigRevision: 1, Resources: []string{"mqtt:factory/out"}})
	def.Extensions = map[string]json.RawMessage{"tier0Workflow": json.RawMessage(directOPCUAWorkflow), "pointOutput": json.RawMessage(`{"policy":{"mode":"window","windowMs":5000,"aggregation":"avg"}}`)}
	return def
}

func TestDirectOPCUAWindowMQTTFollowsStoredSample(t *testing.T) {
	for _, indexed := range []bool{false, true} {
		t.Run(fmt.Sprintf("unique_%t", indexed), func(t *testing.T) {
			f := sourceEventFixtureForProgram(t, deferredMQTTSources(true), directOPCUAWindowFixture)
			row, err := repo.NewUnsMetaRepo(f.ctx).Get(f.ctx, f.collection, false, "collection")
			require.NoError(t, err)
			var doc unsmeta.Document
			require.NoError(t, json.Unmarshal(row.Data, &doc))
			doc.RecordSchema.Properties = map[string]unsmeta.Schema{"name": {Type: "string"}}
			if indexed {
				doc.Indexes = []unsmeta.IndexSpec{{Path: "name", Unique: true}}
			}
			_, err = unsmeta.New().Save(f.ctx, f.collection, "collection", row.Revision, doc)
			require.NoError(t, err)
			require.NoError(t, repo.ConfigureResourceEventPublisher(f.store.UnsDB(), func(context.Context, string, string, []byte) error { return nil }))
			service := New(f.runtime, deferredSessionExecutor{}, "")
			defer service.Close()
			service.SetProgramUNS(nil, f.sink)
			require.NoError(t, service.StartProgramExecutions(f.ctx))
			sent := make(chan json.RawMessage, 16)
			queue := newDeferredMQTTQueue(f.ctx, 16, deferredMQTTQueueMaxBytes, func(_ context.Context, job deferredMQTTJob) error {
				for _, call := range job.calls {
					sent <- call.Input
				}
				return nil
			})
			service.deferredMQTTMu.Lock()
			service.deferredMQTT = queue
			service.deferredMQTTMu.Unlock()
			ctx := WithPartitionedCollectorLane(f.ctx, 0)
			point := strings.Repeat("00", 32)
			at := f.raw.Input.ReceivedAt
			frame := func(id byte, reason string, value float64, timestamp int64) CollectorInputBatch {
				raw := f.raw
				raw.MessageID = repo.StreamDurableRawMessageID(bytes.Repeat([]byte{id}, 16))
				raw.Input.Data = map[string]any{"recordId": point, "name": "temperature", "nodeId": "ns=2;s=temp", "namespaceUri": "urn:test", "sampleSchema": map[string]any{"type": "object"}, "sample": map[string]any{"value": value}, "good": true, "value": value, "sampleTime": timestamp, "reason": reason}
				return CollectorInputBatch{BatchID: repo.StreamDurableRawMessageID(bytes.Repeat([]byte{id + 32}, 16)), Inputs: []RawInput{raw}}
			}
			first := frame(1, "window", 7.001, at)
			reconnected := frame(2, "window", 8.001, at)
			invalid := frame(3, "window", 9, at+1)
			invalid.Inputs[0].Input.Data.(map[string]any)["name"] = 123
			require.Error(t, service.ProcessStandardCollectorGroup(ctx, []CollectorInputBatch{first, invalid}, f.sink))
			require.Zero(t, sourceEventCount(t, f, "public.uns_sample"))
			require.Zero(t, queue.accepted.Load())

			require.NoError(t, service.ProcessStandardCollectorGroup(ctx, []CollectorInputBatch{first, reconnected}, f.sink))
			require.EqualValues(t, 1, queue.accepted.Load())
			select {
			case input := <-sent:
				var payload struct{ Value float64 }
				require.NoError(t, json.Unmarshal(input, &payload))
				require.Equal(t, 7.001, payload.Value)
			case <-time.After(3 * time.Second):
				t.Fatal("first window was not published")
			}
			var stored repo.UnsSample
			require.NoError(t, f.store.UnsDB().Where("collection_id=? AND record_id=?", f.collection, point).Take(&stored).Error)
			require.JSONEq(t, `{"value":7.001}`, string(stored.Data))

			// Another envelope gets a new run ID but the same source timestamp.
			again := frame(4, "window", 8.001, at)
			require.NoError(t, service.ProcessStandardCollectorBatch(ctx, again.BatchID, again.Inputs, f.sink))
			require.EqualValues(t, 1, queue.accepted.Load())
			for i, reason := range []string{"first", "every", "change", "quality", "refresh"} {
				normal := frame(byte(i+5), reason, 8.001, at)
				require.NoError(t, service.ProcessStandardCollectorBatch(ctx, normal.BatchID, normal.Inputs, f.sink))
				require.EqualValues(t, i+2, queue.accepted.Load(), reason)
			}
			next := frame(10, "window", 8.001, at+5000)
			require.NoError(t, service.ProcessStandardCollectorBatch(ctx, next.BatchID, next.Inputs, f.sink))
			require.EqualValues(t, 7, queue.accepted.Load())
			require.EqualValues(t, 2, sourceEventCount(t, f, "public.uns_sample"))
		})
	}
}

func TestDirectOPCUAWindowExcludesOtherWorkflowActions(t *testing.T) {
	def := directOPCUAWindowFixture("history", "", "")
	require.NoError(t, def.indexPointOutput())
	plan := ExecutionPlan{ExecutionRef: ExecutionRef{EntryID: "collect"}, Definition: def, Entry: &streamexec.ProgramEntry{SourceID: "8101", ResourceRefs: def.ProgramSources[0].Resources}}
	require.True(t, directOPCUAPointWorkflow(plan))
	for _, workflow := range []string{
		`{}`,
		strings.Replace(directOPCUAWorkflow, `"opcua"`, `"tags"`, 1),
		strings.Replace(directOPCUAWorkflow, `"publish"`, `"write"`, 1),
		strings.Replace(directOPCUAWorkflow, `"path":""`, `"path":"value"`, 1),
		strings.Replace(directOPCUAWorkflow, `"actions":[`, `"actions":[{},`, 1),
		strings.Replace(directOPCUAWorkflow, `"actions":[`, `"connections":[{}],"actions":[`, 1),
		strings.Replace(directOPCUAWorkflow, `"operation":`, `"topic":{},"operation":`, 1),
	} {
		plan.Definition.Extensions["tier0Workflow"] = json.RawMessage(workflow)
		require.False(t, directOPCUAPointWorkflow(plan), workflow)
	}
}

func TestReplayedWindowRequiresMatchingSample(t *testing.T) {
	write := unsmeta.ProgramWrite{Value: unsmeta.IngestValue{RecordID: "pressure", Time: 123}}
	for _, payload := range []string{
		`{"recordId":"speed","reason":"window","sampleTime":123}`,
		`{"recordId":"pressure","reason":"window","sampleTime":124}`,
		`{"recordId":"pressure","reason":"quality","sampleTime":123}`,
		`{"value":7}`,
	} {
		require.False(t, replayedWindow(streamexec.ProgramCall{Input: json.RawMessage(payload)}, write), payload)
	}
}
