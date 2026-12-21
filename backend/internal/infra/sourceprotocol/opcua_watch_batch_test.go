package sourceprotocol

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"backend/internal/domain/sourcestream"
	"github.com/stretchr/testify/require"
)

func TestOPCUAWatchDecodesBatchedEvents(t *testing.T) {
	for _, tc := range []struct {
		name, body, batchHeader string
		expected                int
	}{
		{"batched", "[{\"resourceRef\":\"opcua:a\",\"data\":{\"value\":1}},{\"resourceRef\":\"opcua:b\",\"data\":{\"value\":2}}]\n[{\"resourceRef\":\"opcua:c\",\"data\":{\"value\":3}}]\n", "256", 3},
		{"legacy", "{\"resourceRef\":\"opcua:a\",\"data\":{\"value\":1}}\n{\"resourceRef\":\"opcua:b\",\"data\":{\"value\":2}}\n", "", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/opcua/watch" {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/x-ndjson")
				w.Header().Set("X-Tier0-Watch-Ready", "1")
				if tc.batchHeader != "" {
					w.Header().Set("X-Tier0-Watch-Batch", tc.batchHeader)
				}
				_, _ = w.Write([]byte(tc.body))
				if flusher, ok := w.(http.Flusher); ok {
					flusher.Flush()
				}
				<-r.Context().Done()
			}))
			defer server.Close()
			transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
			}}
			defer transport.CloseIdleConnections()
			driver := &OPCUADriver{http: &http.Client{Transport: transport}}
			var refs []string
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				done <- driver.Watch(ctx, 1, sourcestream.SourceDefinition{}, sourcestream.Credential{}, func(input Input) error {
					refs = append(refs, input.ResourceRef)
					if len(refs) == tc.expected {
						cancel()
					}
					return nil
				})
			}()
			require.ErrorIs(t, <-done, context.Canceled)
			expectedRefs := []string{"opcua:a", "opcua:b", "opcua:c"}
			if tc.expected == 2 {
				expectedRefs = expectedRefs[:2]
			}
			require.Equal(t, expectedRefs, refs)
		})
	}
}

func TestOPCUAWatchRejectsMalformedBatch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.Header().Set("X-Tier0-Watch-Ready", "1")
		w.Header().Set("X-Tier0-Watch-Batch", "256")
		_, _ = fmt.Fprint(w, "[{\"resourceRef\":\"opcua:a\"},]\n")
	}))
	defer server.Close()
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
	}}
	defer transport.CloseIdleConnections()
	driver := &OPCUADriver{http: &http.Client{Transport: transport}}
	err := driver.Watch(context.Background(), 1, sourcestream.SourceDefinition{}, sourcestream.Credential{}, func(Input) error { return nil })
	require.ErrorIs(t, err, ErrProtocol)
}
