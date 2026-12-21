package sourcestream

import (
	"context"
	"encoding/json"
	"fmt"

	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"backend/internal/repo"
	"backend/internal/streamexec"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func fixedRecordFixture() StreamDefinition {
	code := strings.TrimSuffix(strings.ReplaceAll(opcuaFixedRecordTemplate, "\r\n", "\n"), "\n")
	def := programV2Definition(strings.Replace(code, "{{collectionId}}", `"history"`, 1))
	def.ProgramSources = []ProgramSourceBinding{{
		Alias: "points", SourceID: "9", ConfigRevision: 1,
		Resources: []string{"opcua:ns=3;s=Pressure", "opcua:ns=3;s=Flow"},
		Acquisition: map[string]json.RawMessage{
			"pointSchema": json.RawMessage("true"), "pointIdentity": json.RawMessage("true"),
			"namespaceUris": json.RawMessage(`{"3":"urn:test"}`), "method": json.RawMessage(`"poll"`),
			"samplingIntervalMs": json.RawMessage("1000"),
		},
	}}
	def.Extensions = map[string]json.RawMessage{"opcuaPointOptions": json.RawMessage(`{"sourceId":"9","points":{"[\"urn:test\",\"s=Pressure\"]":{"name":"压力"}}}`)}
	return def
}

func TestFixedOPCUARecordMatchesScript(t *testing.T) {
	def := fixedRecordFixture()
	require.NoError(t, def.indexOPCUAPointOptions())
	request := streamexec.ProgramRequest{Code: def.Script.Code, SourceAliases: def.sourceAliases(), TimeoutMs: 1000, CheckOnly: true}
	compiled, err := streamexec.ExecuteProgram(t.Context(), request, nil)
	require.NoError(t, err)
	document, err := json.Marshal(def)
	require.NoError(t, err)
	manifest, err := json.Marshal(compiled.Manifest)
	require.NoError(t, err)
	records := FixedOPCUARecords(repo.StreamVersion{Document: string(document), ProgramManifest: string(manifest)})
	require.Len(t, records, 2)
	require.Equal(t, "history", records[0].CollectionID)
	require.Equal(t, "ns=3;s=Pressure", records[0].Address)
	require.NotEqual(t, records[0].RecordID, records[1].RecordID)
	program := compileOPCUARecordProgram(def, compiled.Manifest)
	require.NotNil(t, program)
	request.ExpectedManifest = &compiled.Manifest
	request.CheckOnly = false
	request.EntryID = "collect"
	for _, tc := range []struct {
		body        string
		specializes bool
	}{
		{`{"recordId":"p","namespaceUri":"urn:test","nodeId":"ns=3;s=Pressure","good":true,"sample":{"value":0},"sampleSchema":{"type":"object"},"sampleTime":42,"name":"DCS","engineeringUnit":{"symbol":"bar"}}`, true},
		{`{"recordId":"q","namespaceUri":"urn:test","nodeId":"ns=3;s=Flow","good":false,"statusCode":"BadNotConnected","sampleSchema":{"type":"object"},"sampleTime":44}`, true},
		{`{"recordId":"p","namespaceUri":"urn:test","nodeId":"ns=3;s=Pressure","good":true,"sampleSchema":{"type":"object"}}`, false},
	} {
		request.Input = json.RawMessage(tc.body)
		request.Context = def.pointContext("9", request.Input, map[string]any{})
		js, err := streamexec.ExecuteProgram(t.Context(), request, nil)
		require.NoError(t, err)
		out, ok := program.output(request.Input)
		require.Equal(t, tc.specializes, ok)
		if ok {
			require.Len(t, js.Outputs, 1)
			require.Equal(t, js.Outputs[0].CollectionID, out.CollectionID)
			require.JSONEq(t, string(js.Outputs[0].Data), string(out.Data))
		}
	}
	for _, replacement := range [][2]string{{"context.input", "await source.read('opcua:ns=3;s=Pressure')"}, {"context.opcuaPoint?.name", "point.name"}, {`"access":"write"`, `"access":"read-write"`}, {`unset: ["current","quality"], `, ""}} {
		changed := def
		changed.Script.Code = strings.Replace(def.Script.Code, replacement[0], replacement[1], 1)
		require.NotEqual(t, def.Script.Code, changed.Script.Code)
		require.Nil(t, compileOPCUARecordProgram(changed, compiled.Manifest))
	}
	other := compiled.Manifest
	other.Entries = []streamexec.ProgramEntry{compiled.Manifest.Entries[0]}
	other.Entries[0].ResourceRefs = []string{"opcua:ns=3;s=Pressure"}
	require.Nil(t, compileOPCUARecordProgram(def, other))
}

type collectCountingExecutor struct {
	*sourceEventTestExecutor
	collect atomic.Int32
}

func (e *collectCountingExecutor) ExecuteProgram(ctx context.Context, req streamexec.ProgramRequest, host streamexec.ProgramHost) (streamexec.ProgramResult, error) {
	if req.EntryID == "collect" && !req.CheckOnly {
		e.collect.Add(1)
	}
	return e.sourceEventTestExecutor.ExecuteProgram(ctx, req, host)
}

func TestFixedOPCUARecordWindows(t *testing.T) { testFixedRecordWindows(t, fixedRecordFixture(), 3, 4) }

// The integration test uses the external package because the alarm center
// imports the Source runtime through its notification connectors.
func NewFixedRecordAlarmFixture(t *testing.T) (*Service, *repo.Store, context.Context, RawInput, string, func(RawInput) error) {
	t.Helper()
	f := sourceEventFixtureForProgram(t, programV2SourceFixture, func(collection, _, _ string) StreamDefinition {
		def := fixedRecordFixture()
		source := &def.ProgramSources[0]
		source.SourceID = "8101"
		source.Resources = []string{"opcua:ns=2;s=temp"}
		source.Acquisition["method"] = json.RawMessage(`"subscribe"`)
		source.Acquisition["namespaceUris"] = json.RawMessage(`{"2":"urn:test"}`)
		def.Extensions = nil
		def.Script.Code = strings.ReplaceAll(def.Script.Code, `"collectionId":"history"`, `"collectionId":"`+collection+`"`)
		return def
	})
	return f.service, f.store, f.ctx, f.raw, f.collection, func(raw RawInput) error { return f.service.ProcessRaw(f.ctx, raw, f.sink) }
}

func testFixedRecordWindows(t *testing.T, program StreamDefinition, windows, size int) {
	t.Helper()
	f := newSourceEventFixture(t, "return;")
	exec := &collectCountingExecutor{sourceEventTestExecutor: f.executor}
	f.service.executor = exec
	source := opcuaSource()
	source.OPCUA.NodeIDs = nil
	source.Name = "WinCC plant"
	data, err := json.Marshal(source)
	require.NoError(t, err)
	r := repo.NewSourceStreamRepo(f.ctx)
	sourceID, err := strconv.ParseInt(program.ProgramSources[0].SourceID, 10, 64)
	require.NoError(t, err)
	row, err := r.CreateSource(f.ctx, repo.Source{ID: sourceID, Name: source.Name, Protocol: string(OPCUA), Document: string(data)})
	require.NoError(t, err)
	_, err = r.ChangeSource(f.ctx, sourceID, row.Revision, func(_ *gorm.DB, item *repo.Source) error {
		item.Resources, item.DesiredState, item.Health = "[]", "enabled", "healthy"
		return nil
	})
	require.NoError(t, err)
	program.Name = "Fixed record samples"
	program.Script.Code = strings.ReplaceAll(program.Script.Code, `"collectionId":"history"`, `"collectionId":"`+f.collection+`"`)
	view, err := f.service.SaveStream(f.ctx, 0, 0, program)
	require.NoError(t, err)
	id := view["id"].(int64)
	_, err = f.service.Deploy(f.ctx, id, view["revision"].(int64), 0, 0)
	require.NoError(t, err)
	require.NoError(t, f.service.ActivateReadyProgramV2(f.ctx))
	plans, err := f.service.Plans(f.ctx)
	require.NoError(t, err)
	var plan ExecutionPlan
	for _, item := range plans {
		if item.StreamID == id {
			plan = item
			break
		}
	}
	require.Equal(t, id, plan.StreamID)
	var namespaces map[string]string
	require.NoError(t, json.Unmarshal(program.ProgramSources[0].Acquisition["namespaceUris"], &namespaces))
	selected := program.ProgramSources[0].Resources
	started := time.Now()
	makeWindow := func(batch int) []RawInput {
		inputs := make([]RawInput, size)
		for i := range inputs {
			n := batch*size + i
			inputs[i] = f.raw
			inputs[i].SourceID = sourceID
			inputs[i].Plans = []ExecutionRef{plan.ExecutionRef}
			inputs[i].MessageID = fmt.Sprintf("record-grid-%d", n)
			ref := selected[n%len(selected)]
			node := strings.TrimPrefix(ref, "opcua:")
			ns, _, _ := strings.Cut(strings.TrimPrefix(node, "ns="), ";")
			inputs[i].Input.ResourceRef = ref
			point := map[string]any{
				"recordId": fmt.Sprintf("record-%d", n), "nodeId": node, "namespaceUri": namespaces[ns], "name": "DCS",
				"sampleTime": f.raw.Input.ReceivedAt + int64(n), "sampleSchema": map[string]any{"type": "object"},
				"sample": map[string]any{"value": n}, "good": true,
			}
			if n%2 == 1 {
				point["good"] = false
				point["statusCode"] = "BadNotConnected"
				delete(point, "sample")
			}
			inputs[i].Input.Data = point
		}
		return inputs
	}
	for batch := range windows {
		inputs := makeWindow(batch)
		require.True(t, f.service.ProcessRawSampleWindow(f.ctx, inputs, f.sink), "window %d", batch)
	}
	elapsed := time.Since(started)
	require.Zero(t, exec.collect.Load())
	require.EqualValues(t, windows*size, sourceEventCount(t, f, "public.uns_sample"))
	require.EqualValues(t, windows*size, sourceEventCount(t, f, "public.uns_record"))
	require.EqualValues(t, windows*size, sourceEventCount(t, f, "public.uns_stream_commit_receipt"))
	var badCount int64
	require.NoError(t, f.store.UnsDB().Model(&repo.UnsSample{}).Where("collection_id = ? AND quality = ? AND data = '{}'::jsonb", f.collection, "BadNotConnected").Count(&badCount).Error)
	require.EqualValues(t, windows*size/2, badCount)
	require.True(t, f.service.ProcessRawSampleWindow(f.ctx, makeWindow(0), f.sink))
	require.EqualValues(t, windows*size, sourceEventCount(t, f, "public.uns_sample"))
	t.Logf("selected=%d windows=%d committed=%d elapsed=%s executor event calls=%d", len(selected), windows, windows*size, elapsed, exec.collect.Load())
}
