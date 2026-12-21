package httpx

import (
	"io"
	"net/http"

	"github.com/felixge/httpsnoop"
)

const hstsHeader = "Strict-Transport-Security"

// WithHSTS applies one transport policy to all HTTP responses at an entrance.
func WithHSTS(next http.Handler, disabled, trustProxyHeaders bool) http.Handler {
	policy := "max-age=31536000"
	if disabled {
		// Revoke the browser's cached policy over HTTPS.
		policy = "max-age=0"
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secure := ForwardedProto(r, trustProxyHeaders) == "https"
		committed := false
		apply := func(status int) {
			if committed {
				return
			}
			if secure {
				w.Header().Set(hstsHeader, policy)
			} else {
				w.Header().Del(hstsHeader)
			}
			committed = status >= 200 || status == http.StatusSwitchingProtocols
		}

		apply(0)
		defer apply(0) // A handler that writes nothing still returns an implicit 200.

		// Normalize upstream headers at commitment. Preserve optional writer
		// interfaces so streaming and WebSocket upgrades still work.
		writer := httpsnoop.Wrap(w, httpsnoop.Hooks{
			WriteHeader: func(writeHeader httpsnoop.WriteHeaderFunc) httpsnoop.WriteHeaderFunc {
				return func(status int) {
					apply(status)
					writeHeader(status)
				}
			},
			Write: func(write httpsnoop.WriteFunc) httpsnoop.WriteFunc {
				return func(data []byte) (int, error) {
					apply(http.StatusOK)
					return write(data)
				}
			},
			Flush: func(flush httpsnoop.FlushFunc) httpsnoop.FlushFunc {
				return func() {
					apply(http.StatusOK)
					flush()
				}
			},
			ReadFrom: func(readFrom httpsnoop.ReadFromFunc) httpsnoop.ReadFromFunc {
				return func(src io.Reader) (int64, error) {
					apply(http.StatusOK)
					return readFrom(src)
				}
			},
		})
		next.ServeHTTP(writer, r)
	})
}
