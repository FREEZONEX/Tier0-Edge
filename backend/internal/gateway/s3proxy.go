package gateway

import (
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"

	"github.com/zeromicro/go-zero/core/logx"
)

// S3Proxy reverse-proxies object-storage bucket prefixes (e.g. /private/,
// /public/) on the platform entrance to the in-cluster S3 endpoint.
//
// The host-rewrite signing model: the backend issues SigV4 presigned URLs
// against the internal endpoint (e.g. http://rustfs:9000), then rewrites only
// scheme://host to the public entrance before returning them to clients. The
// gateway proxies those requests back to the internal endpoint with
// req.Host rewritten to target.Host and the path untouched, so the Host and
// path the object store verifies are exactly the ones that were signed.
type S3Proxy struct {
	target   *url.URL
	prefixes []string
	proxy    *httputil.ReverseProxy
}

// NewS3Proxy builds an S3 gateway proxy. It returns nil when the storage
// driver is not s3, the endpoint is empty/unparseable, or no bucket name is
// given; callers treat nil as "no S3 proxying" and skip the gateway hook.
func NewS3Proxy(driver, endpoint string, buckets ...string) *S3Proxy {
	if strings.ToLower(strings.TrimSpace(driver)) != "s3" {
		return nil
	}
	raw := strings.TrimSpace(endpoint)
	if raw == "" {
		return nil
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	target, err := url.Parse(raw)
	if err != nil || target.Host == "" {
		return nil
	}
	prefixes := make([]string, 0, len(buckets))
	for _, bucket := range buckets {
		bucket = strings.Trim(strings.TrimSpace(bucket), "/")
		if bucket == "" {
			continue
		}
		prefixes = append(prefixes, "/"+bucket+"/")
	}
	if len(prefixes) == 0 {
		return nil
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	originalDirector := proxy.Director
	proxy.Director = func(req *http.Request) {
		originalDirector(req)
		// Defense-in-depth: never forward caller-supplied Authorization headers
		// to the internal S3 endpoint (TryProxy already rejects them with 403).
		req.Header.Del("Authorization")
		// Align with the saas reverse proxy: the upstream must see the signing
		// host, otherwise SigV4 verification fails. Path and query are left
		// exactly as the client sent them.
		req.Host = target.Host
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		logx.WithContext(r.Context()).Errorf("s3 proxy upstream error path=%s: %v", r.URL.Path, err)
		http.Error(w, "bad gateway", http.StatusBadGateway)
	}
	// 客户端经 public endpoint 跨域直传时，对象存储自身（RustFS/MinIO）默认不
	// 带 CORS 头：这里在代理响应上统一补齐，放行跨域读取并暴露 ETag（前端合并
	// 分片需要），避免依赖对象存储侧的 CORS 配置。
	proxy.ModifyResponse = func(resp *http.Response) error {
		setS3CorsHeaders(resp.Header)
		return nil
	}
	return &S3Proxy{target: target, prefixes: prefixes, proxy: proxy}
}

const (
	s3CorsAllowMethods  = "GET, PUT, POST, HEAD, OPTIONS"
	s3CorsExposeHeaders = "ETag, Content-Length, Content-Type"
	s3CorsMaxAge        = "600"
)

// s3AllowedMethods restricts proxied S3 traffic to presigned/public object
// operations; DELETE is intentionally excluded (deletes happen server-side).
var s3AllowedMethods = map[string]bool{
	http.MethodGet:  true,
	http.MethodHead: true,
	http.MethodPut:  true,
	http.MethodPost: true,
}

// s3BlockedQueryParams enumerates S3 bucket/object admin and listing
// subresources that client presigned/public object flows never use.
// Note: partNumber and uploadId are deliberately NOT blocked because
// filestore.S3Store.SignPutPartURL uses them for presigned multipart PUTs.
var s3BlockedQueryParams = map[string]bool{
	"acl":               true,
	"accelerate":        true,
	"analytics":         true,
	"cors":              true,
	"delete":            true,
	"encryption":        true,
	"inventory":         true,
	"lifecycle":         true,
	"list-type":         true,
	"location":          true,
	"logging":           true,
	"metrics":           true,
	"notification":      true,
	"object-lock":       true,
	"ownershipcontrols": true,
	"policy":            true,
	"policystatus":      true,
	"publicaccessblock": true,
	"replication":       true,
	"requestpayment":    true,
	"tagging":           true,
	"uploads":           true,
	"versioning":        true,
	"versions":          true,
	"website":           true,
}

// setS3CorsHeaders 为对象存储代理响应补齐跨域头。预签名 URL 本身就是访问凭证，
// 允许任意源（*）不会扩大权限面；直传请求不携带 cookie，无需按源回显。
func setS3CorsHeaders(h http.Header) {
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Access-Control-Expose-Headers", s3CorsExposeHeaders)
}

// matchedPrefix returns the configured bucket prefix matching path, if any.
func (p *S3Proxy) matchedPrefix(path string) (string, bool) {
	for _, prefix := range p.prefixes {
		if strings.HasPrefix(path, prefix) {
			return prefix, true
		}
	}
	return "", false
}

// matchesPrefix reports whether the path falls under a proxied bucket prefix.
func (p *S3Proxy) matchesPrefix(path string) bool {
	_, ok := p.matchedPrefix(path)
	return ok
}

// hasBlockedS3Query reports whether rawQuery is malformed or carries any
// bucket-level admin/listing subresource parameter.
func hasBlockedS3Query(rawQuery string) bool {
	if rawQuery == "" {
		return false
	}
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return true
	}
	for key := range values {
		if s3BlockedQueryParams[strings.ToLower(strings.TrimSpace(key))] {
			return true
		}
	}
	return false
}

// serveS3Preflight answers CORS preflight (OPTIONS) for proxied bucket paths.
// 浏览器对跨域 PUT 必发 OPTIONS 预检；对象存储不响应预检，必须由网关代答，
// 否则预检失败、直传 PUT 根本发不出去。
func serveS3Preflight(w http.ResponseWriter, r *http.Request) {
	setS3CorsHeaders(w.Header())
	w.Header().Set("Access-Control-Allow-Methods", s3CorsAllowMethods)
	// 回显预检请求声明的头部（content-type、x-amz-* 等），避免维护硬编码清单。
	if requested := r.Header.Get("Access-Control-Request-Headers"); requested != "" {
		w.Header().Set("Access-Control-Allow-Headers", requested)
	}
	w.Header().Set("Access-Control-Max-Age", s3CorsMaxAge)
	w.WriteHeader(http.StatusNoContent)
}

// TryProxy proxies the request to the object store when its method is an S3
// object operation (GET/HEAD/PUT/POST) and its path starts with one of
// the configured bucket prefixes. OPTIONS 预检不转发，由网关直接代答 CORS。
// It reports whether the request was handled.
// POST 必须放行：预签名 POST（POST policy）直传的 multipart 表单以 POST 提交到
// 桶根路径（无查询参数），否则经 public endpoint 改写后的 postUrl 会落到普通后端路由而上传失败。
func (p *S3Proxy) TryProxy(w http.ResponseWriter, r *http.Request) bool {
	if p == nil {
		return false
	}
	prefix, ok := p.matchedPrefix(r.URL.Path)
	if !ok {
		return false
	}
	// 跨域直传的 OPTIONS 预检由网关代答，不转发给对象存储。
	if r.Method == http.MethodOptions {
		serveS3Preflight(w, r)
		return true
	}
	if !s3AllowedMethods[r.Method] {
		return false
	}
	// Reject any caller-supplied Authorization header: S3Proxy only serves
	// presigned query-auth URLs, presigned POST policies, and public GET/HEAD.
	if len(r.Header.Values("Authorization")) > 0 {
		http.Error(w, "forbidden", http.StatusForbidden)
		return true
	}
	// Reject admin/listing subresources on any bucket or object path.
	if hasBlockedS3Query(r.URL.RawQuery) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return true
	}
	// Bucket-root requests are only valid for presigned POST policy uploads
	// (POST /<bucket>/ with no query string); block GET/HEAD/PUT on bucket root
	// (e.g. ListObjects / HeadBucket / PutBucketPolicy) and POST with queries.
	objectKey := strings.Trim(strings.TrimPrefix(r.URL.Path, prefix), "/")
	if objectKey == "" && (r.Method != http.MethodPost || r.URL.RawQuery != "") {
		http.Error(w, "forbidden", http.StatusForbidden)
		return true
	}
	p.proxy.ServeHTTP(w, r)
	return true
}
