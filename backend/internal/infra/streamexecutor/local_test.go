package streamexecutor

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"backend/internal/domain/sourcestream"
	"backend/internal/streamexec"

	"github.com/stretchr/testify/require"
)

func localSubprocessExecutor(t *testing.T, slots int) *Local {
	t.Helper()
	_, binary := subprocessPaths(t)
	binary = buildSubprocess(t, binary)
	executor := NewLocal(binary, slots)
	require.Equal(t, slots, executor.ExecutionSlots())
	require.NoError(t, executor.Ready(context.Background()))
	return executor
}

func localProgramFixture(t *testing.T, executor *Local) streamexec.ProgramRequest {
	t.Helper()
	code := `module.exports=function(api){
		const source=api.sources.use("sensors");
		api.stream.onRequest({id:"get",request:{code:"fixture.temperature",name:"Temperature",contractVersion:"1",inputSchema:{},outputSchema:{},sideEffect:"read",idempotency:"optional",timeoutMs:30000}},async function(){return await source.read("opcua:temperature");});
	};`
	request := streamexec.ProgramRequest{
		Code:          code,
		SourceAliases: map[string]streamexec.ProgramSource{"sensors": {ID: "11", Resources: []string{"opcua:temperature"}}},
		TimeoutMs:     1000,
		CheckOnly:     true,
	}
	compiled, err := executor.ExecuteProgram(context.Background(), request, nil)
	require.NoError(t, err)
	request.CheckOnly = false
	request.EntryID = "get"
	request.Input = json.RawMessage(`{}`)
	request.Context = json.RawMessage(`{}`)
	request.ExpectedManifest = &compiled.Manifest
	return request
}

func TestLocalExecutorPureBatchUsesIsolatedVMs(t *testing.T) {
	executor := localSubprocessExecutor(t, 2)
	code := `module.exports=api=>{
		let counter=0;
		const source=api.sources.use('sensors');
		const target=api.uns.use({collectionId:'points',access:'write'});
		api.stream.onMessage({id:'collect',source,resourceRefs:['opcua:temperature']},async ctx=>{
			counter++; await target.write({recordId:'point',sample:{value:ctx.input.value,count:counter}});
		});
	};`
	request := streamexec.ProgramRequest{Code: code, SourceAliases: map[string]streamexec.ProgramSource{"sensors": {ID: "11", Resources: []string{"opcua:temperature"}}}, TimeoutMs: 1000, CheckOnly: true}
	compiled, err := executor.ExecuteProgram(context.Background(), request, nil)
	require.NoError(t, err)
	request.CheckOnly = false
	request.EntryID = "collect"
	request.ExpectedManifest = &compiled.Manifest
	request.WorkerScope = "test-pure-batch"
	requests := make([]streamexec.ProgramRequest, 3)
	for i := range requests {
		requests[i] = request
		requests[i].Input = json.RawMessage(`{"value":` + string(rune('1'+i)) + `}`)
		requests[i].Context = json.RawMessage(`{}`)
	}
	results, err := executor.ExecutePureProgramBatch(context.Background(), requests)
	require.NoError(t, err)
	require.Len(t, results, 3)
	for i, result := range results {
		require.Len(t, result.Outputs, 1)
		require.JSONEq(t, `{"recordId":"point","sample":{"value":`+string(rune('1'+i))+`,"count":1}}`, string(result.Outputs[0].Data))
	}
	manifest, err := json.Marshal(request.ExpectedManifest)
	require.NoError(t, err)
	full := results[0]
	compact := full
	compact.Manifest = streamexec.ProgramManifest{}
	require.NoError(t, validateProgramResult(request, full))
	require.NoError(t, validateCompactProgramResult(request, compact, manifest))
	compactRaw, err := json.Marshal(compact)
	require.NoError(t, err)
	emptyManifest, err := json.Marshal(streamexec.ProgramManifest{})
	require.NoError(t, err)
	require.NoError(t, validateCompactProgramResultWithEligibility(request, compact, len(compactRaw), len(emptyManifest), len(manifest), true))
	require.ErrorIs(t, validateCompactProgramResultWithEligibility(request, compact, streamexec.MaxProgramDataBytes+len(emptyManifest)-len(manifest)+1, len(emptyManifest), len(manifest), true), streamexec.ErrOutput)
	full.Data = json.RawMessage(`"` + strings.Repeat("x", streamexec.MaxProgramDataBytes) + `"`)
	compact.Data = full.Data
	require.ErrorIs(t, validateProgramResult(request, full), streamexec.ErrOutput)
	require.ErrorIs(t, validateCompactProgramResult(request, compact, manifest), streamexec.ErrOutput)
	requests[1].WorkerScope = "different"
	_, err = executor.ExecutePureProgramBatch(context.Background(), requests)
	require.ErrorIs(t, err, streamexec.ErrInput)
	requests[1] = requests[0]
	requests[1].SourceAliases = map[string]streamexec.ProgramSource{"sensors": {ID: "11", Resources: []string{"opcua:other"}}}
	_, err = executor.ExecutePureProgramBatch(context.Background(), requests)
	require.ErrorIs(t, err, streamexec.ErrInput)
}

func TestLocalCompactFirstRejectsInvalidResponses(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake executor requires a POSIX shell")
	}
	code := `module.exports = function(api) {
		const source=api.sources.use('sensors');
		const output=api.uns.use({collectionId:'points',access:'write'});
		api.stream.onMessage({id:'collect',source},async function(ctx) {
			const p=ctx.input;
			if (!p || !p.recordId || !p.sample) return;
			await output.write({recordId:p.recordId,mode:'upsert',record:{name:p.name},sample:p.sample,time:p.time});
		});
	};`
	request := streamexec.ProgramRequest{Code: code, SourceAliases: map[string]streamexec.ProgramSource{"sensors": {ID: "11", Resources: []string{"opcua:temperature"}}}, TimeoutMs: 1000, CheckOnly: true}
	compiled, err := streamexec.ExecuteProgram(context.Background(), request, nil)
	require.NoError(t, err)
	request.CheckOnly = false
	request.EntryID = "collect"
	request.ExpectedManifest = &compiled.Manifest
	request.WorkerScope = "compact-first-invalid"
	request.Input = json.RawMessage(`{"recordId":"p1","sample":{"value":1},"time":1}`)
	request.Context = json.RawMessage(`{}`)
	manifest, err := json.Marshal(request.ExpectedManifest)
	require.NoError(t, err)
	digest := fmt.Sprintf("%x", sha256.Sum256(manifest))
	for _, tc := range []struct {
		name     string
		digest   string
		manifest streamexec.ProgramManifest
	}{
		{name: "wrong digest", digest: strings.Repeat("0", 64)},
		{name: "nonempty manifest", digest: digest, manifest: compiled.Manifest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frame, err := json.Marshal(streamexec.Exchange{Kind: "program-result", Sequence: 1, ManifestDigest: tc.digest, ProgramResult: &streamexec.ProgramResult{Manifest: tc.manifest}})
			require.NoError(t, err)
			binary := filepath.Join(t.TempDir(), "fake-executor")
			require.NoError(t, os.WriteFile(binary, []byte("#!/bin/sh\nIFS= read -r input\nprintf '%s\\n' '"+string(frame)+"'\n"), 0700))
			executor := NewLocal(binary, 1)
			_, err = executor.ExecutePureProgramBatch(context.Background(), []streamexec.ProgramRequest{request})
			require.ErrorIs(t, err, streamexec.ErrOutput)
		})
	}
	t.Run("restored manifest counts toward batch limit", func(t *testing.T) {
		compiled.Manifest.Sources[0].Resources = make([]string, 10000)
		for i := range compiled.Manifest.Sources[0].Resources {
			compiled.Manifest.Sources[0].Resources[i] = fmt.Sprintf("opcua:point.%05d", i)
		}
		manifest, err := json.Marshal(request.ExpectedManifest)
		require.NoError(t, err)
		emptyManifest, err := json.Marshal(streamexec.ProgramManifest{})
		require.NoError(t, err)
		result := streamexec.ProgramResult{Data: json.RawMessage(`""`)}
		emptyResult, err := json.Marshal(result)
		require.NoError(t, err)
		padding := streamexec.MaxPureProgramBatchBytes - len(manifest) + len(emptyManifest) - len(emptyResult) + 1
		require.Positive(t, padding)
		result.Data = json.RawMessage(`"` + strings.Repeat("x", padding) + `"`)
		encoded, err := json.Marshal(result)
		require.NoError(t, err)
		require.LessOrEqual(t, len(encoded), streamexec.MaxPureProgramBatchBytes)
		require.Greater(t, len(encoded)-len(emptyManifest)+len(manifest), streamexec.MaxPureProgramBatchBytes)
		frame, err := json.Marshal(streamexec.Exchange{Kind: "program-result", Sequence: 1, ManifestDigest: fmt.Sprintf("%x", sha256.Sum256(manifest)), ProgramResult: &result})
		require.NoError(t, err)
		binary := filepath.Join(t.TempDir(), "fake-executor")
		require.NoError(t, os.WriteFile(binary, []byte("#!/bin/sh\nIFS= read -r input\nprintf '%s\\n' '"+string(frame)+"'\n"), 0700))
		executor := NewLocal(binary, 1)
		_, err = executor.ExecutePureProgramBatch(context.Background(), []streamexec.ProgramRequest{request})
		require.ErrorIs(t, err, streamexec.ErrInput)
	})
}

func TestLocalStatelessBatchMatchesFreshExecutions(t *testing.T) {
	executor := localSubprocessExecutor(t, 1)
	code := `module.exports = function(api) {
		const source=api.sources.use('sensors');
		const output=api.uns.use({collectionId:'points',access:'write'});
		api.stream.onMessage({id:'collect',source},async function(ctx) {
			const p=ctx.input;
			if (!p || !p.recordId || !p.sample) return;
			await output.write({recordId:p.recordId,mode:'upsert',record:{name:p.name,unit:p.unit?.symbol||''},sample:p.sample,time:p.time});
		});
	};`
	require.True(t, streamexec.StatelessSourceProgram(code))
	request := streamexec.ProgramRequest{Code: code, SourceAliases: map[string]streamexec.ProgramSource{"sensors": {ID: "11", Resources: []string{"opcua:temperature"}}}, TimeoutMs: 1000, CheckOnly: true}
	compiled, err := executor.ExecuteProgram(context.Background(), request, nil)
	require.NoError(t, err)
	request.CheckOnly, request.EntryID, request.ExpectedManifest, request.WorkerScope = false, "collect", &compiled.Manifest, "stateless-test"
	missingManifest := request
	missingManifest.ExpectedManifest = nil
	_, err = executor.ExecutePureProgramBatch(context.Background(), []streamexec.ProgramRequest{missingManifest})
	require.ErrorIs(t, err, streamexec.ErrInput)
	inputs := []string{
		`{"recordId":"p1","name":"sensor","sample":{"value":1},"time":1}`,
		`{"recordId":"p2","name":"传感器","unit":{"symbol":"°C"},"sample":{"value":2},"time":2}`,
		`{}`, `null`, `{"recordId":"p3","sample":null}`,
		`{"recordId":"p4","sample":{"value":0},"time":4}`,
	}
	requests := make([]streamexec.ProgramRequest, len(inputs))
	for i := range requests {
		requests[i] = request
		requests[i].Input = json.RawMessage(inputs[i])
		requests[i].Context = json.RawMessage(`{}`)
	}
	expected := make([]streamexec.ProgramResult, len(requests))
	for i := range requests {
		expected[i], err = executor.ExecuteProgram(context.Background(), requests[i], nil)
		require.NoError(t, err)
	}
	actual, err := executor.ExecutePureProgramBatch(context.Background(), requests)
	require.NoError(t, err)
	require.Len(t, actual, len(expected))
	for i := range expected {
		require.Equal(t, expected[i].Outputs, actual[i].Outputs)
		require.Equal(t, expected[i].Manifest, actual[i].Manifest)
		require.Equal(t, expected[i].Data, actual[i].Data)
	}
	require.Equal(t, streamexec.MaxStatelessProgramBatch, executor.PureProgramBatchLimit(code))
	many := make([]streamexec.ProgramRequest, streamexec.MaxStatelessProgramBatch)
	for i := range many {
		many[i] = requests[0]
	}
	actual, err = executor.ExecutePureProgramBatch(context.Background(), many)
	require.NoError(t, err)
	require.Len(t, actual, len(many))
	for i := range actual {
		require.Equal(t, expected[0].Outputs, actual[i].Outputs)
	}
	_, err = executor.ExecutePureProgramBatch(context.Background(), append(many, requests[0]))
	require.ErrorIs(t, err, streamexec.ErrInput)
	requests[2].Input = json.RawMessage(`{invalid`)
	_, err = executor.ExecutePureProgramBatch(context.Background(), requests)
	require.ErrorIs(t, err, streamexec.ErrInput)
	require.Empty(t, executor.slots)
}

func TestLocalStatelessBatchCapturesDeferredMQTT(t *testing.T) {
	executor := localSubprocessExecutor(t, 1)
	code := `module.exports = function(api) {
		const source=api.sources.use('sensors');
		const mqtt=api.sources.use('mqttout');
		const output=api.uns.use({collectionId:'points',access:'write'});
		api.stream.onMessage({id:'collect',source},async function(ctx) {
			const p=ctx.input;
			await output.write({recordId:p.recordId,sample:{value:p.value}});
			await mqtt.publish('mqtt:factory/data',{value:p.value});
		});
	};`
	aliases := map[string]streamexec.ProgramSource{
		"sensors": {ID: "11", Resources: []string{"opcua:temperature"}},
		"mqttout": {ID: "12", Resources: []string{"mqtt:factory/data"}},
	}
	request := streamexec.ProgramRequest{Code: code, SourceAliases: aliases, TimeoutMs: 1000, CheckOnly: true}
	compiled, err := executor.ExecuteProgram(context.Background(), request, nil)
	require.NoError(t, err)
	request.CheckOnly, request.EntryID, request.ExpectedManifest, request.WorkerScope = false, "collect", &compiled.Manifest, "deferred-mqtt-test"
	request.DeferredMQTTSources = map[string]streamexec.ProgramSource{"mqttout": aliases["mqttout"]}
	inputs := []string{`{"recordId":"p1","value":1}`, `{"recordId":"p2","value":2}`}
	requests := make([]streamexec.ProgramRequest, len(inputs))
	for i := range requests {
		requests[i] = request
		requests[i].Input = json.RawMessage(inputs[i])
		requests[i].Context = json.RawMessage(`{}`)
	}
	results, err := executor.ExecutePureProgramBatch(context.Background(), requests)
	require.NoError(t, err)
	require.Len(t, results, len(inputs))
	for i, result := range results {
		require.Len(t, result.Outputs, 1)
		require.Len(t, result.DeferredPublishes, 1)
		require.Equal(t, "source.publish", result.DeferredPublishes[0].Kind)
		require.Equal(t, "12", result.DeferredPublishes[0].SourceID)
		require.Equal(t, "mqtt:factory/data", result.DeferredPublishes[0].ResourceRef)
		require.JSONEq(t, `{"value":`+string(rune('1'+i))+`}`, string(result.DeferredPublishes[0].Input))
	}
	forged := results[0]
	forged.DeferredPublishes = append([]streamexec.ProgramCall(nil), forged.DeferredPublishes...)
	forged.DeferredPublishes[0].ResourceRef = "mqtt:factory/other"
	require.ErrorIs(t, validateProgramResult(request, forged), streamexec.ErrOutput)
	withoutPermission := request
	withoutPermission.DeferredMQTTSources = nil
	require.ErrorIs(t, validateProgramResult(withoutPermission, results[0]), streamexec.ErrOutput)
	ordinary := request
	ordinary.Input, ordinary.Context = requests[0].Input, requests[0].Context
	_, err = executor.ExecuteProgram(context.Background(), ordinary, func(context.Context, streamexec.ProgramCall) (json.RawMessage, error) {
		t.Fatal("ordinary execution must not use the deferred allowlist")
		return nil, nil
	})
	require.Error(t, err)
	observed := request
	observed.Code = strings.Replace(code, "await mqtt.publish(", "const receipt = await mqtt.publish(", 1)
	_, err = executor.ExecutePureProgramBatch(context.Background(), []streamexec.ProgramRequest{observed})
	require.ErrorIs(t, err, streamexec.ErrInput)
	requests[1].DeferredMQTTSources = nil
	_, err = executor.ExecutePureProgramBatch(context.Background(), requests)
	require.ErrorIs(t, err, streamexec.ErrInput)
	large := make([]streamexec.ProgramRequest, streamexec.MaxStatelessProgramBatch)
	for i := range large {
		large[i] = request
		large[i].Input = json.RawMessage(`{"recordId":"p","value":1,"padding":"` + strings.Repeat("x", 4096) + `"}`)
		large[i].Context = json.RawMessage(`{}`)
	}
	large[0].Input = json.RawMessage(`null`)
	bounded, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err = executor.ExecutePureProgramBatch(bounded, large)
	require.ErrorIs(t, err, streamexec.ErrInput)
	require.NoError(t, bounded.Err(), "a failed child must not leave the pipelined writer blocked")
	require.Empty(t, executor.slots)
}

func TestLocalPureBatchRejectsHostCalls(t *testing.T) {
	executor := localSubprocessExecutor(t, 1)
	request := streamexec.ProgramRequest{
		Code:          `module.exports=api=>{const source=api.sources.use('sensors');api.stream.onMessage({id:'collect',source,resourceRefs:['opcua:temperature']},async ctx=>{await source.read('opcua:temperature')})}`,
		SourceAliases: map[string]streamexec.ProgramSource{"sensors": {ID: "11", Resources: []string{"opcua:temperature"}}},
		TimeoutMs:     1000, CheckOnly: true,
	}
	compiled, err := executor.ExecuteProgram(context.Background(), request, nil)
	require.NoError(t, err)
	request.CheckOnly = false
	request.EntryID = "collect"
	request.ExpectedManifest = &compiled.Manifest
	request.WorkerScope = "test-no-host-effects"
	request.Input = json.RawMessage(`{}`)
	request.Context = json.RawMessage(`{}`)
	_, err = executor.ExecutePureProgramBatch(context.Background(), []streamexec.ProgramRequest{request})
	require.ErrorIs(t, err, streamexec.ErrInput)
	require.Empty(t, executor.slots)
}

func TestLocalExecutorSubprocess(t *testing.T) {
	ctx := context.Background()
	executor := localSubprocessExecutor(t, 2)

	require.NoError(t, executor.Check(ctx, sourcestream.ScriptDefinition{Code: "return {data:input,drop:false};", TimeoutMs: 1000}))
	require.ErrorIs(t, executor.Check(ctx, sourcestream.ScriptDefinition{Code: "return {", TimeoutMs: 1000}), streamexec.ErrSyntax)
	_, err := executor.ExecuteProgram(ctx, streamexec.ProgramRequest{Code: "module.exports=api=>{", TimeoutMs: 1000, CheckOnly: true}, nil)
	require.ErrorIs(t, err, streamexec.ErrSyntax)

	request := localProgramFixture(t, executor)
	request.TimeoutMs = 1000
	calls := atomic.Int32{}
	result, err := executor.ExecuteProgram(ctx, request, func(_ context.Context, call streamexec.ProgramCall) (json.RawMessage, error) {
		calls.Add(1)
		require.Equal(t, "opcua:temperature", call.ResourceRef)
		return json.RawMessage(`{"value":42}`), nil
	})
	require.NoError(t, err)
	require.EqualValues(t, 1, calls.Load())
	require.JSONEq(t, `{"value":42}`, string(result.Data))

	legacy, err := executor.TransformWithLegacySources(ctx, sourcestream.ScriptDefinition{
		Code: `return {data:await sources.get("device").read({timeoutMs:500}),drop:false};`, TimeoutMs: 1000,
	}, nil, nil, []string{"device"}, func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(`{"legacy":true}`), nil
	})
	require.NoError(t, err)
	require.Equal(t, map[string]any{"legacy": true}, legacy.Data)

	controlled, err := executor.TransformWithSources(ctx, sourcestream.ScriptDefinition{
		Code: `return {data:await sources.get("device").read("opcua:temperature"),drop:false};`, TimeoutMs: 1000,
	}, nil, nil, []streamexec.SourceGrant{{Alias: "device", SourceID: 11, ConfigRevision: 1, ReadResources: []string{"opcua:temperature"}}}, func(_ context.Context, call streamexec.SourceCall) (json.RawMessage, error) {
		require.Equal(t, "opcua:temperature", call.ResourceRef)
		return json.RawMessage(`{"controlled":true}`), nil
	})
	require.NoError(t, err)
	require.Equal(t, map[string]any{"controlled": true}, controlled.Data)

	transformed, err := executor.Transform(ctx, sourcestream.ScriptDefinition{Code: "return {data:input,drop:false};", TimeoutMs: 1000}, map[string]any{"value": 7}, nil)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"value": float64(7)}, transformed.Data)
}

func TestLocalExecutorTimeoutKillsChild(t *testing.T) {
	executor := localSubprocessExecutor(t, 1)
	request := localProgramFixture(t, executor)
	request.TimeoutMs = 100
	started := make(chan struct{})
	_, err := executor.ExecuteProgram(context.Background(), request, func(ctx context.Context, _ streamexec.ProgramCall) (json.RawMessage, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("program did not reach its host callback")
	}
	require.ErrorIs(t, err, sourcestream.ErrUnknownResult)
	require.ErrorIs(t, err, streamexec.ErrTimeout)
	require.Empty(t, executor.slots, "timed out child must release local capacity")

	request.TimeoutMs = 1000
	_, err = executor.ExecuteProgram(context.Background(), request, func(context.Context, streamexec.ProgramCall) (json.RawMessage, error) {
		return json.RawMessage(`{"recovered":true}`), nil
	})
	require.NoError(t, err)
}

func TestLocalExecutorSelfReportedTimeoutIsClean(t *testing.T) {
	executor := localSubprocessExecutor(t, 1)
	_, err := executor.ExecuteProgram(context.Background(), streamexec.ProgramRequest{
		Code: "module.exports=function(){while(true){}};", TimeoutMs: 100, CheckOnly: true,
	}, nil)
	require.ErrorIs(t, err, streamexec.ErrTimeout)
	require.NotErrorIs(t, err, sourcestream.ErrUnknownResult)
	require.Empty(t, executor.slots, "timed out child must release local capacity")
}

func TestLocalExecutorAdmissionWaitsWithoutSpendingExecutionBudget(t *testing.T) {
	executor := localSubprocessExecutor(t, 2)
	request := localProgramFixture(t, executor)
	request.TimeoutMs = 1000
	started := make(chan int32, 3)
	releaseFirst := make(chan struct{})
	releaseThird := make(chan struct{})
	var releaseFirstOnce, releaseThirdOnce sync.Once
	releaseFirstNow := func() { releaseFirstOnce.Do(func() { close(releaseFirst) }) }
	releaseThirdNow := func() { releaseThirdOnce.Do(func() { close(releaseThird) }) }
	t.Cleanup(releaseFirstNow)
	t.Cleanup(releaseThirdNow)
	callCount := atomic.Int32{}
	host := func(ctx context.Context, _ streamexec.ProgramCall) (json.RawMessage, error) {
		call := callCount.Add(1)
		started <- call
		release := releaseFirst
		if call == 3 {
			release = releaseThird
		}
		select {
		case <-release:
			return json.RawMessage(`{"value":1}`), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	results := make(chan error, 3)
	for range 2 {
		go func() {
			_, err := executor.ExecuteProgram(context.Background(), request, host)
			results <- err
		}()
	}
	for range 2 {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("first two executions did not occupy their slots")
		}
	}
	go func() {
		_, err := executor.ExecuteProgram(context.Background(), request, host)
		results <- err
	}()
	select {
	case call := <-started:
		t.Fatalf("queued execution entered host before a slot was released: call %d", call)
	case <-time.After(100 * time.Millisecond):
	}
	time.Sleep(650 * time.Millisecond)
	releaseFirstNow()
	select {
	case call := <-started:
		require.EqualValues(t, 3, call)
	case <-time.After(5 * time.Second):
		t.Fatal("queued execution did not start after slot release")
	}
	time.Sleep(650 * time.Millisecond)
	releaseThirdNow()
	for range 3 {
		require.NoError(t, <-results)
	}
	require.Empty(t, executor.slots)
}

func TestLocalExecutorMalformedFrameIsUnknown(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture requires Unix process semantics")
	}
	binary := filepath.Join(t.TempDir(), "bad-executor")
	require.NoError(t, os.WriteFile(binary, []byte("#!/bin/sh\nprintf '{broken}\\n'\n"), 0o755))
	executor := NewLocal(binary, 1)
	require.NoError(t, executor.Ready(context.Background()))
	_, err := executor.ExecuteProgram(context.Background(), streamexec.ProgramRequest{
		Code: "module.exports=()=>{};", TimeoutMs: 1000, CheckOnly: true,
	}, nil)
	require.ErrorIs(t, err, sourcestream.ErrUnknownResult)
}

func TestLocalExecutorReadyRequiresAbsoluteExecutable(t *testing.T) {
	ctx := context.Background()
	err := NewLocal("relative/stream-executor", 1).Ready(ctx)
	require.ErrorIs(t, err, sourcestream.ErrUnavailable)

	nonExecutable := filepath.Join(t.TempDir(), "stream-executor")
	require.NoError(t, os.WriteFile(nonExecutable, []byte("not executable"), 0o600))
	require.ErrorIs(t, NewLocal(nonExecutable, 1).Ready(ctx), sourcestream.ErrUnavailable)
}

func TestLocalExecutorSlotCountIsBounded(t *testing.T) {
	require.Equal(t, 8, NewLocal("/app/stream-executor", 0).ExecutionSlots())
	require.Equal(t, 64, NewLocal("/app/stream-executor", 128).ExecutionSlots())
}

func TestLocalExecutorRejectsExcessWaiters(t *testing.T) {
	executor := NewLocal("/app/stream-executor", 1)
	release, err := executor.acquireExecution(context.Background())
	require.NoError(t, err)
	defer release()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	results := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := executor.acquireExecution(ctx)
			results <- err
		}()
	}
	require.Eventually(t, func() bool { return len(executor.admission) == 3 }, time.Second, time.Millisecond)
	_, err = executor.acquireExecution(ctx)
	require.ErrorIs(t, err, sourcestream.ErrUnavailable)
	cancel()
	for range 2 {
		require.ErrorIs(t, <-results, context.Canceled)
	}
	require.Len(t, executor.admission, 1)
}

func TestLocalExecutorOperationContextCancellation(t *testing.T) {
	executor := localSubprocessExecutor(t, 1)
	request := localProgramFixture(t, executor)
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		_, err := executor.ExecuteProgram(ctx, request, func(callCtx context.Context, _ streamexec.ProgramCall) (json.RawMessage, error) {
			close(started)
			<-callCtx.Done()
			return nil, callCtx.Err()
		})
		result <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("program did not reach its host callback")
	}
	cancel()
	err := <-result
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, err, sourcestream.ErrUnknownResult)
}

func TestLocalExecutorKnownProgramErrorsStayTyped(t *testing.T) {
	require.ErrorIs(t, programResultError(streamexec.ErrSyntax.Error()), streamexec.ErrSyntax)
	require.ErrorIs(t, programResultError(streamexec.ErrSourceDenied.Error()), streamexec.ErrSourceDenied)
	require.ErrorIs(t, programResultError(strings.Repeat("private", 10)), streamexec.ErrExecution)
}
