package appinstall

import (
	"io"
	"sort"
	"strings"
	"sync"
)

// redactingWriter retains only a suffix that could complete a configured
// secret on the next write. Flush releases it at a process boundary.
type redactingWriter struct {
	mu      sync.Mutex
	output  io.Writer
	secrets []string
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
		position, length := len(remaining), 0
		for _, secret := range w.secrets {
			if at := strings.Index(remaining, secret); at >= 0 {
				if at < position {
					position, length = at, len(secret)
				}
				continue
			}
			if flush {
				continue
			}
			// A longer incomplete match takes precedence over a shorter
			// complete one starting at the same byte.
			for start := max(0, len(remaining)-len(secret)+1); start < position; start++ {
				if strings.HasPrefix(secret, remaining[start:]) {
					position, length = start, 0
					break
				}
			}
		}
		output.WriteString(remaining[:position])
		remaining = remaining[position:]
		if length == 0 {
			break
		}
		output.WriteString("[redacted]")
		remaining = remaining[length:]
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
