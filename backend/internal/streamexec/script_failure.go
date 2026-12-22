package streamexec

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"strings"

	"github.com/dop251/goja"
)

// The message is diagnostic data, never an error code. The host removes
// execution-specific secrets before persisting or displaying it.
const maxFailureMessageBytes = 16 * 1024

type ScriptFailure struct {
	Message string `json:"message,omitempty"`
	Kind    string `json:"kind"`
	Line    int    `json:"line,omitempty"`
	Column  int    `json:"column,omitempty"`
}

func (f *ScriptFailure) Error() string { return f.Unwrap().Error() }
func (f *ScriptFailure) Unwrap() error {
	if f.Kind == "syntax" {
		return ErrSyntax
	}
	return ErrExecution
}

var syntaxPosition = regexp.MustCompile(`Line ([0-9]+):([0-9]+)`)

func syntaxFailure(err error) error {
	f := &ScriptFailure{Kind: "syntax"}
	message := err.Error()
	// The compiler sees the wrapper line preceding the user's script.
	if match := syntaxPosition.FindStringSubmatch(message); match != nil {
		line, _ := strconv.Atoi(match[1])
		if line > 1 {
			f.Line = line - 1
			f.Column, _ = strconv.Atoi(match[2])
			message = strings.Replace(message, match[0], "Line "+strconv.Itoa(f.Line)+":"+match[2], 1)
		}
	}
	f.Message = boundedFailureMessage(message)
	return f
}

func ScriptFailureOf(err error) *ScriptFailure {
	var f *ScriptFailure
	if errors.As(err, &f) {
		return f
	}
	return nil
}

// WithScriptFailure accepts only bounded diagnostics from the executor child.
func WithScriptFailure(err error, f *ScriptFailure) error {
	if f == nil || !errors.Is(err, f.Unwrap()) {
		return err
	}
	switch f.Kind {
	case "syntax", "exception", "rejection", "unhandledRejection":
	default:
		return err
	}
	if len(f.Message) > maxFailureMessageBytes || f.Line < 0 || f.Line > MaxCodeBytes || f.Column < 0 || f.Column > MaxCodeBytes || (f.Line == 0 && f.Column != 0) {
		return err
	}
	return f
}

// Capture the intrinsic before loading user code. Never call a thrown
// object's toString, stack, or message accessor to format a diagnostic.
type failureReader struct {
	vm         *goja.Runtime
	descriptor goja.Callable
}

func newFailureReader(vm *goja.Runtime) failureReader {
	descriptor, _ := goja.AssertFunction(vm.Get("Object").ToObject(vm).Get("getOwnPropertyDescriptor"))
	return failureReader{vm, descriptor}
}

func (r failureReader) message(value goja.Value) string {
	if obj, ok := value.(*goja.Object); ok {
		var text goja.Value
		r.vm.Try(func() {
			if obj.ClassName() != "Error" {
				return
			}
			desc, err := r.descriptor(goja.Undefined(), obj, r.vm.ToValue("message"))
			if d, ok := desc.(*goja.Object); err == nil && ok {
				for _, key := range d.GetOwnPropertyNames() {
					if key == "value" {
						text = d.Get(key)
					}
				}
			}
		})
		value = text
	}
	if value == nil || goja.IsUndefined(value) || goja.IsNull(value) {
		return ""
	}
	if _, object := value.(*goja.Object); object {
		return ""
	}
	return boundedFailureMessage(value.String())
}

func boundedFailureMessage(message string) string {
	if len(message) > maxFailureMessageBytes {
		message = strings.ToValidUTF8(message[:maxFailureMessageBytes-3], "") + "…"
	}
	return message
}

func (r failureReader) exceptionFailure(ctx context.Context, err error, kind, filename string) error {
	if ctx.Err() != nil {
		return ErrTimeout
	}
	f := &ScriptFailure{Kind: kind}
	var ex *goja.Exception
	if errors.As(err, &ex) {
		f.Message = r.message(ex.Value())
		f.Line, f.Column = scriptPosition(ex.Stack(), filename)
	}
	return f
}

func (r failureReader) rejectedFailure(ctx context.Context, promise *goja.Promise, kind, filename string) error {
	// Ask the VM for the rejection's original internal stack. Reading .stack
	// or coercing the rejection to a string would execute user-defined accessors.
	reason := promise.Result()
	ex := r.vm.Try(func() { panic(reason) })
	return r.exceptionFailure(ctx, ex, kind, filename)
}

// Goja's native SDK frame precedes the user frame. Both script wrappers add one line.
func scriptPosition(frames []goja.StackFrame, filename string) (int, int) {
	for _, frame := range frames {
		if frame.SrcName() == filename {
			pos := frame.Position()
			if pos.Line > 1 {
				return pos.Line - 1, pos.Column
			}
		}
	}
	return 0, 0
}
