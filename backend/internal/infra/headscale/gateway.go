package headscale

import (
	"crypto/tls"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"strings"
	"time"
)

// ServeGateway exposes Headscale's enrollment/control and relay protocol. The
// administrative API is served only on the private Headscale Service.
func ServeGateway() error {
	upstream := &url.URL{Scheme: "http", Host: "127.0.0.1:8080"}
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	proxy.Transport = &http.Transport{}
	server := &http.Server{
		Addr:              ":8443",
		ReadHeaderTimeout: 10 * time.Second,
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS12},
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requestPath := path.Clean(r.URL.Path)
			_, rest, _ := strings.Cut(requestPath, "/")
			area, _, _ := strings.Cut(rest, "/")
			switch area {
			case "health", "version", "key", "ts2021", "register", "derp", "bootstrap-dns", "generate_204":
				proxy.ServeHTTP(w, r)
			default:
				http.NotFound(w, r)
			}
		}),
	}
	return server.ListenAndServeTLS("/app/headscale-tls/tls.crt", "/app/headscale-tls/tls.key")
}
