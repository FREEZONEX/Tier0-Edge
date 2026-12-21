// Package sourceruntime hosts the out-of-process protocol adapters behind one
// private socket. The process owns protocol connections only: it holds no store,
// script, database or Docker client.
package sourceruntime

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"runtime/debug"
	"sync"
	"time"

	"backend/internal/infra/localipc"
)

// Protocol is one adapter mounted under its own path prefix. A failing adapter
// never takes down the others or the listener.
type Protocol struct {
	Name string
	// Handler serves requests whose prefix was stripped, so an adapter keeps
	// the paths it used when it was a standalone process.
	Handler http.Handler
	// Ready reports whether the adapter can serve. Nil means always ready.
	Ready func(context.Context) error
}

// Runtime routes each protocol under /<name>/ and answers an aggregate
// readiness on the same socket.
type Runtime struct {
	mux       *http.ServeMux
	protocols []Protocol
	closeOnce sync.Once
}

func New(protocols ...Protocol) (*Runtime, error) {
	r := &Runtime{mux: http.NewServeMux()}
	for _, protocol := range protocols {
		if !validName(protocol.Name) {
			return nil, fmt.Errorf("invalid protocol name %q", protocol.Name)
		}
		if protocol.Handler == nil {
			return nil, fmt.Errorf("protocol %q has no handler", protocol.Name)
		}
		r.mux.Handle("/"+protocol.Name+"/", http.StripPrefix("/"+protocol.Name, isolate(protocol.Name, protocol.Handler)))
		r.protocols = append(r.protocols, protocol)
	}
	r.mux.HandleFunc("GET /readyz", r.serveReady)
	r.mux.HandleFunc("GET /status", r.serveStatus)
	return r, nil
}

func validName(name string) bool {
	if name == "" || len(name) > 32 {
		return false
	}
	for _, char := range name {
		if !(char >= 'a' && char <= 'z' || char >= '0' && char <= '9' || char == '-') {
			return false
		}
	}
	return true
}

func (r *Runtime) ServeHTTP(w http.ResponseWriter, req *http.Request) { r.mux.ServeHTTP(w, req) }

// Ready fails when any mounted adapter is not ready.
func (r *Runtime) Ready(ctx context.Context) error {
	for _, protocol := range r.protocols {
		if protocol.Ready == nil {
			continue
		}
		bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
		err := protocol.Ready(bounded)
		cancel()
		if err != nil {
			return fmt.Errorf("protocol %s: %w", protocol.Name, err)
		}
	}
	return nil
}

// Close releases every adapter that owns connections, in reverse mount order.
// It is safe to call more than once.
func (r *Runtime) Close() {
	r.closeOnce.Do(func() {
		for i := len(r.protocols) - 1; i >= 0; i-- {
			if closer, ok := r.protocols[i].Handler.(io.Closer); ok {
				_ = closer.Close()
			}
		}
	})
}

func (r *Runtime) serveReady(w http.ResponseWriter, req *http.Request) {
	if err := r.Ready(req.Context()); err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (r *Runtime) serveStatus(w http.ResponseWriter, req *http.Request) {
	type state struct {
		Name  string `json:"name"`
		Ready bool   `json:"ready"`
		Error string `json:"error,omitempty"`
	}
	states := make([]state, 0, len(r.protocols))
	for _, protocol := range r.protocols {
		row := state{Name: protocol.Name, Ready: true}
		if protocol.Ready != nil {
			bounded, cancel := context.WithTimeout(req.Context(), 2*time.Second)
			err := protocol.Ready(bounded)
			cancel()
			if err != nil {
				row.Ready, row.Error = false, err.Error()
			}
		}
		states = append(states, row)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(struct {
		Protocols []state `json:"protocols"`
	}{states})
}

// isolate keeps an adapter panic local to its request. A response that has not
// started yet becomes a protocol failure; a stream already in flight is aborted
// without a stack trace, as http.ErrAbortHandler asks the server to.
func isolate(name string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		tracked := &responseTracker{ResponseWriter: w}
		defer func() {
			if recovered := recover(); recovered != nil {
				if recovered == http.ErrAbortHandler {
					panic(recovered)
				}
				log.Printf("source-runtime: %s handler panic: %v\n%s", name, recovered, debug.Stack())
				if tracked.started {
					panic(http.ErrAbortHandler)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "SourceStream.protocolFailed"})
			}
		}()
		next.ServeHTTP(tracked, req)
	})
}

// responseTracker reports whether a response has begun. It keeps the
// controller capabilities adapters rely on, such as full duplex and flushes.
type responseTracker struct {
	http.ResponseWriter
	started bool
}

func (t *responseTracker) Unwrap() http.ResponseWriter { return t.ResponseWriter }

func (t *responseTracker) WriteHeader(status int) {
	t.started = true
	t.ResponseWriter.WriteHeader(status)
}

func (t *responseTracker) Write(data []byte) (int, error) {
	t.started = true
	return t.ResponseWriter.Write(data)
}

// Flush forwards so a watch stream that has nothing to send yet still delivers
// its readiness header instead of buffering until the first sample.
func (t *responseTracker) Flush() {
	if flusher, ok := t.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

// Ready reports whether a private runtime answers readiness on socket.
func Ready(ctx context.Context, socket string) error {
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return localipc.Dial(ctx, socket)
		},
	}}
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://source-runtime/readyz", nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("runtime readiness: %s", resp.Status)
	}
	return nil
}
