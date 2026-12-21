package appinstall

import (
	"io"
	"sort"
	"strings"
	"sync"
)

// redactingWriter retains a suffix so secrets split across writes never reach
// the underlying log. Flush releases the final suffix at a process boundary.
type redactingWriter struct {
	mu      sync.Mutex
	output  io.Writer
	secrets []string
	longest int
	pending string
	err     error
}

func newRedactingWriter(output io.Writer, secrets []string) *redactingWriter {
	if output == nil {
		output = io.Discard
	}
	writer := &redactingWriter{output: output}
	seen := map[string]bool{}
	for _, secret := range secrets {
		if secret == "" || seen[secret] {
			continue
		}
		seen[secret] = true
		writer.secrets = append(writer.secrets, secret)
		if len(secret) > writer.longest {
			writer.longest = len(secret)
		}
	}
	// At the same position the longest match covers every configured secret.
	sort.Slice(writer.secrets, func(i, j int) bool {
		return len(writer.secrets[i]) > len(writer.secrets[j])
	})
	return writer
}

func (w *redactingWriter) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return 0, w.err
	}
	w.pending += string(data)
	if err := w.emit(false); err != nil {
		return len(data), err
	}
	return len(data), nil
}

func (w *redactingWriter) Flush() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return w.err
	}
	if err := w.emit(true); err != nil {
		return err
	}
	if flusher, ok := w.output.(interface{ Flush() error }); ok {
		w.err = flusher.Flush()
	}
	return w.err
}

func (w *redactingWriter) emit(flush bool) error {
	var output strings.Builder
	remaining := w.pending
	for remaining != "" {
		safe := len(remaining)
		if !flush && w.longest > 0 {
			safe -= w.longest - 1
		}
		if safe <= 0 {
			break
		}
		position, length := -1, 0
		for _, secret := range w.secrets {
			at := strings.Index(remaining, secret)
			if at >= 0 && (position < 0 || at < position) {
				position, length = at, len(secret)
			}
		}
		if position < 0 || position >= safe {
			output.WriteString(remaining[:safe])
			remaining = remaining[safe:]
			break
		}
		output.WriteString(remaining[:position])
		output.WriteString("[redacted]")
		remaining = remaining[position+length:]
	}
	w.pending = remaining
	data := output.String()
	for data != "" {
		n, err := io.WriteString(w.output, data)
		if err != nil {
			w.err = err
			return err
		}
		if n == 0 {
			w.err = io.ErrShortWrite
			return w.err
		}
		data = data[n:]
	}
	return nil
}
