package main

// 真实子进程验证有界复用、新 VM/输入隔离、作用域分离、超时销毁及编号帧边界。
import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"backend/internal/streamexec"
	"github.com/stretchr/testify/require"
)

const pooledProgram = `module.exports=api=>{const c=api.uns.use({collectionId:"pool",access:"write"});api.stream.every({id:"tick",intervalMs:1000},ctx=>{globalThis.seen=(globalThis.seen||0)+1;c.write({recordId:"sensor",record:{seen:globalThis.seen,seq:ctx.input.seq}});});};`

func TestProgramChildIdleLifetime(t *testing.T) {
	require.Equal(t, time.Second, programChildIdleLifetime(false))
	require.Equal(t, 10*time.Second, programChildIdleLifetime(true))
}

func programPoolFixture(t *testing.T) (*programChildPool, streamexec.Exchange) {
	t.Helper()
	binary := os.Getenv("TEST_STREAM_EXECUTOR_BINARY")
	if binary == "" {
		binary = filepath.Join(t.TempDir(), "executor")
		build := exec.Command("go", "build", "-buildvcs=false", "-o", binary, ".")
		out, err := build.CombinedOutput()
		require.NoError(t, err, string(out))
	}
	request := streamexec.ProgramRequest{Code: pooledProgram, TimeoutMs: 1000, CheckOnly: true, Context: json.RawMessage(`{}`)}
	compiled, err := streamexec.ExecuteProgram(context.Background(), request, nil)
	require.NoError(t, err)
	request.CheckOnly = false
	request.EntryID = "tick"
	request.ExpectedManifest = &compiled.Manifest
	request.WorkerScope = "owner/stream/version/tick"
	request.Input = json.RawMessage(`{"seq":1}`)
	pool := newProgramChildPool(binary)
	t.Cleanup(pool.close)
	return pool, streamexec.Exchange{Kind: "program-execute", ProgramRequest: &request}
}

func TestProgramPoolReusesStatelessPureBatchAcrossRequests(t *testing.T) {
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
	sources := map[string]streamexec.ProgramSource{"sensors": {ID: "11", Resources: []string{"opcua:temperature"}}}
	compiled, err := streamexec.ExecuteProgram(context.Background(), streamexec.ProgramRequest{Code: code, TimeoutMs: 1000, CheckOnly: true, SourceAliases: sources}, nil)
	require.NoError(t, err)
	binary := os.Getenv("TEST_STREAM_EXECUTOR_BINARY")
	if binary == "" {
		binary = filepath.Join(t.TempDir(), "executor")
		build := exec.Command("go", "build", "-buildvcs=false", "-o", binary, ".")
		out, err := build.CombinedOutput()
		require.NoError(t, err, string(out))
	}
	pool := newProgramChildPool(binary)
	t.Cleanup(pool.close)
	request := streamexec.ProgramRequest{Code: code, TimeoutMs: 1000, EntryID: "collect", ExpectedManifest: &compiled.Manifest, WorkerScope: "owner/stream/version/tick", SourceAliases: sources}
	inputs := []streamexec.PureProgramBatchInput{{Input: json.RawMessage(`{"recordId":"p1","name":"sensor","sample":{"value":1},"time":1}`), Context: json.RawMessage(`{}`)}, {Input: json.RawMessage(`{"recordId":"p2","name":"sensor","sample":{"value":2},"time":2}`), Context: json.RawMessage(`{}`)}}
	first, _, err := pool.executePureBatch(context.Background(), request, inputs)
	require.NoError(t, err)
	require.Len(t, first, 2)
	pool.mu.Lock()
	require.Len(t, pool.idle, 1)
	firstPID := pool.idle[0].cmd.Process.Pid
	require.True(t, pool.idle[0].pure)
	pool.mu.Unlock()
	second, _, err := pool.executePureBatch(context.Background(), request, inputs)
	require.NoError(t, err)
	require.Len(t, second, 2)
	pool.mu.Lock()
	require.Len(t, pool.idle, 1)
	require.Equal(t, firstPID, pool.idle[0].cmd.Process.Pid)
	require.Equal(t, 4, pool.idle[0].requests)
	pool.mu.Unlock()
	for _, results := range [][]streamexec.ProgramResult{first, second} {
		for i, result := range results {
			require.Empty(t, result.Error)
			require.Len(t, result.Outputs, 1)
			require.JSONEq(t, fmt.Sprintf(`{"recordId":"p%d","mode":"upsert","record":{"name":"sensor","unit":""},"sample":{"value":%d},"time":%d}`, i+1, i+1, i+1), string(result.Outputs[0].Data))
		}
	}
}

func TestProgramPoolReplacesSessionBeforeBatchLimit(t *testing.T) {
	pool, initial := programPoolFixture(t)
	scope := streamexec.ProgramProcessScope(*initial.ProgramRequest)
	child, err := pool.acquire(scope)
	require.NoError(t, err)
	child.pure = true
	child.requests = streamexec.MaxStatelessProgramBatch - 1
	pool.release(child)
	pool.mu.Lock()
	require.Len(t, pool.idle, 1)
	oldPID := pool.idle[0].cmd.Process.Pid
	pool.mu.Unlock()
	next, err := pool.acquireBatch(scope, 2)
	require.NoError(t, err)
	require.NotEqual(t, oldPID, next.cmd.Process.Pid)
	require.Zero(t, next.requests)
	pool.discard(next)
}

func TestProgramPoolFreshVMAndBoundedLifetime(t *testing.T) {
	pool, initial := programPoolFixture(t)
	var firstPID int
	for sequence := 1; sequence <= reusableProgramRequests+1; sequence++ {
		initial.ProgramRequest.Input = json.RawMessage(fmt.Sprintf(`{"seq":%d}`, sequence))
		result := pool.exchange(context.Background(), initial, nil, nil)
		require.Empty(t, result.ProgramResult.Error)
		require.Len(t, result.ProgramResult.Outputs, 1)
		var value struct{ Record struct{ Seen, Seq int } }
		require.NoError(t, json.Unmarshal(result.ProgramResult.Outputs[0].Data, &value))
		require.Equal(t, 1, value.Record.Seen, "VM globals cannot survive a request")
		require.Equal(t, sequence, value.Record.Seq, "inputs cannot survive a request")
		pool.mu.Lock()
		allCount, idleCount, pid := len(pool.all), len(pool.idle), 0
		if idleCount > 0 {
			pid = pool.idle[0].cmd.Process.Pid
		}
		pool.mu.Unlock()
		if sequence == reusableProgramRequests {
			require.Zero(t, allCount)
		} else {
			require.Equal(t, 1, idleCount)
			if sequence == 1 {
				firstPID = pid
			} else if sequence < reusableProgramRequests {
				require.Equal(t, firstPID, pid)
			} else {
				require.NotEqual(t, firstPID, pid)
			}
		}
	}
}

func TestProgramPoolScopesIdleBudgetAndCancellation(t *testing.T) {
	pool, initial := programPoolFixture(t)
	pids := map[string]int{}
	for _, scope := range []string{"a", "b", "a", "c"} {
		initial.ProgramRequest.WorkerScope = scope
		result := pool.exchange(context.Background(), initial, nil, nil)
		require.Empty(t, result.ProgramResult.Error)
		pool.mu.Lock()
		allCount, pid := len(pool.all), 0
		if len(pool.idle) > 0 {
			pid = pool.idle[len(pool.idle)-1].cmd.Process.Pid
		}
		pool.mu.Unlock()
		require.LessOrEqual(t, allCount, 2)
		require.Greater(t, pid, 0)
		if prior, ok := pids[scope]; ok {
			require.Equal(t, prior, pid)
		} else {
			pids[scope] = pid
		}
	}
	require.NotEqual(t, pids["a"], pids["b"])
	require.Eventually(t, func() bool { pool.mu.Lock(); defer pool.mu.Unlock(); return len(pool.all) == 0 }, 3*time.Second, 10*time.Millisecond)
	initial.ProgramRequest.Code = strings.Replace(pooledProgram, "globalThis.seen=", "while(true){};globalThis.seen=", 1)
	initial.ProgramRequest.TimeoutMs = 5000
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan streamexec.Exchange, 1)
	go func() { done <- pool.exchange(ctx, initial, nil, nil) }()
	require.Eventually(t, func() bool { pool.mu.Lock(); defer pool.mu.Unlock(); return len(pool.all) == 1 }, time.Second, 5*time.Millisecond)
	cancel()
	select {
	case result := <-done:
		require.Equal(t, streamexec.ErrTimeout.Error(), result.ProgramResult.Error)
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled child did not stop")
	}
	pool.mu.Lock()
	remaining := len(pool.all)
	pool.mu.Unlock()
	require.Zero(t, remaining)
	initial.ProgramRequest.Code = pooledProgram
	initial.ProgramRequest.TimeoutMs = 1000
	require.Empty(t, pool.exchange(context.Background(), initial, nil, nil).ProgramResult.Error)
}

type sessionDiscardInput struct{ io.Writer }

func (sessionDiscardInput) Close() error { return nil }

func TestProgramPoolRejectsCrossRequestAndTrailingProtocol(t *testing.T) {
	terminal := `{"kind":"program-result","sequence":1,"programResult":{}}` + "\n"
	ready := `{"kind":"program-ready","sequence":1,"programResult":{}}` + "\n"
	for _, tc := range []struct{ name, frames string }{
		{"old-sequence", strings.Replace(terminal, "sequence\":1", "sequence\":9", 1) + ready},
		{"ready-first", ready + terminal},
		{"missing-ready", terminal},
		{"duplicate-terminal", terminal + terminal + ready},
		{"late-host-call", terminal + `{"kind":"program-call","sequence":1,"programCall":{"id":1,"kind":"checkpoint.get"}}` + "\n" + ready},
	} {
		t.Run(tc.name, func(t *testing.T) {
			child := &programChild{input: sessionDiscardInput{io.Discard}, reader: streamexec.NewExchangeReader(strings.NewReader(tc.frames))}
			_, err := runProgramSessionExchange(child, streamexec.Exchange{Kind: "program-execute", ProgramRequest: &streamexec.ProgramRequest{}}, func(streamexec.Exchange) (streamexec.Exchange, error) {
				t.Fatal("late/foreign call reached the host")
				return streamexec.Exchange{}, nil
			})
			require.Error(t, err)
		})
	}
}

func TestProgramPoolUsesCurrentHostOnEveryExecution(t *testing.T) {
	pool, initial := programPoolFixture(t)
	r := initial.ProgramRequest
	r.Code = strings.Replace(pooledProgram, `ctx=>{globalThis.seen=`, `async ctx=>{const cursor=await api.stream.checkpoint.get();globalThis.seen=`, 1)
	r.Code = strings.Replace(r.Code, `seq:ctx.input.seq`, `seq:cursor.seq`, 1)
	r.CheckOnly = true
	compiled, err := streamexec.ExecuteProgram(context.Background(), *r, nil)
	require.NoError(t, err)
	r.CheckOnly, r.ExpectedManifest = false, &compiled.Manifest
	for sequence := 1; sequence <= 3; sequence++ {
		calls := 0
		result := pool.exchange(context.Background(), initial, func(call streamexec.Exchange) (streamexec.Exchange, error) {
			calls++
			require.Equal(t, "checkpoint.get", call.ProgramCall.Kind)
			return streamexec.Exchange{Kind: "program-reply", ProgramReply: &streamexec.SourceReply{ID: call.ProgramCall.ID, Data: json.RawMessage(fmt.Sprintf(`{"seq":%d}`, sequence))}}, nil
		}, nil)
		require.Empty(t, result.ProgramResult.Error)
		require.Equal(t, 1, calls)
		var value struct{ Record struct{ Seen, Seq int } }
		require.NoError(t, json.Unmarshal(result.ProgramResult.Outputs[0].Data, &value))
		require.Equal(t, sequence, value.Record.Seq)
		require.Equal(t, 1, value.Record.Seen)
	}
}

type delayedProgramInput struct {
	io.WriteCloser
	entered chan struct{}
	release <-chan struct{}
}

func (w delayedProgramInput) Close() error {
	close(w.entered)
	<-w.release
	return w.WriteCloser.Close()
}

func TestProgramPoolRetirementPreservesPhysicalProcessBudget(t *testing.T) {
	pool, initial := programPoolFixture(t)
	for _, scope := range []string{"first", "second"} {
		initial.ProgramRequest.WorkerScope = scope
		require.Empty(t, pool.exchange(context.Background(), initial, nil, nil).ProgramResult.Error)
	}
	gate, entered := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(release)
	pool.mu.Lock()
	requireCount := len(pool.idle)
	var retiring *programChild
	if requireCount == 2 {
		retiring = pool.idle[0]
		retiring.idleTimer.Stop()
		retiring.input = delayedProgramInput{retiring.input, entered, gate}
	}
	pool.mu.Unlock()
	require.Equal(t, 2, requireCount)
	retired := make(chan struct{})
	go func() { pool.discard(retiring); close(retired) }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("retirement did not start")
	}
	initial.ProgramRequest.WorkerScope = "replacement"
	done := make(chan streamexec.Exchange, 1)
	go func() { done <- pool.exchange(context.Background(), initial, nil, nil) }()
	select {
	case <-done:
		t.Fatal("replacement started while both previous OS processes were still alive")
	case <-time.After(100 * time.Millisecond):
	}
	release()
	select {
	case <-retired:
	case <-time.After(2 * time.Second):
		t.Fatal("retiring child was not reaped")
	}
	select {
	case result := <-done:
		require.Empty(t, result.ProgramResult.Error)
	case <-time.After(2 * time.Second):
		t.Fatal("replacement did not start after retirement")
	}
}
