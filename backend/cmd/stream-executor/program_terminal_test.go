package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"

	"backend/internal/streamexec"
	"github.com/stretchr/testify/require"
)

func TestProgramTerminalCleanupFixture(t *testing.T) {
	if os.Getenv("ENTERPRISE_TERMINAL_CHILD") != "1" {
		return
	}
	time.Sleep(30 * time.Second)
}

// Hold the child's post-result cleanup at an explicit gate. The real HTTP
// handler must stream the terminal before that gate, retain its execution slot,
// and refuse a successful EOF if the subsequent numbered boundary is invalid.
func TestProgramTerminalPrecedesCleanupAndRequiresValidReady(t *testing.T) {
	for _, ending := range []string{"ready", "missing", "wrong-sequence", "late-call", "cancel"} {
		t.Run(ending, func(t *testing.T) {
			request := streamexec.ProgramRequest{Code: pooledProgram, TimeoutMs: 100, CheckOnly: true, Context: json.RawMessage(`{}`)}
			compiled, err := streamexec.ExecuteProgram(context.Background(), request, nil)
			require.NoError(t, err)
			request.CheckOnly, request.EntryID, request.WorkerScope = false, "tick", "terminal-test"
			request.ExpectedManifest = &compiled.Manifest
			initial := streamexec.Exchange{Kind: "program-execute", ProgramRequest: &request}
			pool := newProgramChildPool("")
			t.Cleanup(pool.close)
			output, writer := io.Pipe()
			t.Cleanup(func() { _ = writer.Close() })
			binary, err := os.Executable()
			require.NoError(t, err)
			command := exec.Command(binary, "-test.run=^TestProgramTerminalCleanupFixture$")
			command.Env = append(os.Environ(), "ENTERPRISE_TERMINAL_CHILD=1")
			require.NoError(t, command.Start())
			child := &programChild{cmd: command, input: sessionDiscardInput{io.Discard}, output: output, reader: streamexec.NewExchangeReader(output), scope: programProcessScope(initial), idleTimer: time.AfterFunc(time.Hour, func() {})}
			pool.all[child], pool.idle = true, []*programChild{child}
			gate := make(chan struct{})
			release := sync.OnceFunc(func() { close(gate) })
			producer := make(chan error, 1)
			go func() {
				defer writer.Close()
				terminal := streamexec.Exchange{Kind: "program-result", Sequence: 1, ProgramResult: &streamexec.ProgramResult{Manifest: compiled.Manifest}}
				if err := streamexec.WriteExchange(writer, terminal); err != nil {
					producer <- err
					return
				}
				<-gate
				ready := streamexec.Exchange{Kind: "program-ready", Sequence: 1, ProgramResult: &streamexec.ProgramResult{}}
				switch ending {
				case "missing", "cancel":
					producer <- nil
					return
				case "wrong-sequence":
					ready.Sequence = 2
				case "late-call":
					ready = streamexec.Exchange{Kind: "program-call", Sequence: 1, ProgramCall: &streamexec.ProgramCall{ID: 1, Kind: "checkpoint.get"}}
				}
				producer <- streamexec.WriteExchange(writer, ready)
			}()
			capacity := make(chan struct{}, 1)
			server := httptest.NewServer(controlledHandlerWithPool("", capacity, pool))
			t.Cleanup(server.Close)
			t.Cleanup(release)
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			raw, err := json.Marshal(initial)
			require.NoError(t, err)
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL, bytes.NewReader(append(raw, '\n')))
			require.NoError(t, err)
			type outcome struct {
				response *http.Response
				terminal streamexec.Exchange
				err      error
			}
			first := make(chan outcome, 1)
			go func() {
				response, err := server.Client().Do(req)
				var terminal streamexec.Exchange
				if err == nil {
					terminal, err = streamexec.NewExchangeReader(response.Body).Read()
				}
				first <- outcome{response, terminal, err}
			}()
			var received outcome
			select {
			case received = <-first:
			case <-time.After(time.Second):
				t.Fatal("terminal was withheld until child cleanup")
			}
			require.NoError(t, received.err)
			defer received.response.Body.Close()
			require.Equal(t, "program-result", received.terminal.Kind)
			require.Empty(t, received.terminal.ProgramResult.Error)
			require.Len(t, capacity, 1, "the handler still owns its slot")
			pool.mu.Lock()
			idle := len(pool.idle)
			pool.mu.Unlock()
			require.Zero(t, idle, "the child cannot be reused before ready")
			finalized := make(chan error, 1)
			go func() {
				trailing, err := io.ReadAll(received.response.Body)
				if err == nil && len(trailing) != 0 {
					err = streamexec.ErrOutput
				}
				finalized <- err
			}()
			select {
			case <-finalized:
				t.Fatal("HTTP completed before ready validation")
			case <-time.After(200 * time.Millisecond):
				// Cleanup can exceed the 100ms execution budget while the
				// terminal is already received and the slot remains owned.
			}
			if ending == "cancel" {
				cancel()
			}
			release()
			select {
			case err := <-finalized:
				if ending == "ready" {
					require.NoError(t, err)
				} else {
					require.Error(t, err, "invalid cleanup must not produce a successful EOF")
				}
			case <-time.After(2 * time.Second):
				t.Fatal("cleanup did not finish or cancel")
			}
			require.Eventually(t, func() bool { return len(capacity) == 0 }, time.Second, time.Millisecond)
			pool.mu.Lock()
			remaining, idle := len(pool.all), len(pool.idle)
			pool.mu.Unlock()
			if ending == "ready" {
				require.Equal(t, 1, remaining)
				require.Equal(t, 1, idle)
			} else {
				require.Zero(t, remaining, "invalid/canceled sessions must be destroyed")
			}
			select {
			case err := <-producer:
				if ending != "cancel" {
					require.NoError(t, err)
				}
			case <-time.After(time.Second):
				t.Fatal("child protocol producer did not stop")
			}
		})
	}
}
