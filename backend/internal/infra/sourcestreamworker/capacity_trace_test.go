package sourcestreamworker_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"runtime/pprof"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"backend/internal/domain/sourcestream"
	"backend/internal/infra/streamexecutor"
	"backend/internal/streamexec"

	"github.com/stretchr/testify/require"
)

// Optional diagnostic runs retain transport boundaries without logging code,
// inputs, host replies, credentials, or buffered output payloads.
type capacityTraceExecutor struct {
	streamexecutor.Executor
	file *os.File
	slow bool
	mu   sync.Mutex
	next atomic.Int64
}

func capacityObservedExecutor(t *testing.T, client streamexecutor.Executor, output string) *capacityTraceExecutor {
	t.Helper()
	executor := &capacityTraceExecutor{Executor: client}
	if os.Getenv("CAPACITY_STACK_FILE") == "1" {
		done := make(chan struct{})
		finished := make(chan struct{})
		t.Cleanup(func() { close(done); <-finished })
		go func() {
			defer close(finished)
			ticker := time.NewTicker(250 * time.Millisecond)
			defer ticker.Stop()
			trigger := filepath.Join(filepath.Dir(output), "capture-stack")
			for {
				select {
				case <-done:
					return
				case <-ticker.C:
					if err := os.Remove(trigger); err != nil {
						continue
					}
					path := filepath.Join(filepath.Dir(output), fmt.Sprintf("goroutines-%d.txt", time.Now().UnixNano()))
					file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
					if err == nil {
						_ = pprof.Lookup("goroutine").WriteTo(file, 2)
						_ = file.Close()
					}
				}
			}
		}()
	}
	traceMode := os.Getenv("CAPACITY_EXECUTOR_TRACE")
	executor.slow = traceMode == "slow"
	if traceMode != "1" && !executor.slow {
		return executor
	}
	file, err := os.OpenFile(filepath.Join(filepath.Dir(output), "executor-exchanges.ndjson"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	require.NoError(t, err)
	executor.file = file
	t.Cleanup(func() { _ = file.Close() })
	return executor
}

func (c *capacityTraceExecutor) ExecuteProgram(ctx context.Context, request streamexec.ProgramRequest, host streamexec.ProgramHost) (streamexec.ProgramResult, error) {
	if c.file == nil {
		return c.Executor.ExecuteProgram(ctx, request, host)
	}
	var metadata struct {
		RunID string `json:"runId"`
	}
	_ = json.Unmarshal(request.Context, &metadata)
	requestID := c.next.Add(1)
	started := time.Now()
	var buffered []map[string]any
	var bufferMu sync.Mutex
	record := func(stage string, fields map[string]any) {
		if fields == nil {
			fields = map[string]any{}
		}
		fields["stage"], fields["request"], fields["runId"] = stage, requestID, metadata.RunID
		fields["at"], fields["elapsedMs"] = time.Now().UnixNano(), float64(time.Since(started))/float64(time.Millisecond)
		if c.slow {
			bufferMu.Lock()
			buffered = append(buffered, fields)
			bufferMu.Unlock()
			return
		}
		c.mu.Lock()
		_ = json.NewEncoder(c.file).Encode(fields)
		c.mu.Unlock()
	}
	errorText := func(err error) string {
		if err == nil {
			return ""
		}
		for _, known := range []error{context.Canceled, context.DeadlineExceeded, streamexec.ErrTimeout, streamexec.ErrOutput, streamexec.ErrExecution, streamexec.ErrSourceCall, sourcestream.ErrUnknownResult} {
			if errors.Is(err, known) {
				return known.Error()
			}
		}
		return fmt.Sprintf("%T", err)
	}
	trace := &httptrace.ClientTrace{
		GetConn: func(string) { record("get-connection", nil) },
		GotConn: func(info httptrace.GotConnInfo) {
			record("got-connection", map[string]any{"socket": info.Conn.RemoteAddr().String(), "reused": info.Reused, "wasIdle": info.WasIdle, "idleMs": float64(info.IdleTime) / float64(time.Millisecond)})
		},
		WroteHeaders: func() { record("wrote-headers", nil) },
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			record("wrote-request", map[string]any{"error": errorText(info.Err)})
		},
		GotFirstResponseByte: func() { record("first-response-byte", nil) },
		PutIdleConn:          func(err error) { record("idle-connection", map[string]any{"error": errorText(err)}) },
	}
	ctx = httptrace.WithClientTrace(ctx, trace)
	record("start", map[string]any{"checkOnly": request.CheckOnly, "timeoutMs": request.TimeoutMs})
	var observedHost streamexec.ProgramHost
	if host != nil {
		observedHost = func(callCtx context.Context, call streamexec.ProgramCall) (json.RawMessage, error) {
			record("host-start", map[string]any{"kind": call.Kind, "call": call.ID})
			data, err := host(callCtx, call)
			record("host-end", map[string]any{"kind": call.Kind, "call": call.ID, "error": errorText(err)})
			return data, err
		}
	}
	result, err := c.Executor.ExecuteProgram(ctx, request, observedHost)
	record("return", map[string]any{"error": errorText(err), "contextError": errorText(ctx.Err())})
	if c.slow && (err != nil || time.Since(started) > 100*time.Millisecond) {
		bufferMu.Lock()
		defer bufferMu.Unlock()
		c.mu.Lock()
		for _, fields := range buffered {
			_ = json.NewEncoder(c.file).Encode(fields)
		}
		c.mu.Unlock()
	}
	return result, err
}
