package streamexec

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"

	"github.com/dop251/goja"
)

type statelessProgram struct {
	diagnostics  failureReader
	request      ProgramRequest
	registration time.Duration
	vm           *goja.Runtime
	runner       *programVM
	handler      goja.Callable
	freeze       goja.Callable
	manifestJSON []byte
	digest       string
	emptyJSON    []byte
}

func newStatelessProgram(parent context.Context, request ProgramRequest) (*statelessProgram, error) {
	started := time.Now()
	if request.CheckOnly || request.CaptureLogs || request.AllowHTTPReply || request.ExpectedManifest == nil ||
		request.TimeoutMs < 1 || request.TimeoutMs > MaxProgramTimeoutMs || len(request.Code) > MaxCodeBytes {
		return nil, ErrInput
	}
	deferred := make(map[string]ProgramSource, len(request.DeferredMQTTSources))
	for _, source := range request.DeferredMQTTSources {
		deferred[source.Key()] = source
	}
	if len(deferred) == 0 {
		if !StatelessSourceProgram(request.Code) {
			return nil, ErrInput
		}
	} else if !DeferredMQTTEligible(request) {
		return nil, ErrInput
	}
	program, err := goja.Compile("stream-program.js", "(function(module, exports) { 'use strict';\n"+request.Code+"\n})", true)
	if err != nil {
		return nil, syntaxFailure(err)
	}
	ctx, cancel := context.WithTimeout(parent, time.Duration(request.TimeoutMs)*time.Millisecond)
	defer cancel()
	vm := goja.New()
	diagnostics := newFailureReader(vm)
	vm.SetMaxCallStackSize(512)
	stop := interruptWhenDone(ctx, vm)
	defer stop()
	jsonObject := vm.Get("JSON").ToObject(vm)
	parse, _ := goja.AssertFunction(jsonObject.Get("parse"))
	stringify, _ := goja.AssertFunction(jsonObject.Get("stringify"))
	freeze, _ := goja.AssertFunction(vm.Get("Object").ToObject(vm).Get("freeze"))
	runner := &programVM{sourceAliases: request.SourceAliases, deferredMQTTSources: deferred, vm: vm, ctx: ctx, parse: parse, stringify: stringify, jsonObject: jsonObject,
		handlers: map[string]goja.Callable{}, sources: map[string]ProgramSource{}, topics: map[string]bool{},
		sourceHandles: map[*goja.Object]ProgramSource{}, topicHandles: map[*goja.Object]string{}, topicObjects: map[string]*goja.Object{},
		completions: make(chan programCompletion, MaxPendingProgramCalls), registering: true, unhandled: map[*goja.Promise]bool{},
		result: ProgramResult{Manifest: ProgramManifest{Sources: []ProgramSource{}, Topics: []ProgramTopic{}, Entries: []ProgramEntry{}}, Outputs: []ProgramOutput{}, Logs: []Log{}}}
	vm.SetPromiseRejectionTracker(func(p *goja.Promise, operation goja.PromiseRejectionOperation) {
		if operation == goja.PromiseRejectionReject {
			runner.unhandled[p] = true
		} else {
			delete(runner.unhandled, p)
		}
	})
	originalDate := vm.Get("Date")
	mathObject := vm.Get("Math").ToObject(vm)
	originalRandom := mathObject.Get("random")
	blocked := func(goja.FunctionCall) goja.Value {
		panic(vm.NewTypeError("clock/random is not available during registration"))
	}
	_ = vm.Set("Date", blocked)
	_ = mathObject.Set("random", blocked)
	module := vm.NewObject()
	exports := vm.NewObject()
	_ = module.Set("exports", exports)
	runner.installCrypto()
	value, err := vm.RunProgram(program)
	if err != nil {
		return nil, diagnostics.exceptionFailure(ctx, err, "exception", "stream-program.js")
	}
	loader, ok := goja.AssertFunction(value)
	if !ok {
		return nil, ErrExecution
	}
	if _, err = loader(goja.Undefined(), module, exports); err != nil {
		return nil, diagnostics.exceptionFailure(ctx, err, "exception", "stream-program.js")
	}
	register, ok := goja.AssertFunction(module.Get("exports"))
	if !ok {
		return nil, ErrExecution
	}
	value, err = register(goja.Undefined(), runner.api())
	if err != nil {
		return nil, diagnostics.exceptionFailure(ctx, err, "exception", "stream-program.js")
	}
	if _, async := value.Export().(*goja.Promise); async || len(runner.result.Manifest.Entries) == 0 || len(runner.unhandled) != 0 || runner.effectDenied {
		return nil, ErrExecution
	}
	if NormalizeOperationResources(runner.result.Manifest.Entries) != nil {
		return nil, ErrInput
	}
	runner.result.Manifest, err = RestoreImplicitRequests(runner.result.Manifest, *request.ExpectedManifest, request.TimeoutMs)
	if err != nil {
		return nil, err
	}
	actual, err := json.Marshal(runner.result.Manifest)
	if err != nil || len(actual) > MaxProgramDataBytes {
		return nil, ErrOutput
	}
	expected, err := json.Marshal(request.ExpectedManifest)
	if err != nil || !bytes.Equal(actual, expected) {
		return nil, ErrInput
	}
	var entry *ProgramEntry
	for i := range runner.result.Manifest.Entries {
		candidate := &runner.result.Manifest.Entries[i]
		if candidate.ID == request.EntryID {
			entry = candidate
			break
		}
	}
	handler := runner.handlers[request.EntryID]
	if handler == nil || entry == nil || entry.Kind != "source-event" || entry.Request != nil || entry.Control != nil || ctx.Err() != nil {
		return nil, ErrInput
	}
	runner.registering = false
	_ = vm.Set("Date", originalDate)
	_ = mathObject.Set("random", originalRandom)
	empty, err := json.Marshal(ProgramManifest{})
	if err != nil {
		return nil, ErrOutput
	}
	sum := sha256.Sum256(expected)
	return &statelessProgram{diagnostics: diagnostics, request: request, registration: time.Since(started), vm: vm, runner: runner, handler: handler, freeze: freeze, manifestJSON: expected, digest: hex.EncodeToString(sum[:]), emptyJSON: empty}, nil
}

func interruptWhenDone(ctx context.Context, vm *goja.Runtime) func() {
	done, finished := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(finished)
		select {
		case <-ctx.Done():
			vm.Interrupt(ErrTimeout)
		case <-done:
		}
	}()
	return func() { close(done); <-finished }
}

func (s *statelessProgram) execute(parent context.Context, input, metadata json.RawMessage) (ProgramResult, error) {
	started := time.Now()
	if !validProgramJSON(input) {
		return ProgramResult{}, ErrInput
	}
	if len(metadata) == 0 {
		metadata = json.RawMessage(`{}`)
	}
	if !validProgramJSON(metadata) {
		return ProgramResult{}, ErrInput
	}
	remaining := time.Duration(s.request.TimeoutMs)*time.Millisecond - s.registration
	if remaining <= 0 {
		return ProgramResult{}, ErrTimeout
	}
	ctx, cancel := context.WithTimeout(parent, remaining)
	defer cancel()
	stop := interruptWhenDone(ctx, s.vm)
	defer stop()
	r := s.runner
	r.ctx = ctx
	r.result = ProgramResult{Manifest: *s.request.ExpectedManifest, Outputs: []ProgramOutput{}, Logs: []Log{}}
	r.calls, r.pending, r.bufferBytes, r.logBytes = 0, 0, 0, 0
	r.effectDenied, r.readOnlyRequest, r.httpReplyAttempted = false, false, false
	r.httpReplyResponse = nil
	r.unhandled = map[*goja.Promise]bool{}
	contextValue, err := r.decode(metadata)
	if err != nil {
		return ProgramResult{}, ErrInput
	}
	contextObject, ok := contextValue.(*goja.Object)
	if !ok || contextObject.ClassName() != "Object" {
		return ProgramResult{}, ErrInput
	}
	value, err := r.decode(input)
	if err != nil {
		return ProgramResult{}, ErrInput
	}
	_ = contextObject.Set("input", value)
	_ = contextObject.Set("entryId", s.request.EntryID)
	if _, err = s.freeze(goja.Undefined(), contextObject); err != nil {
		return ProgramResult{}, ErrExecution
	}
	value, err = s.handler(goja.Undefined(), contextObject)
	if err != nil {
		return ProgramResult{}, s.diagnostics.exceptionFailure(ctx, err, "exception", "stream-program.js")
	}
	if ctx.Err() != nil {
		return ProgramResult{}, ErrTimeout
	}
	if r.effectDenied || r.pending != 0 || len(r.unhandled) != 0 {
		return ProgramResult{}, ErrSourceDenied
	}
	if promise, ok := value.Export().(*goja.Promise); ok {
		if promise.State() == goja.PromiseStateRejected {
			return ProgramResult{}, s.diagnostics.rejectedFailure(ctx, promise, "rejection", "stream-program.js")
		}
		if promise.State() != goja.PromiseStateFulfilled {
			return ProgramResult{}, ErrExecution
		}
		value = promise.Result()
	}
	if !goja.IsUndefined(value) {
		r.result.Data, err = r.encodeData(value, MaxProgramDataBytes)
		if err != nil {
			return ProgramResult{}, ErrOutput
		}
	}
	r.result.DurationMs = (s.registration + time.Since(started)).Milliseconds()
	if ValidateDeferredMQTTPublishes(s.request, r.result) != nil {
		return ProgramResult{}, ErrOutput
	}
	compact := r.result
	compact.Manifest = ProgramManifest{}
	raw, err := json.Marshal(compact)
	if err != nil || len(raw)-len(s.emptyJSON)+len(s.manifestJSON) > MaxProgramDataBytes {
		return ProgramResult{}, ErrOutput
	}
	return r.result, nil
}
