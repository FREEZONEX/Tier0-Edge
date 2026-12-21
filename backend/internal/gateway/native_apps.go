package gateway

import "net/http"

// OpenNativeApp keeps the generated route closed on Edge.
func (*HTTPGateway) OpenNativeApp(w http.ResponseWriter, r *http.Request, _ string) {
	http.NotFound(w, r)
}
