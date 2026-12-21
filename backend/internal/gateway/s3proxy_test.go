package gateway

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

func newTestS3Proxy(t *testing.T, upstream *httptest.Server) *S3Proxy {
	t.Helper()
	p := NewS3Proxy("s3", upstream.URL, "tier0-files-private", "tier0-files-public")
	if p == nil {
		t.Fatal("NewS3Proxy returned nil")
	}
	return p
}

func TestTryProxyOptionsPreflight(t *testing.T) {
	upstreamHit := false
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHit = true
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	p := newTestS3Proxy(t, upstream)
	req := httptest.NewRequest(http.MethodOptions, "/tier0-files-private/2/assets/x.zip", nil)
	req.Header.Set("Access-Control-Request-Method", "PUT")
	req.Header.Set("Access-Control-Request-Headers", "content-type")
	rec := httptest.NewRecorder()

	if !p.TryProxy(rec, req) {
		t.Fatal("TryProxy should handle OPTIONS for bucket prefix")
	}
	if upstreamHit {
		t.Fatal("preflight must not be forwarded to the object store")
	}
	if rec.Code != http.StatusNoContent {
		t.Fatalf("preflight status = %d, want 204", rec.Code)
	}
	h := rec.Header()
	if got := h.Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("Allow-Origin = %q, want *", got)
	}
	if got := h.Get("Access-Control-Allow-Methods"); got != s3CorsAllowMethods {
		t.Fatalf("Allow-Methods = %q", got)
	}
	if got := h.Get("Access-Control-Allow-Headers"); got != "content-type" {
		t.Fatalf("Allow-Headers should echo requested headers, got %q", got)
	}
	if got := h.Get("Access-Control-Expose-Headers"); got != s3CorsExposeHeaders {
		t.Fatalf("Expose-Headers = %q", got)
	}
}

func TestTryProxyProxiedResponseCarriesCorsAndEtag(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"abc123"`)
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	p := newTestS3Proxy(t, upstream)
	req := httptest.NewRequest(http.MethodPut, "/tier0-files-private/2/assets/x.zip", nil)
	rec := httptest.NewRecorder()

	if !p.TryProxy(rec, req) {
		t.Fatal("TryProxy should proxy PUT for bucket prefix")
	}
	h := rec.Header()
	if got := h.Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("Allow-Origin = %q, want *", got)
	}
	if got := h.Get("Access-Control-Expose-Headers"); got != s3CorsExposeHeaders {
		t.Fatalf("Expose-Headers = %q, want %q", got, s3CorsExposeHeaders)
	}
	if got := h.Get("ETag"); got != `"abc123"` {
		t.Fatalf("upstream ETag should be preserved, got %q", got)
	}
}

func TestTryProxyNonMatchingPathAndMethod(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer upstream.Close()

	p := newTestS3Proxy(t, upstream)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodOptions, "/api/core/assets", nil)
	if p.TryProxy(rec, req) {
		t.Fatal("non-bucket path must not be handled")
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPatch, "/tier0-files-private/2/assets/x.zip", nil)
	if p.TryProxy(rec, req) {
		t.Fatal("non-S3 method must not be handled")
	}
}

func TestNewS3ProxyNilCases(t *testing.T) {
	if NewS3Proxy("local", "http://rustfs:9000", "b") != nil {
		t.Fatal("non-s3 driver must return nil")
	}
	if NewS3Proxy("s3", "", "b") != nil {
		t.Fatal("empty endpoint must return nil")
	}
	if NewS3Proxy("s3", "http://rustfs:9000") != nil {
		t.Fatal("no buckets must return nil")
	}
}

func TestMatchesPrefix(t *testing.T) {
	u, _ := url.Parse("http://rustfs:9000")
	p := &S3Proxy{target: u, prefixes: []string{"/private/", "/public/"}}
	if !p.matchesPrefix("/private/a/b") || !p.matchesPrefix("/public/x") {
		t.Fatal("matching prefixes not detected")
	}
	if p.matchesPrefix("/private") || p.matchesPrefix("/other/x") {
		t.Fatal("non-matching prefixes detected")
	}
}

func TestTryProxyDefenseInDepthRejections(t *testing.T) {
	upstreamHit := false
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHit = true
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	p := newTestS3Proxy(t, upstream)

	// 1. Caller-supplied Authorization header must be rejected with 403.
	for _, tc := range []struct {
		name   string
		method string
		target string
		auth   string
	}{
		{"sigv4 get", http.MethodGet, "/tier0-files-private/2/assets/x.zip", "AWS4-HMAC-SHA256 Credential=AKIA/20260101/us-east-1/s3/aws4_request"},
		{"sigv4 put", http.MethodPut, "/tier0-files-private/2/assets/x.zip", "AWS4-HMAC-SHA256 Credential=AKIA/20260101/us-east-1/s3/aws4_request"},
		{"bearer post", http.MethodPost, "/tier0-files-private/", "Bearer leaked-token"},
		{"empty auth header", http.MethodGet, "/tier0-files-public/avatar.png", ""},
	} {
		t.Run("auth_"+tc.name, func(t *testing.T) {
			upstreamHit = false
			req := httptest.NewRequest(tc.method, tc.target, nil)
			req.Header.Set("Authorization", tc.auth)
			rec := httptest.NewRecorder()
			if !p.TryProxy(rec, req) {
				t.Fatalf("expected TryProxy to intercept and reject %s %s", tc.method, tc.target)
			}
			if rec.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403", rec.Code)
			}
			if upstreamHit {
				t.Fatal("rejected request must not reach upstream")
			}
		})
	}

	// 2. DELETE must not be proxied.
	t.Run("delete_rejected", func(t *testing.T) {
		upstreamHit = false
		req := httptest.NewRequest(http.MethodDelete, "/tier0-files-private/2/assets/x.zip", nil)
		rec := httptest.NewRecorder()
		if p.TryProxy(rec, req) {
			t.Fatal("DELETE must not be handled by S3Proxy")
		}
		if upstreamHit {
			t.Fatal("DELETE must not reach upstream")
		}
	})

	// 3. Bucket-level admin/listing queries and bucket-root reads/puts must be rejected with 403.
	for _, tc := range []struct {
		name   string
		method string
		target string
	}{
		{"list-type v2", http.MethodGet, "/tier0-files-private/?list-type=2"},
		{"list v1 bucket root", http.MethodGet, "/tier0-files-private/"},
		{"head bucket root", http.MethodHead, "/tier0-files-private/"},
		{"put bucket policy", http.MethodPut, "/tier0-files-private/?policy"},
		{"put bucket acl", http.MethodPut, "/tier0-files-private/?acl"},
		{"put bucket cors", http.MethodPut, "/tier0-files-private/?cors"},
		{"get bucket lifecycle", http.MethodGet, "/tier0-files-private/?lifecycle"},
		{"get bucket encryption", http.MethodGet, "/tier0-files-private/?encryption"},
		{"get bucket versioning", http.MethodGet, "/tier0-files-private/?versioning"},
		{"get bucket location", http.MethodGet, "/tier0-files-private/?location"},
		{"get bucket logging", http.MethodGet, "/tier0-files-private/?logging"},
		{"get bucket notification", http.MethodGet, "/tier0-files-private/?notification"},
		{"get bucket replication", http.MethodGet, "/tier0-files-private/?replication"},
		{"get bucket tagging", http.MethodGet, "/tier0-files-private/?tagging"},
		{"get bucket versions", http.MethodGet, "/tier0-files-private/?versions"},
		{"list multipart uploads", http.MethodGet, "/tier0-files-private/?uploads"},
		{"batch delete post", http.MethodPost, "/tier0-files-private/?delete"},
		{"object acl query", http.MethodGet, "/tier0-files-private/a/b.txt?acl"},
		{"object tagging query", http.MethodPut, "/tier0-files-private/a/b.txt?TAGGING"},
		{"object uploads query", http.MethodPost, "/tier0-files-private/a/b.txt?uploads"},
		{"put bucket root", http.MethodPut, "/tier0-files-private/"},
	} {
		t.Run("admin_"+tc.name, func(t *testing.T) {
			upstreamHit = false
			req := httptest.NewRequest(tc.method, tc.target, nil)
			rec := httptest.NewRecorder()
			if !p.TryProxy(rec, req) {
				t.Fatalf("expected TryProxy to intercept and reject %s %s", tc.method, tc.target)
			}
			if rec.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403 for %s %s", rec.Code, tc.method, tc.target)
			}
			if upstreamHit {
				t.Fatalf("admin/listing request %s %s must not reach upstream", tc.method, tc.target)
			}
		})
	}
}

func TestTryProxyPresignedAndPublicFlowsAllowed(t *testing.T) {
	var lastMethod, lastPath, lastQuery string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastMethod = r.Method
		lastPath = r.URL.Path
		lastQuery = r.URL.RawQuery
		w.Header().Set("ETag", `"part-etag-1"`)
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	p := newTestS3Proxy(t, upstream)

	for _, tc := range []struct {
		name   string
		method string
		target string
	}{
		{"presigned_get", http.MethodGet, "/tier0-files-private/2/assets/x.zip?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Signature=deadbeef&response-content-disposition=attachment"},
		{"presigned_head", http.MethodHead, "/tier0-files-private/2/assets/x.zip?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Signature=deadbeef"},
		{"presigned_put_part", http.MethodPut, "/tier0-files-private/2/assets/x.zip?partNumber=3&uploadId=upload-abc&X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Signature=deadbeef"},
		{"presigned_post_policy", http.MethodPost, "/tier0-files-private/"},
		{"public_get", http.MethodGet, "/tier0-files-public/avatar.png"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lastMethod, lastPath, lastQuery = "", "", ""
			req := httptest.NewRequest(tc.method, tc.target, nil)
			rec := httptest.NewRecorder()
			if !p.TryProxy(rec, req) {
				t.Fatalf("TryProxy should allow %s %s", tc.method, tc.target)
			}
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			if lastMethod != tc.method {
				t.Fatalf("upstream method = %q, want %q", lastMethod, tc.method)
			}
			parsed, _ := url.Parse(tc.target)
			if lastPath != parsed.Path || lastQuery != parsed.RawQuery {
				t.Fatalf("upstream got path=%q query=%q, want path=%q query=%q", lastPath, lastQuery, parsed.Path, parsed.RawQuery)
			}
		})
	}
}
