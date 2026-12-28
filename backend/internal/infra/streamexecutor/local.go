package streamexecutor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"

	"backend/internal/config"
	"backend/internal/domain/sourcestream"
	"backend/internal/streamexec"
)

type Executor interface {
	Check(context.Context, sourcestream.ScriptDefinition) error
	Transform(context.Context, sourcestream.ScriptDefinition, any, map[string]any) (sourcestream.ScriptResult, error)
	TransformWithSources(context.Context, sourcestream.ScriptDefinition, any, map[string]any, []streamexec.SourceGrant, streamexec.SourceHost) (sourcestream.ScriptResult, error)
	TransformWithLegacySources(context.Context, sourcestream.ScriptDefinition, any, map[string]any, []string, sourcestream.SourceReader) (sourcestream.ScriptResult, error)
	ExecuteProgram(context.Context, streamexec.ProgramRequest, streamexec.ProgramHost) (streamexec.ProgramResult, error)
	ExecutionSlots() int
	Ready(context.Context) error
}

type Local struct {
	binary    string
	slots     chan struct{}
	admission chan struct{}
	sessions  *localProgramSessionPool
}

var _ Executor = (*Local)(nil)

func NewLocal(binary string, slots int) *Local {
	if strings.TrimSpace(binary) == "" {
		binary = "/app/stream-executor"
	}
	if slots <= 0 {
		slots = config.DefaultStreamExecutorSlots
	}
	if slots > config.MaxStreamExecutorSlots {
		slots = config.MaxStreamExecutorSlots
	}
	return &Local{
		binary:    strings.TrimSpace(binary),
		slots:     make(chan struct{}, slots),
		admission: make(chan struct{}, slots*3),
		sessions:  newLocalProgramSessionPool(slots),
	}
}

func (e *Local) ExecutionSlots() int { return cap(e.slots) }

func (e *Local) Ready(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := e.executable()
	return err
}

func (e *Local) executable() (string, error) {
	if !filepath.IsAbs(e.binary) {
		return "", sourcestream.ErrUnavailable
	}
	resolved, err := filepath.EvalSymlinks(e.binary)
	if err != nil {
		return "", sourcestream.ErrUnavailable
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.Mode().IsRegular() {
		return "", sourcestream.ErrUnavailable
	}
	binary, err := exec.LookPath(resolved)
	if err != nil {
		return "", sourcestream.ErrUnavailable
	}
	return binary, nil
}

func (e *Local) acquireExecution(parent context.Context) (func(), error) {
	if err := parent.Err(); err != nil {
		return nil, err
	}
	select {
	case e.admission <- struct{}{}:
	default:
		return nil, sourcestream.ErrUnavailable
	}
	queueCtx, cancel := context.WithTimeout(parent, streamexec.MaxExecutorTransportTimeout)
	defer cancel()
	started := time.Now()
	defer func() { streamexec.ObservePhase(parent, "executor-wait", started, 1) }()
	select {
	case e.slots <- struct{}{}:
		return func() { <-e.slots; <-e.admission }, nil
	case <-queueCtx.Done():
		<-e.admission
		return nil, queueCtx.Err()
	}
}

func (e *Local) newCommand(ctx context.Context, args ...string) (*exec.Cmd, string, error) {
	binary, err := e.executable()
	if err != nil {
		return nil, "", err
	}
	dir, err := os.MkdirTemp("", "tier0-stream-executor-")
	if err != nil {
		return nil, "", sourcestream.ErrUnavailable
	}
	command := exec.CommandContext(ctx, binary, args...)
	configureLocalCommand(command)
	command.Env = []string{"GOMEMLIMIT=128MiB", "GOMAXPROCS=1"}
	command.Dir = dir
	command.Stderr = nil
	command.WaitDelay = time.Second
	return command, dir, nil
}

func executionContexts(parent context.Context, timeoutMs int) (context.Context, context.CancelFunc, context.Context, context.CancelFunc) {
	timeout := time.Duration(timeoutMs) * time.Millisecond
	operationCtx, cancelOperation := context.WithTimeout(parent, timeout)
	runCtx, cancelRun := context.WithTimeout(parent, timeout+streamexec.ExecutorTransportGrace)
	return operationCtx, cancelOperation, runCtx, cancelRun
}

func interruptionError(parent, operationCtx context.Context) error {
	if errors.Is(operationCtx.Err(), context.DeadlineExceeded) {
		return errors.Join(sourcestream.ErrUnknownResult, streamexec.ErrTimeout)
	}
	if err := parent.Err(); err != nil {
		return errors.Join(sourcestream.ErrUnknownResult, err)
	}
	return nil
}

func (e *Local) Check(ctx context.Context, script sourcestream.ScriptDefinition) error {
	_, err := e.execute(ctx, streamexec.Request{Code: script.Code, TimeoutMs: script.TimeoutMs, CheckOnly: true})
	return err
}

func (e *Local) execute(parent context.Context, request streamexec.Request) (streamexec.Result, error) {
	if len(request.Code) == 0 || len(request.Code) > streamexec.MaxCodeBytes || request.TimeoutMs < 1 || request.TimeoutMs > streamexec.MaxTimeoutMs || len(request.Input) > streamexec.MaxJSONBytes || len(request.Context) > streamexec.MaxJSONBytes {
		return streamexec.Result{}, streamexec.ErrInput
	}
	input, err := json.Marshal(request)
	if err != nil || len(input) > 3*streamexec.MaxJSONBytes {
		return streamexec.Result{}, streamexec.ErrInput
	}
	release, err := e.acquireExecution(parent)
	if err != nil {
		return streamexec.Result{}, err
	}
	defer release()
	operationCtx, cancelOperation, runCtx, cancelRun := executionContexts(parent, request.TimeoutMs)
	defer cancelOperation()
	defer cancelRun()
	command, dir, err := e.newCommand(runCtx, "-child")
	if err != nil {
		return streamexec.Result{}, err
	}
	defer os.RemoveAll(dir)
	command.Stdin = bytes.NewReader(input)
	output := &boundedLocalOutput{limit: streamexec.MaxJSONBytes + 16*1024, cancel: cancelRun}
	command.Stdout = output
	if err := command.Start(); err != nil {
		return streamexec.Result{}, sourcestream.ErrUnavailable
	}
	waitErr := command.Wait()
	if output.exceeded {
		return streamexec.Result{}, streamexec.ErrOutput
	}
	var result streamexec.Result
	validResult := len(output.data) <= streamexec.MaxJSONBytes+16*1024 && json.Unmarshal(output.data, &result) == nil
	if validResult && result.Error == streamexec.ErrTimeout.Error() {
		return result, streamexec.ErrTimeout
	}
	if err := interruptionError(parent, operationCtx); err != nil {
		return streamexec.Result{}, err
	}
	if !validResult {
		return streamexec.Result{}, streamexec.ErrOutput
	}
	if waitErr != nil {
		return streamexec.Result{}, streamexec.ErrExecution
	}
	if result.Error != "" {
		return result, streamexec.WithScriptFailure(executionResultError(result.Error), result.ScriptFailure)
	}
	return result, nil
}

type boundedLocalOutput struct {
	data     []byte
	limit    int
	exceeded bool
	cancel   context.CancelFunc
}

func (w *boundedLocalOutput) Write(p []byte) (int, error) {
	remaining := w.limit - len(w.data)
	if len(p) <= remaining {
		w.data = append(w.data, p...)
		return len(p), nil
	}
	w.data = append(w.data, p[:remaining]...)
	w.exceeded = true
	w.cancel()
	return remaining, streamexec.ErrOutput
}

func executionResultError(message string) error {
	for _, known := range []error{
		streamexec.ErrInput, streamexec.ErrSyntax, streamexec.ErrExecution, streamexec.ErrTimeout,
		streamexec.ErrOutput, streamexec.ErrSourceAccess, streamexec.ErrSourceRead, streamexec.ErrSourceReadTimeout,
	} {
		if message == known.Error() {
			return known
		}
	}
	return errors.New(message)
}

func (e *Local) Transform(ctx context.Context, script sourcestream.ScriptDefinition, input any, runContext map[string]any) (sourcestream.ScriptResult, error) {
	return e.TransformWithSources(ctx, script, input, runContext, nil, nil)
}

func (e *Local) TransformWithSources(ctx context.Context, script sourcestream.ScriptDefinition, input any, runContext map[string]any, grants []streamexec.SourceGrant, host streamexec.SourceHost) (sourcestream.ScriptResult, error) {
	data, err := json.Marshal(input)
	if err != nil || len(data) > streamexec.MaxJSONBytes {
		return sourcestream.ScriptResult{}, streamexec.ErrInput
	}
	contextJSON, err := json.Marshal(runContext)
	if err != nil || len(contextJSON) > streamexec.MaxJSONBytes {
		return sourcestream.ScriptResult{}, streamexec.ErrInput
	}
	request := streamexec.Request{Code: script.Code, Input: data, Context: contextJSON, TimeoutMs: script.TimeoutMs, Sources: grants}
	result, err := e.executeControlled(ctx, request, host)
	if err != nil {
		return sourcestream.ScriptResult{}, err
	}
	return scriptResult(result)
}

func scriptResult(result streamexec.Result) (sourcestream.ScriptResult, error) {
	encoded, err := json.Marshal(result)
	if err != nil {
		return sourcestream.ScriptResult{}, streamexec.ErrOutput
	}
	var output sourcestream.ScriptResult
	if json.Unmarshal(encoded, &output) != nil {
		return sourcestream.ScriptResult{}, streamexec.ErrOutput
	}
	return output, nil
}

func (e *Local) executeControlled(parent context.Context, request streamexec.Request, host streamexec.SourceHost) (streamexec.Result, error) {
	if !streamexec.ValidSourceGrants(request.Sources) || request.TimeoutMs < 1 || request.TimeoutMs > streamexec.MaxTimeoutMs {
		return streamexec.Result{}, streamexec.ErrInput
	}
	release, err := e.acquireExecution(parent)
	if err != nil {
		return streamexec.Result{}, err
	}
	defer release()
	operationCtx, cancelOperation, runCtx, cancelRun := executionContexts(parent, request.TimeoutMs)
	defer cancelOperation()
	defer cancelRun()
	process, err := e.startSession(runCtx, "-controlled-child")
	if err != nil {
		return streamexec.Result{}, err
	}
	defer process.abort()
	stopClosing := context.AfterFunc(runCtx, process.closePipes)
	defer stopClosing()
	if err := streamexec.WriteExchange(process.stdin, streamexec.Exchange{Kind: "execute", Request: &request}); err != nil {
		return streamexec.Result{}, sourcestream.ErrUnknownResult
	}
	exchange := streamexec.NewExchangeReader(process.stdout)
	calls := 0
	for {
		message, err := exchange.Read()
		if errors.Is(operationCtx.Err(), context.DeadlineExceeded) &&
			!(err == nil && message.Kind == "result" && message.Result.Error == streamexec.ErrTimeout.Error()) {
			return streamexec.Result{}, errors.Join(sourcestream.ErrUnknownResult, streamexec.ErrTimeout)
		}
		if err != nil {
			if interruption := interruptionError(parent, operationCtx); interruption != nil {
				return streamexec.Result{}, interruption
			}
			return streamexec.Result{}, streamexec.ErrOutput
		}
		if message.Kind == "result" {
			if _, err := exchange.Read(); !errors.Is(err, io.EOF) {
				if interruption := interruptionError(parent, operationCtx); interruption != nil {
					return streamexec.Result{}, interruption
				}
				return streamexec.Result{}, streamexec.ErrOutput
			}
			if err := process.finish(runCtx); err != nil {
				return streamexec.Result{}, sourcestream.ErrUnknownResult
			}
			if message.Result.Error != "" {
				return *message.Result, streamexec.WithScriptFailure(executionResultError(message.Result.Error), message.Result.ScriptFailure)
			}
			return *message.Result, nil
		}
		calls++
		if message.Kind != "source-read" || calls > streamexec.MaxSourceCalls || message.Call.ID != calls || !streamexec.AllowsSourceRead(request.Sources, *message.Call) {
			return streamexec.Result{}, streamexec.ErrSourceDenied
		}
		reply := streamexec.SourceReply{ID: calls, Error: streamexec.ErrSourceCall.Error()}
		if host != nil {
			data, callErr := host(operationCtx, *message.Call)
			if interruption := interruptionError(parent, operationCtx); interruption != nil {
				return streamexec.Result{}, interruption
			}
			if callErr == nil && len(data) <= streamexec.MaxJSONBytes && json.Valid(data) {
				reply.Data, reply.Error = data, ""
			}
		}
		if err := streamexec.WriteExchange(process.stdin, streamexec.Exchange{Kind: "source-reply", Reply: &reply}); err != nil {
			return streamexec.Result{}, streamexec.ErrSourceCall
		}
	}
}

func (e *Local) TransformWithLegacySources(ctx context.Context, script sourcestream.ScriptDefinition, input any, runContext map[string]any, aliases []string, read sourcestream.SourceReader) (sourcestream.ScriptResult, error) {
	data, err := json.Marshal(input)
	if err != nil || len(data) > streamexec.MaxJSONBytes {
		return sourcestream.ScriptResult{}, streamexec.ErrInput
	}
	contextJSON, err := json.Marshal(runContext)
	if err != nil || len(contextJSON) > streamexec.MaxJSONBytes {
		return sourcestream.ScriptResult{}, streamexec.ErrInput
	}
	result, err := e.executeLegacy(ctx, streamexec.Request{Code: script.Code, TimeoutMs: script.TimeoutMs, Input: data, Context: contextJSON, LegacySources: aliases}, read)
	if err != nil {
		return sourcestream.ScriptResult{}, err
	}
	return scriptResult(result)
}

func (e *Local) executeLegacy(parent context.Context, request streamexec.Request, read sourcestream.SourceReader) (streamexec.Result, error) {
	if len(request.Code) == 0 || len(request.Code) > streamexec.MaxCodeBytes || request.TimeoutMs < 1 || request.TimeoutMs > streamexec.MaxTimeoutMs || len(request.LegacySources) > streamexec.MaxLegacySourceCalls {
		return streamexec.Result{}, streamexec.ErrInput
	}
	allowed := make(map[string]bool, len(request.LegacySources))
	for _, alias := range request.LegacySources {
		if len(alias) > 1024 {
			return streamexec.Result{}, streamexec.ErrInput
		}
		allowed[alias] = true
	}
	release, err := e.acquireExecution(parent)
	if err != nil {
		return streamexec.Result{}, err
	}
	defer release()
	if request.LegacySources == nil {
		request.LegacySources = []string{}
	}
	operationCtx, cancelOperation, runCtx, cancelRun := executionContexts(parent, request.TimeoutMs)
	defer cancelOperation()
	defer cancelRun()
	process, err := e.startSession(runCtx, "-legacy-child")
	if err != nil {
		return streamexec.Result{}, err
	}
	defer process.abort()
	stopClosing := context.AfterFunc(runCtx, process.closePipes)
	defer stopClosing()
	if err := json.NewEncoder(process.stdin).Encode(request); err != nil {
		return streamexec.Result{}, streamexec.ErrExecution
	}
	frames := streamexec.NewFrameReader(process.stdout)
	for calls := 0; calls <= streamexec.MaxLegacySourceCalls; calls++ {
		var frame streamexec.Frame
		if err := frames.Decode(&frame); err != nil {
			if interruption := interruptionError(parent, operationCtx); interruption != nil {
				return streamexec.Result{}, interruption
			}
			return streamexec.Result{}, streamexec.ErrExecution
		}
		if frame.Type == "result" && frame.Result != nil {
			if errors.Is(operationCtx.Err(), context.DeadlineExceeded) && frame.Result.Error != streamexec.ErrTimeout.Error() {
				return streamexec.Result{}, errors.Join(sourcestream.ErrUnknownResult, streamexec.ErrTimeout)
			}
			var trailing streamexec.Frame
			if err := frames.Decode(&trailing); !errors.Is(err, io.EOF) {
				if interruption := interruptionError(parent, operationCtx); interruption != nil {
					return streamexec.Result{}, interruption
				}
				return streamexec.Result{}, streamexec.ErrOutput
			}
			if err := process.finish(runCtx); err != nil {
				return streamexec.Result{}, streamexec.ErrExecution
			}
			if frame.Result.Error != "" {
				return *frame.Result, streamexec.WithScriptFailure(executionResultError(frame.Result.Error), frame.Result.ScriptFailure)
			}
			return *frame.Result, nil
		}
		if frame.Type != "source" || frame.Call == nil || read == nil || !allowed[frame.Call.Alias] || calls == streamexec.MaxLegacySourceCalls || len(frame.Call.Options) > streamexec.MaxJSONBytes || frame.Call.TimeoutMs < 1 || frame.Call.TimeoutMs > int(streamexec.MaxSourceCallTimeout/time.Millisecond) {
			return streamexec.Result{}, streamexec.ErrSourceAccess
		}
		callCtx, callCancel := context.WithTimeout(operationCtx, time.Duration(frame.Call.TimeoutMs)*time.Millisecond)
		data, callErr := read(callCtx, frame.Call.Alias, frame.Call.Options)
		callTimedOut := callCtx.Err() != nil
		callCancel()
		if interruption := interruptionError(parent, operationCtx); interruption != nil {
			return streamexec.Result{}, interruption
		}
		reply := streamexec.LegacySourceReply{Data: data}
		if callTimedOut {
			reply = streamexec.LegacySourceReply{Error: streamexec.ErrSourceReadTimeout.Error()}
		} else if callErr != nil {
			reply = streamexec.LegacySourceReply{Error: streamexec.ErrSourceRead.Error()}
		}
		if len(reply.Data) > streamexec.MaxJSONBytes {
			return streamexec.Result{}, streamexec.ErrOutput
		}
		if json.NewEncoder(process.stdin).Encode(reply) != nil {
			return streamexec.Result{}, streamexec.ErrExecution
		}
	}
	return streamexec.Result{}, streamexec.ErrExecution
}

func (e *Local) ExecuteProgram(parent context.Context, request streamexec.ProgramRequest, host streamexec.ProgramHost) (returned streamexec.ProgramResult, resultErr error) {
	if request.TimeoutMs < 1 || request.TimeoutMs > streamexec.MaxProgramTimeoutMs || len(request.Code) == 0 || len(request.Code) > streamexec.MaxCodeBytes || len(request.WorkerScope) > 256 {
		return streamexec.ProgramResult{}, streamexec.ErrInput
	}
	if !request.CheckOnly && request.ExpectedManifest == nil {
		return streamexec.ProgramResult{}, streamexec.ErrInput
	}
	release, err := e.acquireExecution(parent)
	if err != nil {
		return streamexec.ProgramResult{}, err
	}
	defer release()
	started := time.Now()
	defer func() { streamexec.ObservePhase(parent, "executor-exchange", started, 1) }()
	operationCtx, cancelOperation, runCtx, cancelRun := executionContexts(parent, request.TimeoutMs)
	defer cancelOperation()
	defer cancelRun()
	scope := streamexec.ProgramProcessScope(request)
	var session *localProgramSession
	var process *localProcess
	if scope != "" {
		session, err = e.sessions.acquire(operationCtx, e, scope)
		if err != nil {
			if interruption := interruptionError(parent, operationCtx); interruption != nil {
				return streamexec.ProgramResult{}, interruption
			}
			return streamexec.ProgramResult{}, err
		}
		process = session.process
	} else {
		process, err = e.startSession(runCtx, "-controlled-session")
		if err != nil {
			return streamexec.ProgramResult{}, err
		}
	}
	pooled := false
	defer func() {
		if !pooled {
			process.abort()
		}
	}()
	stopClosing := context.AfterFunc(runCtx, process.closePipes)
	defer stopClosing()
	sequence := 1
	if session != nil {
		sequence = session.requests + 1
		if sequence > streamexec.MaxProgramSessionRequests {
			return streamexec.ProgramResult{}, sourcestream.ErrUnknownResult
		}
	}
	var exchange *streamexec.ExchangeReader
	if session != nil {
		exchange = session.reader
	} else {
		exchange = streamexec.NewExchangeReader(process.stdout)
	}
	exchange.ResetBudget()
	if err := streamexec.WriteExchange(process.stdin, streamexec.Exchange{Kind: "program-execute", Sequence: sequence, ProgramRequest: &request}); err != nil {
		return streamexec.ProgramResult{}, sourcestream.ErrUnknownResult
	}
	seen := map[int]bool{}
	var logs streamexec.ProgramLogBuffer
	defer func() {
		if resultErr != nil && request.CaptureLogs {
			returned.Logs = logs.Entries
		}
	}()
	httpReplySeen := false
	var httpReply json.RawMessage
	for {
		message, err := exchange.Read()
		if errors.Is(operationCtx.Err(), context.DeadlineExceeded) &&
			!(err == nil && message.Kind == "program-result" && message.ProgramResult.Error == streamexec.ErrTimeout.Error()) {
			return streamexec.ProgramResult{}, errors.Join(sourcestream.ErrUnknownResult, streamexec.ErrTimeout)
		}
		if err != nil {
			if interruption := interruptionError(parent, operationCtx); interruption != nil {
				return streamexec.ProgramResult{}, interruption
			}
			return streamexec.ProgramResult{}, sourcestream.ErrUnknownResult
		}
		if message.Kind == "program-log" {
			if !request.CaptureLogs || request.CheckOnly || message.Sequence != sequence || !logs.Append(*message.ProgramLog) {
				return streamexec.ProgramResult{}, streamexec.ErrOutput
			}
			continue
		}
		if message.Kind == "program-result" {
			result := *message.ProgramResult
			if message.Sequence != sequence {
				return streamexec.ProgramResult{}, sourcestream.ErrUnknownResult
			}
			ready, err := exchange.Read()
			if err != nil || ready.Kind != "program-ready" || ready.Sequence != sequence || !emptyProgramResult(*ready.ProgramResult) {
				return streamexec.ProgramResult{}, programTransportError(runCtx)
			}
			finishProcess := func() error {
				process.closeInputNow()
				if _, err := exchange.Read(); !errors.Is(err, io.EOF) || runCtx.Err() != nil {
					return programTransportError(runCtx)
				}
				if err := process.finish(runCtx); err != nil {
					return programTransportError(runCtx)
				}
				return nil
			}
			if session != nil && result.Error == "" {
				if err := validateProgramResult(request, result); err != nil {
					if finishErr := finishProcess(); finishErr != nil {
						return streamexec.ProgramResult{}, finishErr
					}
					return streamexec.ProgramResult{}, err
				}
				if len(httpReply) > 0 && !bytes.Equal(result.Data, httpReply) {
					if finishErr := finishProcess(); finishErr != nil {
						return streamexec.ProgramResult{}, finishErr
					}
					return streamexec.ProgramResult{}, streamexec.ErrOutput
				}
				if err := interruptionError(parent, operationCtx); err != nil {
					return streamexec.ProgramResult{}, err
				}
				if runCtx.Err() != nil || !stopClosing() {
					return streamexec.ProgramResult{}, programTransportError(runCtx)
				}
				session.requests = sequence
				if e.sessions.maxRequestsReached(session) {
					if err := interruptionError(parent, operationCtx); err != nil {
						return streamexec.ProgramResult{}, err
					}
					return result, nil
				}
				if !e.sessions.release(operationCtx, session) {
					if err := interruptionError(parent, operationCtx); err != nil {
						return streamexec.ProgramResult{}, err
					}
					return streamexec.ProgramResult{}, programTransportError(runCtx)
				}
				pooled = true
				return result, nil
			}
			if err := finishProcess(); err != nil {
				return streamexec.ProgramResult{}, err
			}
			if result.Error != "" {
				return result, streamexec.WithScriptFailure(programResultError(result.Error), result.ScriptFailure)
			}
			if err := validateProgramResult(request, result); err != nil {
				return streamexec.ProgramResult{}, err
			}
			if len(httpReply) > 0 && !bytes.Equal(result.Data, httpReply) {
				return streamexec.ProgramResult{}, streamexec.ErrOutput
			}
			return result, nil
		}
		if request.CheckOnly || message.Kind != "program-call" || message.Sequence != sequence || request.ExpectedManifest == nil ||
			seen[message.ProgramCall.ID] || !streamexec.AllowsProgramCall(*request.ExpectedManifest, *message.ProgramCall) {
			return streamexec.ProgramResult{}, streamexec.ErrSourceDenied
		}
		call := *message.ProgramCall
		if call.Kind == streamexec.HTTPReplyCallKind {
			if !request.AllowHTTPReply || httpReplySeen || call.ResourceRef != request.EntryID || streamexec.ValidateHTTPReply(call.Input) != nil {
				return streamexec.ProgramResult{}, streamexec.ErrSourceDenied
			}
			httpReplySeen = true
		}
		if request.ExpectedManifest.ReadOnlyRequest(request.EntryID) && !streamexec.ReadOnlyProgramCall(call) {
			return streamexec.ProgramResult{}, streamexec.ErrSourceDenied
		}
		seen[call.ID] = true
		reply := streamexec.SourceReply{ID: call.ID, Error: streamexec.ErrSourceCall.Error()}
		if host != nil {
			data, callErr := host(operationCtx, call)
			if interruption := interruptionError(parent, operationCtx); interruption != nil {
				return streamexec.ProgramResult{}, interruption
			}
			if callErr == nil && len(data) > 0 && len(data) <= streamexec.MaxProgramDataBytes && json.Valid(data) {
				reply.Data, reply.Error = data, ""
				if call.Kind == streamexec.HTTPReplyCallKind {
					httpReply = append(json.RawMessage(nil), call.Input...)
				}
			}
		}
		if err := streamexec.WriteExchange(process.stdin, streamexec.Exchange{Sequence: sequence, Kind: "program-reply", ProgramReply: &reply}); err != nil {
			return streamexec.ProgramResult{}, sourcestream.ErrUnknownResult
		}
	}
}

func programTransportError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			err = streamexec.ErrTimeout
		}
		return errors.Join(sourcestream.ErrUnknownResult, err)
	}
	return sourcestream.ErrUnknownResult
}

func programResultError(message string) error {
	if message == streamexec.ErrTimeout.Error() {
		return streamexec.ErrTimeout
	}
	if message == streamexec.ErrOutput.Error() {
		return streamexec.ErrOutput
	}
	for _, known := range []error{streamexec.ErrSyntax, streamexec.ErrInput, streamexec.ErrExecution, streamexec.ErrSourceDenied} {
		if message == known.Error() {
			return known
		}
	}
	return streamexec.ErrExecution
}

func emptyProgramResult(result streamexec.ProgramResult) bool {
	return reflect.DeepEqual(result, streamexec.ProgramResult{})
}

type localProcess struct {
	command     *exec.Cmd
	stdin       io.WriteCloser
	stdout      io.ReadCloser
	dir         string
	closeInput  sync.Once
	closeOutput sync.Once
	waitOnce    sync.Once
	waitDone    chan error
	finished    bool
}

func (e *Local) startSession(ctx context.Context, args ...string) (*localProcess, error) {
	command, dir, err := e.newCommand(ctx, args...)
	if err != nil {
		return nil, err
	}
	stdin, err := command.StdinPipe()
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, sourcestream.ErrUnavailable
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		_ = os.RemoveAll(dir)
		return nil, sourcestream.ErrUnavailable
	}
	if err := command.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		_ = os.RemoveAll(dir)
		return nil, sourcestream.ErrUnavailable
	}
	return &localProcess{command: command, stdin: stdin, stdout: stdout, dir: dir}, nil
}

func (p *localProcess) finish(ctx context.Context) error {
	p.closeInputNow()
	done := p.wait()
	select {
	case err := <-done:
		p.finished = true
		p.cleanup()
		return err
	case <-ctx.Done():
		p.kill()
		timer := time.NewTimer(2 * time.Second)
		defer timer.Stop()
		select {
		case err := <-done:
			p.finished = true
			p.cleanup()
			return err
		case <-timer.C:
			return ctx.Err()
		}
	}
}

func (p *localProcess) abort() {
	if p.finished {
		return
	}
	p.closePipes()
	p.kill()
	done := p.wait()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case <-done:
		p.finished = true
	case <-timer.C:
	}
	p.cleanup()
}

func (p *localProcess) wait() <-chan error {
	p.waitOnce.Do(func() {
		p.waitDone = make(chan error, 1)
		go func() { p.waitDone <- p.command.Wait() }()
	})
	return p.waitDone
}

func (p *localProcess) closeInputNow() { p.closeInput.Do(func() { _ = p.stdin.Close() }) }
func (p *localProcess) closePipes() {
	p.closeInputNow()
	p.closeOutput.Do(func() { _ = p.stdout.Close() })
}
func (p *localProcess) kill() {
	if p.command.Process != nil {
		_ = p.command.Process.Kill()
	}
}
func (p *localProcess) cleanup() { _ = os.RemoveAll(p.dir) }
