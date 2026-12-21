package main

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"reflect"
	"sync"
	"time"

	"backend/internal/streamexec"
)

const reusableProgramRequests = streamexec.MaxProgramSessionRequests

type programChild struct {
	cmd       *exec.Cmd
	input     io.WriteCloser
	output    io.ReadCloser
	reader    *streamexec.ExchangeReader
	scope     string
	pure      bool
	requests  int
	idleTimer *time.Timer
	closed    sync.Once
}

func (c *programChild) close() {
	c.closed.Do(func() {
		_ = c.input.Close()
		_ = c.output.Close()
		_ = c.cmd.Process.Kill()
		_ = c.cmd.Wait()
	})
}

// Each executor is one active slot. Two cleaned idle children accommodate two
// frozen Streams without increasing its Docker memory, CPU or PID limits.
type programChildPool struct {
	executable string
	processMu  sync.Mutex // serialize startup with the complete OS-process reap
	mu         sync.Mutex
	idle       []*programChild
	all        map[*programChild]bool
	templates  map[string]streamexec.ProgramRequest
	closed     bool
}

func newProgramChildPool(executable string) *programChildPool {
	return &programChildPool{executable: executable, all: map[*programChild]bool{}, templates: map[string]streamexec.ProgramRequest{}}
}

func (p *programChildPool) rememberTemplate(scope string, request streamexec.ProgramRequest) {
	if scope == "" {
		return
	}
	p.mu.Lock()
	if len(p.templates) >= 256 {
		for existing := range p.templates {
			delete(p.templates, existing)
			break
		}
	}
	p.templates[scope] = request
	p.mu.Unlock()
}

func (p *programChildPool) template(scope string) (streamexec.ProgramRequest, bool) {
	p.mu.Lock()
	request, ok := p.templates[scope]
	p.mu.Unlock()
	return request, ok
}

func programProcessScope(message streamexec.Exchange) string {
	r := message.ProgramRequest
	if message.Kind != "program-execute" || r == nil {
		return ""
	}
	return streamexec.ProgramProcessScope(*r)
}

func (p *programChildPool) removeLocked(child *programChild) {
	delete(p.all, child)
	for i, c := range p.idle {
		if c == child {
			p.idle = append(p.idle[:i], p.idle[i+1:]...)
			break
		}
	}
	if child.idleTimer != nil {
		child.idleTimer.Stop()
		child.idleTimer = nil
	}
}

func (p *programChildPool) discard(child *programChild) {
	p.processMu.Lock()
	defer p.processMu.Unlock()
	p.mu.Lock()
	p.removeLocked(child)
	p.mu.Unlock()
	child.close()
}

func (p *programChildPool) trimIdle(limit int) {
	p.processMu.Lock()
	defer p.processMu.Unlock()
	p.trimIdleBeforeStart(limit)
}

// processMu is held until retired processes have exited, including an expired
// timer's child. Removing a map entry alone cannot free the Docker PID budget.
func (p *programChildPool) trimIdleBeforeStart(limit int) {
	var retired []*programChild
	p.mu.Lock()
	for len(p.idle) > limit {
		child := p.idle[0]
		p.removeLocked(child)
		retired = append(retired, child)
	}
	p.mu.Unlock()
	for _, child := range retired {
		child.close()
	}
}

func (p *programChildPool) close() {
	p.processMu.Lock()
	defer p.processMu.Unlock()
	p.mu.Lock()
	p.closed = true
	var children []*programChild
	for child := range p.all {
		p.removeLocked(child)
		children = append(children, child)
	}
	p.mu.Unlock()
	for _, child := range children {
		child.close()
	}
}

func (p *programChildPool) acquire(scope string) (*programChild, error) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, streamexec.ErrExecution
	}
	for i, child := range p.idle {
		if child.scope == scope && child.idleTimer.Stop() {
			child.idleTimer = nil
			p.idle = append(p.idle[:i], p.idle[i+1:]...)
			p.mu.Unlock()
			return child, nil
		}
	}
	p.mu.Unlock()
	p.processMu.Lock()
	defer p.processMu.Unlock()
	p.mu.Lock()
	closed := p.closed
	p.mu.Unlock()
	if closed {
		return nil, streamexec.ErrExecution
	}
	p.trimIdleBeforeStart(1)
	command := exec.Command(p.executable, "-controlled-session")
	command.Env = []string{"GOMEMLIMIT=96MiB", "GOMAXPROCS=1"}
	// nil connects stderr directly to the null device without a copying pipe.
	command.Stderr = nil
	command.WaitDelay = time.Second
	input, err := command.StdinPipe()
	if err != nil {
		return nil, streamexec.ErrExecution
	}
	output, err := command.StdoutPipe()
	if err != nil {
		_ = input.Close()
		return nil, streamexec.ErrExecution
	}
	if err := command.Start(); err != nil {
		_ = input.Close()
		_ = output.Close()
		return nil, streamexec.ErrExecution
	}
	child := &programChild{cmd: command, input: input, output: output, reader: streamexec.NewExchangeReader(output), scope: scope}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		child.close()
		return nil, streamexec.ErrExecution
	}
	p.all[child] = true
	p.mu.Unlock()
	return child, nil
}

func programChildIdleLifetime(pure bool) time.Duration {
	if pure {
		return 10 * time.Second
	}
	return time.Second
}

func (p *programChildPool) release(child *programChild) {
	limit := reusableProgramRequests
	if child.pure {
		limit = streamexec.MaxStatelessProgramBatch
	}
	p.mu.Lock()
	if p.closed || child.requests >= limit {
		p.mu.Unlock()
		p.discard(child)
		return
	}
	p.idle = append(p.idle, child)
	child.idleTimer = time.AfterFunc(programChildIdleLifetime(child.pure), func() {
		// acquire cannot reuse an expired timer; retire it before another
		// process may start, so closing children remain in the PID budget.
		p.discard(child)
	})
	p.mu.Unlock()
}

func (p *programChildPool) acquireBatch(scope string, count int) (*programChild, error) {
	child, err := p.acquire(scope)
	if err != nil {
		return nil, err
	}
	limit := reusableProgramRequests
	if child.pure {
		limit = streamexec.MaxStatelessProgramBatch
	}
	if child.requests+count <= limit {
		return child, nil
	}
	p.discard(child)
	return p.acquire(scope)
}

func (p *programChildPool) executePureBatch(ctx context.Context, template streamexec.ProgramRequest, inputs []streamexec.PureProgramBatchInput) ([]streamexec.ProgramResult, []string, error) {
	scope := streamexec.ProgramProcessScope(template)
	child, err := p.acquireBatch(scope, len(inputs))
	if err != nil {
		return nil, nil, err
	}
	interrupted := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		p.discard(child)
		close(interrupted)
	})
	released := false
	defer func() {
		if !released {
			p.discard(child)
		}
	}()
	stateless := len(template.DeferredMQTTSources) == 0 && streamexec.StatelessSourceProgram(template.Code) || len(template.DeferredMQTTSources) > 0 && streamexec.DeferredMQTTEligible(template)
	results := make([]streamexec.ProgramResult, len(inputs))
	digests := make([]string, len(inputs))
	for i, input := range inputs {
		request := template
		request.Input, request.Context = input.Input, input.Context
		initial := streamexec.Exchange{Kind: "program-execute", ProgramRequest: &request}
		if stateless {
			if i == 0 {
				initial.Kind = "program-pure-start"
				child.pure = true
			} else {
				initial.Kind = "program-next"
				initial.ProgramRequest = nil
				initial.ProgramInput = &input
			}
		}
		result, err := runProgramSessionExchangeWithTerminal(child, initial, nil, nil)
		if err != nil || result.ProgramResult == nil || result.ProgramResult.Error != "" {
			if err == nil {
				err = fmt.Errorf("%w: %s", streamexec.ErrExecution, result.ProgramResult.Error)
			}
			return nil, nil, err
		}
		results[i] = *result.ProgramResult
		digests[i] = result.ManifestDigest
	}
	if !stop() {
		<-interrupted
		return nil, nil, streamexec.ErrTimeout
	}
	if ctx.Err() != nil {
		return nil, nil, streamexec.ErrTimeout
	}
	p.release(child)
	released = true
	return results, digests, nil
}

func programProcessFailure(err error) streamexec.Exchange {
	return streamexec.Exchange{Kind: "program-result", ProgramResult: &streamexec.ProgramResult{Error: err.Error()}}
}

func (p *programChildPool) exchange(ctx context.Context, initial streamexec.Exchange, host func(streamexec.Exchange) (streamexec.Exchange, error), interrupt func()) streamexec.Exchange {
	result, _ := p.exchangeWithTerminal(ctx, initial, host, interrupt, nil)
	return result
}

// A terminal frame ends execution; the numbered ready frame ends cleanup.
// Keep ownership until cleanup is validated, but let the caller distinguish a
// timely result from heap reclamation inside the existing transport allowance.
func (p *programChildPool) exchangeWithTerminal(ctx context.Context, initial streamexec.Exchange, host func(streamexec.Exchange) (streamexec.Exchange, error), interrupt func(), terminal func(streamexec.Exchange) error) (streamexec.Exchange, error) {
	return p.exchangeWithScope(ctx, initial, programProcessScope(initial), host, interrupt, terminal)
}

// exchangeWithScope keeps one child identity across many inputs of a batch.
func (p *programChildPool) exchangeWithScope(ctx context.Context, initial streamexec.Exchange, scope string, host func(streamexec.Exchange) (streamexec.Exchange, error), interrupt func(), terminal func(streamexec.Exchange) error) (streamexec.Exchange, error) {
	if scope == "" {
		p.trimIdle(1)
		return runControlledExchange(ctx, p.executable, initial, host), nil
	}
	child, err := p.acquire(scope)
	if err != nil {
		return programProcessFailure(err), err
	}
	// Keep host forwarding on the handler goroutine. Cancellation interrupts
	// both pipes and HTTP deadlines, then joins cleanup before a response can
	// be written or a child returned to the pool.
	interrupted := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		if interrupt != nil {
			interrupt()
		}
		p.discard(child)
		close(interrupted)
	})
	result, err := runProgramSessionExchangeWithTerminal(child, initial, host, terminal)
	if !stop() {
		<-interrupted
		return programProcessFailure(streamexec.ErrTimeout), streamexec.ErrTimeout
	}
	if ctx.Err() != nil {
		p.discard(child)
		return programProcessFailure(streamexec.ErrTimeout), streamexec.ErrTimeout
	}
	if err != nil {
		p.discard(child)
		return programProcessFailure(err), err
	}
	if result.ProgramResult.Error != "" {
		p.discard(child)
	} else {
		p.release(child)
	}
	return result, nil
}

func runProgramSessionExchange(child *programChild, initial streamexec.Exchange, host func(streamexec.Exchange) (streamexec.Exchange, error)) (streamexec.Exchange, error) {
	return runProgramSessionExchangeWithTerminal(child, initial, host, nil)
}

func runProgramSessionExchangeWithTerminal(child *programChild, initial streamexec.Exchange, host func(streamexec.Exchange) (streamexec.Exchange, error), deliver func(streamexec.Exchange) error) (streamexec.Exchange, error) {
	sequence := child.requests + 1
	initial.Sequence = sequence
	child.reader.ResetBudget()
	if err := streamexec.WriteExchange(child.input, initial); err != nil {
		return streamexec.Exchange{}, streamexec.ErrExecution
	}
	var terminal *streamexec.Exchange
	seen := map[int]bool{}
	var logs streamexec.ProgramLogBuffer
	for {
		message, err := child.reader.Read()
		if err != nil || message.Sequence != sequence {
			return streamexec.Exchange{}, streamexec.ErrOutput
		}
		message.Sequence = 0
		switch message.Kind {
		case "program-log":
			if terminal != nil || !initial.ProgramRequest.CaptureLogs || initial.ProgramRequest.CheckOnly ||
				host == nil || !logs.Append(*message.ProgramLog) {
				return streamexec.Exchange{}, streamexec.ErrOutput
			}
			if _, err := host(message); err != nil {
				return streamexec.Exchange{}, err
			}
		case "program-result":
			if terminal != nil {
				return streamexec.Exchange{}, streamexec.ErrOutput
			}
			terminal = &message
			if deliver != nil {
				if err := deliver(message); err != nil {
					return streamexec.Exchange{}, err
				}
			}
		case "program-ready":
			if terminal == nil || !reflect.DeepEqual(*message.ProgramResult, streamexec.ProgramResult{}) {
				return streamexec.Exchange{}, streamexec.ErrOutput
			}
			child.requests++
			return *terminal, nil
		case "program-call":
			if terminal != nil || host == nil || message.ProgramCall.ID < 1 || message.ProgramCall.ID > streamexec.MaxProgramCalls || seen[message.ProgramCall.ID] || len(seen) >= streamexec.MaxProgramCalls {
				return streamexec.Exchange{}, streamexec.ErrSourceDenied
			}
			seen[message.ProgramCall.ID] = true
			reply, err := host(message)
			if err != nil || !matchingControlledReply(message, reply) {
				return streamexec.Exchange{}, streamexec.ErrSourceCall
			}
			reply.Sequence = sequence
			if err := streamexec.WriteExchange(child.input, reply); err != nil {
				return streamexec.Exchange{}, streamexec.ErrExecution
			}
		default:
			return streamexec.Exchange{}, streamexec.ErrOutput
		}
	}
}
