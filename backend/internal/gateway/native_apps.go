package gateway

import (
	"backend/internal/domain/auth"
	"backend/internal/domain/common"
	"backend/internal/domain/unsv2"
	"backend/internal/httpx"
	"backend/internal/product"
	"backend/internal/repo"
	"backend/internal/runtimeenv"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"backend/internal/appgateway"

	"github.com/google/uuid"
)

type NativeAppResolver interface{ Resolve(string) (int, error) }

var nativeAppTransport = &http.Transport{Proxy: nil, IdleConnTimeout: 30 * time.Second, MaxIdleConns: 64, MaxIdleConnsPerHost: 4}

func (g *HTTPGateway) BindNativeApps(apps NativeAppResolver) { g.nativeApps = apps }

func (g *HTTPGateway) handleNativeApp(w http.ResponseWriter, r *http.Request) bool {
	if r.URL.Path == "/__tier0/runtime.js" && g.nativeApps != nil && product.ProfileFor(runtimeenv.Edition()).AllowsCapability("app") {
		// Native Apps do not use Cloud presence or sandbox sleep/resume. The
		// SDK explicitly supports an absent page runtime. Serve an empty script
		// instead of falling through to the management SPA's HTML document.
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusNoContent)
		return true
	}
	entry, dedicated := r.Context().Value(nativeEntryContextKey{}).(nativeEntryContext)
	rootMount := dedicated && entry.rootMount && entry.appID != ""
	rootAsset := false
	if !rootMount && !strings.HasPrefix(r.URL.Path, "/apps/") {
		// Cloud Apps can reference files in public/ with root-absolute URLs.
		// Resolve only a file declared by the referring local App, then pass
		// through the same session and live role checks as its mounted URL.
		files, ok := g.nativeApps.(interface{ PublicFiles(string) []string })
		ref, err := url.Parse(r.Referer())
		reserved := strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/openapi/") || r.URL.Path == "/runtime-env.js"
		if !ok || reserved || r.Method != http.MethodGet && r.Method != http.MethodHead || err != nil || !strings.EqualFold(ref.Host, r.Host) || !strings.HasPrefix(ref.Path, "/apps/") {
			return false
		}
		id := strings.SplitN(strings.TrimPrefix(ref.Path, "/apps/"), "/", 2)[0]
		if !slices.Contains(files.PublicFiles(id), r.URL.Path) {
			return false
		}
		r = r.Clone(r.Context())
		copiedURL := *r.URL
		r.URL = &copiedURL
		r.URL.Path = "/apps/" + id + r.URL.Path
		r.URL.RawPath = ""
		rootAsset = true
	}
	if !product.ProfileFor(runtimeenv.Edition()).AllowsCapability("app") {
		g.nativeAppError(w, r, http.StatusNotFound, "404 page not found")
		return true
	}
	w.Header().Set("Referrer-Policy", "same-origin")
	if g.nativeApps == nil {
		g.nativeAppError(w, r, http.StatusServiceUnavailable, "Native App runtime is unavailable")
		return true
	}
	id := entry.appID
	if !rootMount {
		parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/apps/"), "/", 2)
		id = parts[0]
	}
	if _, err := uuid.Parse(id); err != nil {
		g.nativeAppError(w, r, http.StatusNotFound, "404 page not found")
		return true
	}
	authRequest := r.Clone(r.Context())
	authURL := *r.URL
	authURL.RawQuery = ""
	authRequest.URL = &authURL
	if nativeSessionToken(authRequest) == "" {
		if cookie, e := r.Cookie(nativeCookieName(id)); e == nil {
			origin := g.nativeRequestOrigin(r)
			grant, e := g.openNativeEntry(cookie.Value, "cookie/"+id+"/"+origin)
			if e == nil && grant.AppID == id && grant.Audience == origin {
				authRequest.Header.Set("Authorization", "Bearer "+grant.Token)
			}
		}
	}
	subject, err := g.auth.AuthenticateRequest(authRequest)
	if err != nil || subject.AuthType != "session" {
		if !rootAsset && isNativeAppDocument(r) {
			entryBase := "/apps/" + id + "/"
			if rootMount {
				entryBase = "/"
			}
			if next, err := safeNativeNext(id, entryBase, r.URL.RequestURI()); err == nil {
				g.redirectNativeLogin(w, r, nativeLoginReturnPath(next))
				return true
			}
		}
		http.Error(w, "Sign in to Tier0 to open this App", http.StatusUnauthorized)
		return true
	}
	permissionPath := r.URL.Path
	if rootMount {
		base := "/apps/" + id
		if r.URL.Path != base && !strings.HasPrefix(r.URL.Path, base+"/") {
			permissionPath = base + r.URL.Path
		}
	}
	allowed, _, err := g.permission.Allow(r.Context(), subject, "gateway", r.Method, permissionPath)
	if err != nil || !allowed {
		g.nativeAppError(w, r, http.StatusForbidden, "App access is forbidden")
		return true
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		u, e := url.Parse(origin)
		if e != nil || !strings.EqualFold(u.Host, r.Host) {
			g.nativeAppError(w, r, http.StatusForbidden, "Cross-origin App access is forbidden")
			return true
		}
	}
	roles, err := unsv2.ResolveNativeAppRoles(r.Context(), id, subject.UserID)
	if err != nil {
		switch {
		case errors.Is(err, repo.ErrNotFound):
			g.nativeAppError(w, r, http.StatusNotFound, "404 page not found")
		case errors.Is(err, unsv2.ErrNativeAppAccess):
			g.nativeAppError(w, r, http.StatusForbidden, "App access is forbidden")
		default:
			g.nativeAppError(w, r, http.StatusServiceUnavailable, "App access check unavailable")
		}
		return true
	}
	roleKeys := make([]string, len(roles))
	for i, r := range roles {
		roleKeys[i] = r.ID
	}
	if rootAsset {
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Add("Vary", "Referer")
		http.Redirect(w, r, r.URL.RequestURI(), http.StatusTemporaryRedirect)
		return true
	}
	ctx, cancel, err := g.auth.WatchBrowserSession(authRequest)
	if err != nil {
		status := http.StatusServiceUnavailable
		if auth.IsUnauthorized(err) {
			status = http.StatusUnauthorized
		}
		g.nativeAppError(w, r, status, "App session is unavailable")
		return true
	}
	defer cancel()
	r = r.WithContext(ctx)
	var target *url.URL
	var runtimeHeaders http.Header
	if resolver, ok := g.nativeApps.(interface {
		Upstream(string) (*url.URL, http.Header, error)
	}); ok {
		target, runtimeHeaders, err = resolver.Upstream(id)
	} else {
		var port int
		port, err = g.nativeApps.Resolve(id)
		target = &url.URL{Scheme: "http", Host: fmt.Sprintf("127.0.0.1:%d", port)}
	}
	if err != nil {
		g.nativeAppError(w, r, http.StatusServiceUnavailable, "App is not running")
		return true
	}
	base := "/apps/" + id
	proxyPath := r.URL.Path
	if !rootMount {
		if files, ok := g.nativeApps.(interface{ PublicFiles(string) []string }); ok && slices.Contains(files.PublicFiles(id), strings.TrimPrefix(r.URL.Path, base)) {
			proxyPath = strings.TrimPrefix(r.URL.Path, base)
		}
		if assets, ok := g.nativeApps.(interface{ StaticPrefixes(string) []string }); ok {
			for _, prefix := range assets.StaticPrefixes(id) {
				if relative := strings.TrimPrefix(r.URL.Path, base); strings.HasPrefix(relative, prefix) {
					proxyPath = relative
					break
				}
			}
		}
	}
	proxy := &httputil.ReverseProxy{Transport: nativeAppTransport, FlushInterval: -1}
	if proxyPath != r.URL.Path && (r.Method == http.MethodGet || r.Method == http.MethodHead) && r.ContentLength == 0 {
		proxy.Transport = nativeAssetTransport{mountedPath: r.URL.Path, rawPath: r.URL.RawPath}
	}
	proxy.Rewrite = func(pr *httputil.ProxyRequest) {
		req := pr.Out
		req.URL.Scheme = target.Scheme
		req.URL.Host = target.Host
		if proxyPath != req.URL.Path {
			req.URL.Path, req.URL.RawPath = proxyPath, ""
		}
		req.Header.Del("Authorization")
		req.Header.Del("X-API-Key")
		appgateway.StripInjectedHeaders(req)
		req.Header.Del("X-Tier0-Runtime-Token")
		for key, values := range runtimeHeaders {
			req.Header[key] = values
		}
		appgateway.SetRuntimeRoleHeaders(req, roleKeys)
		// This header is constructed only after authenticating the local session
		// and resolving current workspace membership and App roles. Never forward
		// a caller-supplied Cloud visitor or source workspace identity.
		visitorClaims := map[string]any{
			"ws": strconv.FormatInt(common.PlatformWorkspaceID, 10), "app": id,
			"runtime": "deployed", "sub_type": "employee", "sub": strconv.FormatInt(subject.UserID, 10),
			"grant":     fmt.Sprintf("workspace/%d/member/%d/app/%s", common.PlatformWorkspaceID, subject.UserID, id),
			"app_roles": roleKeys,
		}
		if activeRole := req.Header.Get("X-Tier0-Active-Role"); activeRole != "" {
			visitorClaims["active_role"] = activeRole
		}
		visitor, _ := json.Marshal(visitorClaims)
		req.Header.Set("X-Tier0-Visitor", base64.RawURLEncoding.EncodeToString(visitor))
		identity, _ := json.Marshal(map[string]string{"userID": strconv.FormatInt(subject.UserID, 10), "userName": subject.UserName, "role": req.Header.Get("X-Tier0-Active-Role")})
		req.Header.Set("user", string(identity))
		req.Header.Del("Cookie")
		for _, cookie := range r.Cookies() {
			if !nativePlatformCookie(cookie.Name) {
				req.AddCookie(cookie)
			}
		}
		scheme, publicHost := httpx.Authority(r, g.config.TrustProxyHeaders)
		if entry, ok := r.Context().Value(nativeEntryContextKey{}).(nativeEntryContext); ok {
			if public, e := url.Parse(entry.origin); e == nil {
				publicHost = public.Host
				scheme = public.Scheme
			}
		}
		// The URL still dials the registered runtime. Preserve the browser-facing
		// authority for App servers that reconstruct their request URL from Host.
		req.Host = publicHost
		req.Header.Set("X-Forwarded-Host", publicHost)
		req.Header.Set("X-Forwarded-Proto", scheme)
		req.Header.Set("X-Forwarded-Scheme", scheme)
		if rootMount {
			req.Header.Del("X-Forwarded-Prefix")
		} else {
			req.Header.Set("X-Forwarded-Prefix", base)
		}
		req.Header.Set("X-Forwarded-For", "")
	}
	proxy.ModifyResponse = func(resp *http.Response) error {
		cookies := resp.Cookies()
		resp.Header.Del("Set-Cookie")
		for _, cookie := range cookies {
			if nativePlatformCookie(cookie.Name) {
				continue
			}
			cookie.Domain = ""
			if _, dedicated := r.Context().Value(nativeEntryContextKey{}).(nativeEntryContext); dedicated {
				cookie.Path = "/"
			} else if !strings.HasPrefix(cookie.Path, base+"/") {
				cookie.Path = base + "/"
			}
			resp.Header.Add("Set-Cookie", cookie.String())
		}
		if location := resp.Header.Get("Location"); location != "" {
			u, e := url.Parse(location)
			if e == nil {
				if u.Host == target.Host {
					u.Scheme = ""
					u.Host = ""
				}
				if !rootMount && u.Host == "" && strings.HasPrefix(u.Path, "/") && !strings.HasPrefix(u.Path, base+"/") && u.Path != base {
					u.Path = base + u.Path
				}
				resp.Header.Set("Location", u.String())
			}
		}
		return nil
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, _ error) {
		g.nativeAppError(w, r, http.StatusBadGateway, "App connection unavailable")
	}
	proxy.ServeHTTP(w, r)
	return true
}

// Most Apps serve static files at the root. Base-aware servers can redirect
// that request back to the very same mounted URL the browser just requested.
type nativeAssetTransport struct {
	mountedPath, rawPath string
}

func (t nativeAssetTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := nativeAppTransport.RoundTrip(req)
	if err != nil || (resp.StatusCode != http.StatusTemporaryRedirect && resp.StatusCode != http.StatusPermanentRedirect) {
		return resp, err
	}
	u, err := url.Parse(resp.Header.Get("Location"))
	if err != nil || u.IsAbs() || u.Host != "" || u.Path != t.mountedPath || (u.RawQuery != "" && u.RawQuery != req.URL.RawQuery) {
		return resp, nil
	}

	// Retry once on the authorized upstream, never dialing a redirect target.
	resp.Body.Close()
	mounted := req.Clone(req.Context())
	mounted.URL.Path, mounted.URL.RawPath = t.mountedPath, t.rawPath
	return nativeAppTransport.RoundTrip(mounted)
}

// Dedicated App hosts serve the App on /, so their recovery link must open the platform.
func (g *HTTPGateway) nativeAppHome(r *http.Request) string {
	if _, dedicated := r.Context().Value(nativeEntryContextKey{}).(nativeEntryContext); dedicated {
		return g.nativeMainOrigin(r) + "/launchpad"
	}
	return "/launchpad"
}

func (g *HTTPGateway) nativeAppError(w http.ResponseWriter, r *http.Request, status int, message string) {
	writeNativeAppPageError(w, r, status, message, g.nativeAppHome(r))
}
