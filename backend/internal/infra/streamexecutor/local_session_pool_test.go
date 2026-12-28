package streamexecutor

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"backend/internal/domain/sourcestream"
	"backend/internal/streamexec"
	"github.com/stretchr/testify/require"
)

func localExecutorWithPIDLog(t *testing.T, slots int) (*Local, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("PID wrapper fixture requires a POSIX shell")
	}
	_, binary := subprocessPaths(t)
	binary = buildSubprocess(t, binary)
	pidFile := filepath.Join(t.TempDir(), "child-pids")
	wrapper := filepath.Join(t.TempDir(), "stream-executor-wrapper")
	script := fmt.Sprintf("#!/bin/sh\necho $$ >> %q\nexec %q \"$@\"\n", pidFile, binary)
	require.NoError(t, os.WriteFile(wrapper, []byte(script), 0o700))
	executor := NewLocal(wrapper, slots)
	require.NoError(t, executor.Ready(context.Background()))
	return executor, pidFile
}

func loggedPIDs(t *testing.T, path string) []int {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var pids []int
	for _, line := range strings.Fields(string(data)) {
		pid, err := strconv.Atoi(line)
		require.NoError(t, err)
		pids = append(pids, pid)
	}
	return pids
}

func clearLoggedPIDs(t *testing.T, path string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, nil, 0o600))
}

func localReusableProgramFixture(t *testing.T, executor *Local) streamexec.ProgramRequest {
	t.Helper()
	request := streamexec.ProgramRequest{
		Code: `module.exports=function(api){
			const source=api.sources.use("sensors");
			api.stream.onMessage({id:"collect",source,resourceRefs:["opcua:temperature"]},async function(){
				return await source.read("opcua:temperature");
			});
		};`,
		SourceAliases: map[string]streamexec.ProgramSource{"sensors": {ID: "11", Resources: []string{"opcua:temperature"}}},
		TimeoutMs:     1000,
		CheckOnly:     true,
	}
	compiled, err := executor.ExecuteProgram(context.Background(), request, nil)
	require.NoError(t, err)
	request.CheckOnly = false
	request.EntryID = "collect"
	request.Input = json.RawMessage(`{}`)
	request.Context = json.RawMessage(`{}`)
	request.ExpectedManifest = &compiled.Manifest
	return request
}

func idleLocalSessions(t *testing.T, executor *Local) []*localProgramSession {
	t.Helper()
	executor.sessions.mu.Lock()
	defer executor.sessions.mu.Unlock()
	return append([]*localProgramSession(nil), executor.sessions.idle...)
}

func idleLocalSession(t *testing.T, executor *Local) *localProgramSession {
	t.Helper()
	sessions := idleLocalSessions(t, executor)
	if len(sessions) == 0 {
		return nil
	}
	return sessions[0]
}

func idleLocalSessionByScope(t *testing.T, executor *Local, scope string) *localProgramSession {
	t.Helper()
	for _, session := range idleLocalSessions(t, executor) {
		if session.scope == scope {
			return session
		}
	}
	return nil
}

func idleLocalScopes(t *testing.T, executor *Local) []string {
	t.Helper()
	sessions := idleLocalSessions(t, executor)
	scopes := make([]string, len(sessions))
	for i, session := range sessions {
		scopes[i] = session.scope
	}
	return scopes
}

func TestLocalProgramSessionReuseKeepsFreshVMPerRequest(t *testing.T) {
	executor, pidFile := localExecutorWithPIDLog(t, 1)
	request := localReusableProgramFixture(t, executor)
	request.WorkerScope = "local-session-same-scope"
	request.CaptureLogs = true
	request.Code = "globalThis.requestCounter=(globalThis.requestCounter||0)+1;\n" + strings.Replace(
		request.Code,
		`return await source.read("opcua:temperature");`,
		`api.log.info("request-"+globalThis.requestCounter); return {counter:globalThis.requestCounter,value:await source.read("opcua:temperature")};`,
		1,
	)
	clearLoggedPIDs(t, pidFile)
	host := func(context.Context, streamexec.ProgramCall) (json.RawMessage, error) {
		return json.RawMessage(`{"value":7}`), nil
	}

	first, err := executor.ExecuteProgram(context.Background(), request, host)
	require.NoError(t, err)
	require.JSONEq(t, `{"counter":1,"value":{"value":7}}`, string(first.Data))
	require.Equal(t, []streamexec.Log{{Level: "info", Message: "request-1"}}, first.Logs)
	firstSession := idleLocalSession(t, executor)
	require.NotNil(t, firstSession)
	require.Equal(t, 1, firstSession.requests)

	second, err := executor.ExecuteProgram(context.Background(), request, host)
	require.NoError(t, err)
	require.JSONEq(t, `{"counter":1,"value":{"value":7}}`, string(second.Data), "each execution must construct a new Goja VM")
	require.Equal(t, []streamexec.Log{{Level: "info", Message: "request-1"}}, second.Logs)
	secondSession := idleLocalSession(t, executor)
	require.Same(t, firstSession, secondSession, "same frozen scope should borrow the existing child")
	require.Equal(t, 2, secondSession.requests, "program sequence must advance across requests")
	require.Len(t, loggedPIDs(t, pidFile), 1, "same-scope requests should spawn one process")
}

func TestLocalProgramSessionsDoNotCrossFrozenScopesOrCheckOnly(t *testing.T) {
	executor, pidFile := localExecutorWithPIDLog(t, 1)
	request := localReusableProgramFixture(t, executor)
	request.WorkerScope = "local-session-scope-a"
	clearLoggedPIDs(t, pidFile)
	host := func(context.Context, streamexec.ProgramCall) (json.RawMessage, error) {
		return json.RawMessage(`{"value":1}`), nil
	}
	_, err := executor.ExecuteProgram(context.Background(), request, host)
	require.NoError(t, err)
	firstSession := idleLocalSession(t, executor)
	require.NotNil(t, firstSession)

	checkOnly := request
	checkOnly.CheckOnly = true
	checkOnly.ExpectedManifest = nil
	checkOnly.WorkerScope = "local-session-scope-a"
	_, err = executor.ExecuteProgram(context.Background(), checkOnly, nil)
	require.NoError(t, err)
	require.Same(t, firstSession, idleLocalSession(t, executor), "CheckOnly must not acquire or replace a pooled session")
	require.Len(t, loggedPIDs(t, pidFile), 2, "CheckOnly should use a separate single-use child")

	unscoped := request
	unscoped.WorkerScope = ""
	_, err = executor.ExecuteProgram(context.Background(), unscoped, host)
	require.NoError(t, err)
	require.Same(t, firstSession, idleLocalSession(t, executor), "unscoped requests must not borrow or replace pooled sessions")
	require.Len(t, loggedPIDs(t, pidFile), 3, "unscoped requests should use a separate single-use child")

	request.WorkerScope = "local-session-scope-b"
	_, err = executor.ExecuteProgram(context.Background(), request, host)
	require.NoError(t, err)
	secondSession := idleLocalSession(t, executor)
	require.NotNil(t, secondSession)
	require.NotSame(t, firstSession, secondSession, "different frozen scopes must use distinct children")
	require.Equal(t, firstSession.scope, streamexec.ProgramProcessScope(func() streamexec.ProgramRequest {
		previous := request
		previous.WorkerScope = "local-session-scope-a"
		return previous
	}()))
	require.Len(t, loggedPIDs(t, pidFile), 4)
}

func TestLocalProgramSessionTimeoutKillsChildBeforeNextRequest(t *testing.T) {
	executor, pidFile := localExecutorWithPIDLog(t, 1)
	request := localReusableProgramFixture(t, executor)
	request.WorkerScope = "local-session-timeout"
	request.TimeoutMs = 100
	clearLoggedPIDs(t, pidFile)
	started := make(chan struct{})
	_, err := executor.ExecuteProgram(context.Background(), request, func(ctx context.Context, _ streamexec.ProgramCall) (json.RawMessage, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed execution did not reach the host callback")
	}
	require.ErrorIs(t, err, sourcestream.ErrUnknownResult)
	require.ErrorIs(t, err, streamexec.ErrTimeout)
	require.Zero(t, executor.sessions.idleCount(), "timed-out sessions must never enter the pool")
	failedPID := loggedPIDs(t, pidFile)
	require.Len(t, failedPID, 1)

	result, err := executor.ExecuteProgram(context.Background(), request, func(context.Context, streamexec.ProgramCall) (json.RawMessage, error) {
		return json.RawMessage(`{"recovered":true}`), nil
	})
	require.NoError(t, err)
	require.NotEmpty(t, result.Data)
	pids := loggedPIDs(t, pidFile)
	require.Len(t, pids, 2, "the next request must start a clean process instead of reusing a timed-out child")
	require.NotEqual(t, failedPID[0], pids[1])
}

func TestLocalProgramSessionRotatesAtMaximumRequestCount(t *testing.T) {
	executor, pidFile := localExecutorWithPIDLog(t, 1)
	request := localReusableProgramFixture(t, executor)
	request.WorkerScope = "local-session-request-limit"
	clearLoggedPIDs(t, pidFile)
	host := func(context.Context, streamexec.ProgramCall) (json.RawMessage, error) {
		return json.RawMessage(`{"value":1}`), nil
	}
	for i := 0; i < streamexec.MaxProgramSessionRequests+1; i++ {
		_, err := executor.ExecuteProgram(context.Background(), request, host)
		require.NoError(t, err, "execution %d", i+1)
		if i < streamexec.MaxProgramSessionRequests-1 {
			session := idleLocalSession(t, executor)
			require.NotNil(t, session)
			require.Equal(t, i+1, session.requests)
		} else if i == streamexec.MaxProgramSessionRequests-1 {
			require.Zero(t, executor.sessions.idleCount(), "the child at the maximum request count must be retired")
		}
	}
	pids := loggedPIDs(t, pidFile)
	require.Len(t, pids, 2)
	require.NotEqual(t, pids[0], pids[1], "the request after the maximum must start a fresh process")
}

func TestLocalProgramSessionIdleProcessIsReapedBeforeReuse(t *testing.T) {
	executor, pidFile := localExecutorWithPIDLog(t, 1)
	request := localReusableProgramFixture(t, executor)
	request.WorkerScope = "local-session-idle-expiry"
	clearLoggedPIDs(t, pidFile)
	host := func(context.Context, streamexec.ProgramCall) (json.RawMessage, error) {
		return json.RawMessage(`{"value":1}`), nil
	}
	_, err := executor.ExecuteProgram(context.Background(), request, host)
	require.NoError(t, err)
	first := idleLocalSession(t, executor)
	require.NotNil(t, first)
	firstPID := loggedPIDs(t, pidFile)[0]

	require.Eventually(t, func() bool {
		return executor.sessions.idleCount() == 0
	}, 3*time.Second, 10*time.Millisecond, "expired idle children must be reaped")
	_, err = executor.ExecuteProgram(context.Background(), request, host)
	require.NoError(t, err)
	pids := loggedPIDs(t, pidFile)
	require.Len(t, pids, 2)
	require.NotEqual(t, firstPID, pids[1], "an expired process must not be borrowed again")
}

func TestLocalProgramScriptErrorDoesNotReuseSession(t *testing.T) {
	executor, pidFile := localExecutorWithPIDLog(t, 1)
	request := localReusableProgramFixture(t, executor)
	request.WorkerScope = "local-session-script-error"
	clearLoggedPIDs(t, pidFile)
	_, err := executor.ExecuteProgram(context.Background(), request, func(context.Context, streamexec.ProgramCall) (json.RawMessage, error) {
		return nil, streamexec.ErrSourceCall
	})
	require.Error(t, err)
	require.Zero(t, executor.sessions.idleCount(), "errored sessions must not enter the pool")
	_, err = executor.ExecuteProgram(context.Background(), request, func(context.Context, streamexec.ProgramCall) (json.RawMessage, error) {
		return json.RawMessage(`{"value":1}`), nil
	})
	require.NoError(t, err)
	require.Len(t, loggedPIDs(t, pidFile), 2)
}

func TestLocalProgramSessionsAlternateAcrossScopesWithoutRespawning(t *testing.T) {
	executor, pidFile := localExecutorWithPIDLog(t, 2)
	requestA := localReusableProgramFixture(t, executor)
	requestA.WorkerScope = "local-session-alternate-a"
	requestB := requestA
	requestB.WorkerScope = "local-session-alternate-b"
	clearLoggedPIDs(t, pidFile)
	host := func(context.Context, streamexec.ProgramCall) (json.RawMessage, error) {
		return json.RawMessage(`{"value":1}`), nil
	}

	_, err := executor.ExecuteProgram(context.Background(), requestA, host)
	require.NoError(t, err)
	sessionA := idleLocalSessionByScope(t, executor, streamexec.ProgramProcessScope(requestA))
	require.NotNil(t, sessionA)
	_, err = executor.ExecuteProgram(context.Background(), requestB, host)
	require.NoError(t, err)
	sessionB := idleLocalSessionByScope(t, executor, streamexec.ProgramProcessScope(requestB))
	require.NotNil(t, sessionB)

	for _, request := range []streamexec.ProgramRequest{requestA, requestB} {
		_, err = executor.ExecuteProgram(context.Background(), request, host)
		require.NoError(t, err)
	}
	require.Same(t, sessionA, idleLocalSessionByScope(t, executor, sessionA.scope))
	require.Same(t, sessionB, idleLocalSessionByScope(t, executor, sessionB.scope))
	require.Equal(t, 2, sessionA.requests)
	require.Equal(t, 2, sessionB.requests)
	require.Len(t, loggedPIDs(t, pidFile), 2, "A/B/A/B should reuse both frozen-scope processes")
	require.Len(t, idleLocalSessions(t, executor), 2)
}

func TestLocalProgramSessionEvictsOnlyLeastRecentlyUsedAtCapacity(t *testing.T) {
	executor, pidFile := localExecutorWithPIDLog(t, 2)
	requestA := localReusableProgramFixture(t, executor)
	requestA.WorkerScope = "local-session-cap-a"
	requestB := requestA
	requestB.WorkerScope = "local-session-cap-b"
	requestC := requestA
	requestC.WorkerScope = "local-session-cap-c"
	clearLoggedPIDs(t, pidFile)
	host := func(context.Context, streamexec.ProgramCall) (json.RawMessage, error) {
		return json.RawMessage(`{"value":1}`), nil
	}
	run := func(request streamexec.ProgramRequest) {
		t.Helper()
		_, err := executor.ExecuteProgram(context.Background(), request, host)
		require.NoError(t, err)
	}

	run(requestA)
	sessionA := idleLocalSessionByScope(t, executor, streamexec.ProgramProcessScope(requestA))
	run(requestB)
	sessionB := idleLocalSessionByScope(t, executor, streamexec.ProgramProcessScope(requestB))
	require.Len(t, idleLocalSessions(t, executor), 2)
	run(requestC)
	require.ElementsMatch(t, []string{
		streamexec.ProgramProcessScope(requestB),
		streamexec.ProgramProcessScope(requestC),
	}, idleLocalScopes(t, executor), "adding C at capacity evicts only least-recently-used A")
	require.Len(t, loggedPIDs(t, pidFile), 3)

	run(requestB)
	require.Same(t, sessionB, idleLocalSessionByScope(t, executor, sessionB.scope), "B remains reusable after C arrives")
	run(requestA)
	require.NotSame(t, sessionA, idleLocalSessionByScope(t, executor, streamexec.ProgramProcessScope(requestA)), "evicted A must start a new process")
	require.Same(t, sessionB, idleLocalSessionByScope(t, executor, sessionB.scope), "the newer B session survives the next LRU eviction")
	require.ElementsMatch(t, []string{
		streamexec.ProgramProcessScope(requestB),
		streamexec.ProgramProcessScope(requestA),
	}, idleLocalScopes(t, executor))
	pids := loggedPIDs(t, pidFile)
	require.Len(t, pids, 4)
	require.NotEqual(t, pids[0], pids[3])
}

func TestLocalProgramSessionIdleLimitTracksSlotsWithHardCap(t *testing.T) {
	require.Equal(t, 1, NewLocal("/app/stream-executor", 1).sessions.maxIdle)
	require.Equal(t, 2, NewLocal("/app/stream-executor", 2).sessions.maxIdle)
	require.Equal(t, maxLocalProgramIdleSessions, NewLocal("/app/stream-executor", 128).sessions.maxIdle)
}

func TestLocalProgramSessionConcurrencyAndIdleCap(t *testing.T) {
	executor := localSubprocessExecutor(t, 2)
	require.Equal(t, 2, executor.sessions.maxIdle)
	request := localReusableProgramFixture(t, executor)
	request.WorkerScope = "local-session-concurrent-a"
	requestB := request
	requestB.WorkerScope = "local-session-concurrent-b"
	releaseHosts := make(chan struct{})
	var releaseOnce sync.Once
	releaseHostsNow := func() { releaseOnce.Do(func() { close(releaseHosts) }) }
	t.Cleanup(releaseHostsNow)
	started := make(chan struct{}, 2)
	host := func(ctx context.Context, _ streamexec.ProgramCall) (json.RawMessage, error) {
		started <- struct{}{}
		select {
		case <-releaseHosts:
			return json.RawMessage(`{"value":1}`), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	results := make(chan error, 2)
	var workers sync.WaitGroup
	invoke := func(req streamexec.ProgramRequest) {
		defer workers.Done()
		_, err := executor.ExecuteProgram(context.Background(), req, host)
		results <- err
	}
	workers.Add(2)
	go invoke(request)
	go invoke(requestB)
	for range 2 {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			releaseHostsNow()
			workers.Wait()
			t.Fatal("both execution slots did not reach their host calls")
		}
	}
	require.Len(t, executor.slots, 2)
	releaseHostsNow()
	workers.Wait()
	for range 2 {
		require.NoError(t, <-results)
	}
	require.Empty(t, executor.slots)
	require.Eventually(t, func() bool { return executor.sessions.idleCount() == 2 }, time.Second, time.Millisecond)
	require.ElementsMatch(t, []string{
		streamexec.ProgramProcessScope(request),
		streamexec.ProgramProcessScope(requestB),
	}, idleLocalScopes(t, executor))
	require.LessOrEqual(t, executor.sessions.idleCount(), executor.sessions.maxIdle)
}
