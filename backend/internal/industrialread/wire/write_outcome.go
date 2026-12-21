package wire

import (
	"errors"
	"fmt"
	"io"
)

// ErrWriteUnconfirmed means the peer may have applied a command. A caller must
// reconcile device state before it can decide whether another write is safe.
var ErrWriteUnconfirmed = errors.New("industrial write outcome unknown")

type rejectedWrite struct{ error }

func Rejectedf(format string, args ...any) error {
	return rejectedWrite{fmt.Errorf(format, args...)}
}

func Unconfirmed(err error) error {
	if err == nil {
		return nil
	}
	var rejected rejectedWrite
	if errors.As(err, &rejected) {
		return err
	}
	return errors.Join(ErrWriteUnconfirmed, err)
}

// WriteAttempt tracks bytes handed to the transport for the mutating frame.
// Handshakes and validation happen before the attempt starts.
type WriteAttempt struct {
	io.ReadWriter
	dispatched bool
}

func (a *WriteAttempt) Write(p []byte) (int, error) {
	n, err := a.ReadWriter.Write(p)
	a.dispatched = a.dispatched || n > 0
	return n, err
}

func (a *WriteAttempt) Outcome(err error) error {
	if !a.dispatched {
		return err
	}
	return Unconfirmed(err)
}
