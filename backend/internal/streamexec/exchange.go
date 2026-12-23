package streamexec

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"runtime/debug"
	"runtime/metrics"
	"sync"

	"github.com/dop251/goja"
)

// Exchange 使用有界 NDJSON；脚本子进程与 Backend 之间不传凭证或任意 URL。
type Exchange struct {
	Sequence       int                    `json:"sequence,omitempty"`
	Kind           string                 `json:"kind"`
	Request        *Request               `json:"request,omitempty"`
	Call           *SourceCall            `json:"call,omitempty"`
	Reply          *SourceReply           `json:"reply,omitempty"`
	Result         *Result                `json:"result,omitempty"`
	ProgramRequest *ProgramRequest        `json:"programRequest,omitempty"`
	ProgramInput   *PureProgramBatchInput `json:"programInput,omitempty"`
	ProgramCall    *ProgramCall           `json:"programCall,omitempty"`
	ProgramReply   *SourceReply           `json:"programReply,omitempty"`
	ProgramResult  *ProgramResult         `json:"programResult,omitempty"`
	ManifestDigest string                 `json:"manifestDigest,omitempty"`
	CompactFirst   bool                   `json:"compactFirst,omitempty"`
	ProgramLog     *Log                   `json:"programLog,omitempty"`
}

type SourceReply struct {
	ID    int             `json:"id"`
	Data  json.RawMessage `json:"data,omitempty"`
	Error string          `json:"error,omitempty"`
}

type ExchangeReader struct {
	scanner *bufio.Scanner
	bytes   int
}

func (r *ExchangeReader) ResetBudget() { r.bytes = 0 }

func NewExchangeReader(reader io.Reader) *ExchangeReader {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 4096), MaxExchangeBytes)
	return &ExchangeReader{scanner: scanner}
}

func (r *ExchangeReader) Read() (Exchange, error) {
	var message Exchange
	if !r.scanner.Scan() {
		if r.scanner.Err() != nil {
			return message, ErrInput
		}
		return message, io.EOF
	}
	r.bytes += len(r.scanner.Bytes()) + 1
	if r.bytes > MaxProgramExchangeBytes {
		return Exchange{}, ErrInput
	}
	if json.Unmarshal(r.scanner.Bytes(), &message) != nil {
		return message, ErrInput
	}
	fields := 0
	for _, present := range []bool{message.Request != nil, message.Call != nil, message.Reply != nil, message.Result != nil, message.ProgramRequest != nil, message.ProgramInput != nil, message.ProgramCall != nil, message.ProgramReply != nil, message.ProgramResult != nil, message.ProgramLog != nil} {
		if present {
			fields++
		}
	}
	if fields != 1 || (message.ManifestDigest != "" && message.Kind != "program-result") ||
		(message.CompactFirst && message.Kind != "program-pure-start") ||
		(message.Kind == "execute") != (message.Request != nil) ||
		(message.Kind == "source-read") != (message.Call != nil) ||
		(message.Kind == "source-reply") != (message.Reply != nil) ||
		(message.Kind == "result") != (message.Result != nil) ||
		(message.Kind == "program-execute" || message.Kind == "program-pure-start") != (message.ProgramRequest != nil) ||
		(message.Kind == "program-next") != (message.ProgramInput != nil) ||
		(message.Kind == "program-call") != (message.ProgramCall != nil) ||
		(message.Kind == "program-reply") != (message.ProgramReply != nil) ||
		(message.Kind == "program-log") != (message.ProgramLog != nil) ||
		(message.Kind == "program-result" || message.Kind == "program-ready") != (message.ProgramResult != nil) {
		return Exchange{}, ErrInput
	}
	return message, nil
}

func WriteExchange(writer io.Writer, message Exchange) error {
	raw, err := json.Marshal(message)
	if err != nil || len(raw) >= MaxExchangeBytes-1 {
		return ErrOutput
	}
	n, err := writer.Write(append(raw, '\n'))
	if err == nil && n != len(raw)+1 {
		return io.ErrShortWrite
	}
	return err
}

// RunControlledChild 只依赖父进程的管道，不能自行连接 Backend 或设备。
func RunControlledChild(ctx context.Context, input io.Reader, output io.Writer) error {
	reader := NewExchangeReader(input)
	message, err := reader.Read()
	if err == nil && message.Kind == "program-execute" {
		return runProgramChild(ctx, reader, output, *message.ProgramRequest)
	}
	if err != nil || message.Kind != "execute" {
		return ErrInput
	}
	result, executeErr := ExecuteWithSources(ctx, *message.Request, func(ctx context.Context, call SourceCall) (json.RawMessage, error) {
		if err := WriteExchange(output, Exchange{Kind: "source-read", Call: &call}); err != nil {
			return nil, ErrSourceCall
		}
		reply, err := reader.Read()
		if err != nil || reply.Kind != "source-reply" || reply.Reply.ID != call.ID || reply.Reply.Error != "" {
			return nil, ErrSourceCall
		}
		return reply.Reply.Data, nil
	})
	if executeErr != nil {
		result = Result{Error: executeErr.Error(), ScriptFailure: ScriptFailureOf(executeErr)}
	}
	return WriteExchange(output, Exchange{Kind: "result", Result: &result})
}

func runProgramChild(ctx context.Context, reader *ExchangeReader, output io.Writer, request ProgramRequest) error {
	return runProgramChildExchange(ctx, reader, func(message Exchange) error { return WriteExchange(output, message) }, request, 0, nil)
}

// MaxProgramSessionRequests bounds process reuse independently of each fresh VM.
const MaxProgramSessionRequests = 32

// RunControlledProgramSession keeps one compiled program in the OS process.
// Every execution builds a new VM, drains host calls, then confirms a numbered
// boundary. A session can borrow a child only for the same frozen program.
func RunControlledProgramSession(ctx context.Context, input io.Reader, output io.Writer) error {
	reader := NewExchangeReader(input)
	scope := ""
	var unscoped bool
	var compiled *goja.Program
	var template *ProgramRequest
	var pure *statelessProgram
	memory := []metrics.Sample{
		{Name: "/memory/classes/total:bytes"},
		{Name: "/memory/classes/heap/released:bytes"},
	}
	for sequence := 1; sequence <= MaxStatelessProgramBatch; sequence++ {
		if sequence > MaxProgramSessionRequests && pure == nil {
			return nil
		}
		reader.ResetBudget()
		err := func() error {
			message, err := reader.Read()
			if err != nil {
				return err
			}
			if message.Sequence != sequence {
				return ErrInput
			}
			var request ProgramRequest
			switch message.Kind {
			case "program-execute", "program-pure-start":
				if message.Kind == "program-execute" && pure != nil || message.Kind == "program-pure-start" && sequence != 1 && pure == nil {
					return ErrInput
				}
				request = *message.ProgramRequest
				current := ProgramProcessScope(request)
				if message.Kind == "program-pure-start" && current == "" {
					return ErrInput
				}
				if current == "" {
					if scope != "" || unscoped || sequence != 1 {
						return ErrInput
					}
					unscoped = true
				} else {
					if unscoped || scope != "" && scope != current {
						return ErrInput
					}
					scope = current
					frozen := request
					frozen.Input, frozen.Context = nil, nil
					template = &frozen
				}
			case "program-next":
				if template == nil || scope == "" || sequence == 1 {
					return ErrInput
				}
				request = *template
				request.Input, request.Context = message.ProgramInput.Input, message.ProgramInput.Context
			default:
				return ErrInput
			}
			if message.Kind == "program-pure-start" {
				pure, err = newStatelessProgram(ctx, request)
				if err != nil {
					return WriteExchange(output, Exchange{Kind: "program-result", Sequence: sequence, ProgramResult: &ProgramResult{Error: err.Error(), ScriptFailure: ScriptFailureOf(err)}})
				}
			}
			write := func(reply Exchange) error {
				reply.Sequence = sequence
				if (message.Kind == "program-next" || message.Kind == "program-pure-start" && message.CompactFirst && pure != nil) &&
					reply.Kind == "program-result" && reply.ProgramResult != nil && reply.ProgramResult.Error == "" {
					if pure != nil {
						reply.ManifestDigest = pure.digest
					} else {
						manifest, err := json.Marshal(reply.ProgramResult.Manifest)
						if err != nil {
							return err
						}
						sum := sha256.Sum256(manifest)
						reply.ManifestDigest = hex.EncodeToString(sum[:])
					}
					result := *reply.ProgramResult
					result.Manifest = ProgramManifest{}
					reply.ProgramResult = &result
				}
				return WriteExchange(output, reply)
			}
			if pure != nil {
				result, err := pure.execute(ctx, request.Input, request.Context)
				if err != nil {
					result = ProgramResult{Error: err.Error(), ScriptFailure: ScriptFailureOf(err)}
				}
				return write(Exchange{Kind: "program-result", ProgramResult: &result})
			}
			return runProgramChildExchange(ctx, reader, write, request, sequence, &compiled)
		}()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		// Ordinary sessions discard each VM; a verified stateless session
		// retains its VM until this bounded child exits.
		const retainedMemoryLimit = 16 << 20
		metrics.Read(memory)
		if pure == nil && memory[0].Value.Uint64()-memory[1].Value.Uint64() > retainedMemoryLimit {
			debug.FreeOSMemory()
		}
		if err := WriteExchange(output, Exchange{Kind: "program-ready", Sequence: sequence, ProgramResult: &ProgramResult{}}); err != nil {
			return err
		}
	}
	return nil
}

func runProgramChildExchange(ctx context.Context, reader *ExchangeReader, writeFrame func(Exchange) error, request ProgramRequest, sequence int, compiled **goja.Program) error {
	// The duplex pipe is serialized; async JavaScript still settles on its own VM loop.
	// No Goja values or Promise callbacks are accessed by the IPC goroutines.
	var pipe sync.Mutex
	var writer sync.Mutex
	write := func(message Exchange) error {
		writer.Lock()
		defer writer.Unlock()
		return writeFrame(message)
	}
	if request.CaptureLogs && !request.CheckOnly {
		ctx = context.WithValue(ctx, programLogSinkKey{}, func(entry Log) error {
			return write(Exchange{Kind: "program-log", ProgramLog: &entry})
		})
	}
	result, executeErr := executeProgram(ctx, request, func(ctx context.Context, call ProgramCall) (json.RawMessage, error) {
		pipe.Lock()
		defer pipe.Unlock()
		if ctx.Err() != nil {
			return nil, ErrTimeout
		}
		if err := write(Exchange{Kind: "program-call", ProgramCall: &call}); err != nil {
			return nil, ErrSourceCall
		}
		reply, err := reader.Read()
		if err != nil || reply.Kind != "program-reply" || reply.Sequence != sequence || reply.ProgramReply.ID != call.ID || reply.ProgramReply.Error != "" {
			return nil, ErrSourceCall
		}
		return reply.ProgramReply.Data, nil
	}, compiled)
	if executeErr != nil {
		result = ProgramResult{Error: executeErr.Error(), ScriptFailure: ScriptFailureOf(executeErr), Logs: result.Logs}
	}
	// A timed-out VM may finish while the host goroutine is waiting for its
	// reply. Serialize only writes: locking the whole pipe here would deadlock.
	return write(Exchange{Kind: "program-result", ProgramResult: &result})
}
