package streamexec

import (
	"context"
	"errors"

	"github.com/dop251/goja"
)

// ScriptFailure carries only interpreter coordinates and a fixed category across
// the process boundary. Exception messages and script-defined stack properties can contain input or secrets.
type ScriptFailure struct {
	Kind   string `json:"kind"`
	Line   int    `json:"line,omitempty"`
	Column int    `json:"column,omitempty"`
}

func (f *ScriptFailure) Error() string { return ErrExecution.Error() }
func (f *ScriptFailure) Unwrap() error { return ErrExecution }

func ScriptFailureOf(err error) *ScriptFailure {
	var f *ScriptFailure
	if errors.As(err, &f) {
		return f
	}
	return nil
}

// WithScriptFailure accepts only bounded diagnostics from the executor child.
func WithScriptFailure(err error, f *ScriptFailure) error {
	if !errors.Is(err, ErrExecution) || f == nil {
		return err
	}
	switch f.Kind {
	case "exception", "rejection", "unhandledRejection":
	default:
		return err
	}
	if f.Line < 0 || f.Line > MaxCodeBytes || f.Column < 0 || f.Column > MaxCodeBytes || (f.Line == 0 && f.Column != 0) {
		return err
	}
	return f
}

func exceptionFailure(ctx context.Context, err error, kind, filename string) error {
	if ctx.Err() != nil {
		return ErrTimeout
	}
	f := &ScriptFailure{Kind: kind}
	var ex *goja.Exception
	if errors.As(err, &ex) {
		f.Line, f.Column = scriptPosition(ex.Stack(), filename)
	}
	return f
}

func rejectedFailure(ctx context.Context, vm *goja.Runtime, promise *goja.Promise, kind, filename string) error {
	// Ask the VM for the rejection's original internal stack. Reading .stack
	// or coercing the rejection to a string would execute user-defined accessors.
	reason := promise.Result()
	ex := vm.Try(func() { panic(reason) })
	return exceptionFailure(ctx, ex, kind, filename)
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
