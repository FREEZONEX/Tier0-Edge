package gateway

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"backend/internal/appgateway"
	"backend/internal/config"
	"backend/internal/contextx"
	"backend/internal/domain/unsv2"
	"backend/internal/infra/cache"
	"backend/internal/repo"
	"github.com/google/uuid"
)

const nativeBridgePrefix = "/__tier0/native-entry/"
const nativeOpenPrefix = "/api/core/app-runtime/apps/"
const nativeBridgeCookiePrefix = "tier0_native_"

type nativeEntryContextKey struct{}
type nativeEntryContext struct {
	appID, origin string
	rootMount     bool
}
type nativeEntryGrant struct {
	AppID    string `json:"app"`
	Audience string `json:"audience"`
	Token    string `json:"token"`
	Expires  int64  `json:"expires"`
	Next     string `json:"next"`
}

func (g *HTTPGateway) BindNativeEntries(entries *appgateway.Gateway, store *cache.Client, key, externalHTTPBaseURL string) {
	g.nativeEntries = entries
	g.nativeEntryStore = store
	g.nativeEntryKey = key
	g.nativeEntryConfig = nativeEntryGatewayConfig(entries.NativeConfig(), externalHTTPBaseURL)
	entries.BindNativeHandler(g.handleDedicatedNativeApp)
}

// A separate cluster collaboration domain is not a login origin. Only borrow
// its published port when it describes the very same configured platform host.
func nativeEntryGatewayConfig(c config.AppGatewayConfig, externalHTTPBaseURL string) config.AppGatewayConfig {
	if c.ExternalPort != 0 || c.ExternalHost == "" {
		return c
	}
	public, err := url.Parse(strings.TrimSuffix(externalHTTPBaseURL, "/"))
	if err != nil || public.User != nil || public.Path != "" || public.RawQuery != "" || public.Fragment != "" ||
		!strings.EqualFold(public.Hostname(), strings.Trim(c.ExternalHost, "[]")) ||
		public.Scheme != config.NormalizeAppGatewayScheme(c.Scheme) {
		return c
	}
	if port, err := strconv.Atoi(public.Port()); err == nil && port > 0 && port <= 65535 {
		c.ExternalPort = port
	}
	return c
}

func canonicalNativeOrigin(value string) (string, error) {
	u, err := url.Parse(value)
	if err != nil || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.RawQuery != "" || u.Fragment != "" || u.Path != "" {
		return "", errors.New("invalid App origin")
	}
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if port != "" && !(port == "80" && u.Scheme == "http") && !(port == "443" && u.Scheme == "https") {
		host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return u.Scheme + "://" + host, nil
}
func (g *HTTPGateway) nativeRequestOrigin(r *http.Request) string {
	scheme := g.nativeEntryConfig.Scheme
	if scheme == "" {
		scheme = "http"
	}
	if r.TLS != nil {
		scheme = "https"
	}
	origin, _ := canonicalNativeOrigin(scheme + "://" + r.Host)
	return origin
}

func nativeLoopbackHost(host string) bool {
	return strings.EqualFold(strings.TrimSuffix(host, "."), "localhost") || net.ParseIP(host).IsLoopback()
}
func (g *HTTPGateway) nativeMainOrigin(r *http.Request) string {
	// The main listener serves path-mode Apps on its own origin, including
	// aliases and nonstandard ports. Dedicated listeners need the configured
	// platform authority; their incoming Host names the App itself.
	if _, dedicated := r.Context().Value(nativeEntryContextKey{}).(nativeEntryContext); !dedicated {
		return g.nativeRequestOrigin(r)
	}
	c := g.nativeEntryConfig
	if c.ExternalHost != "" {
		returnOrigin := config.NormalizeAppGatewayScheme(c.Scheme) + "://" + config.AppGatewayPublicAuthority(c, c.ExternalHost)
		if origin, err := canonicalNativeOrigin(returnOrigin); err == nil {
			return origin
		}
	}
	if origin, err := canonicalNativeOrigin(config.ExternalSSOBaseURL(c)); err == nil {
		return origin
	}
	return ""
}

// A login return URL can reach SSO state and browser history. Preserve the
// App's navigation filters, dropping credentials before relaying the path.
func nativeLoginReturnPath(next string) string {
	path, raw, ok := strings.Cut(next, "?")
	if !ok {
		return next
	}
	query, err := url.ParseQuery(raw)
	if err != nil {
		return path
	}
	for key := range query {
		switch strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(key, "_", ""), "-", "")) {
		case "token", "accesstoken", "refreshtoken", "idtoken", "apikey", "xapikey", "authorization", "password", "secret", "clientsecret", "ticket", "ssoticket", "code", "edgesession", "appauthtoken":
			query.Del(key)
		}
	}
	if len(query) == 0 {
		return path
	}
	return path + "?" + query.Encode()
}

func (g *HTTPGateway) redirectNativeLogin(w http.ResponseWriter, r *http.Request, next string) {
	login, err := url.Parse(g.nativeEntryConfig.LoginURL)
	if err != nil || login.String() == "" {
		login = &url.URL{Path: "/tier0-login"}
	}
	query := login.Query()
	query.Set("redirectUri", next)
	login.RawQuery = query.Encode()
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.Redirect(w, r, login.String(), http.StatusSeeOther)
}
func nativeCookieName(appID string) string {
	return nativeBridgeCookiePrefix + strings.ReplaceAll(appID, "-", "")
}
func nativePlatformCookie(name string) bool {
	return name == "edge_session" || name == "edge_session_hint" || name == "app_auth_token" || strings.HasPrefix(name, "oidc_sso_") || strings.HasPrefix(name, "microsoft_sso_") || strings.HasPrefix(name, nativeBridgeCookiePrefix)
}

func (g *HTTPGateway) sealNativeEntry(value nativeEntryGrant, purpose string) (string, error) {
	if len(g.nativeEntryKey) < 24 {
		return "", errors.New("App session bridge is unavailable")
	}
	key := sha256.Sum256([]byte("tier0/native-entry/v1\x00" + g.nativeEntryKey))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return "", err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err = rand.Read(nonce); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(aead.Seal(nonce, nonce, raw, []byte(purpose))), nil
}
func (g *HTTPGateway) openNativeEntry(value, purpose string) (nativeEntryGrant, error) {
	return g.openNativeEntryAt(value, purpose, time.Now())
}
func (g *HTTPGateway) openNativeEntryAt(value, purpose string, now time.Time) (nativeEntryGrant, error) {
	var grant nativeEntryGrant
	if len(g.nativeEntryKey) < 24 {
		return grant, errors.New("App session bridge is unavailable")
	}
	key := sha256.Sum256([]byte("tier0/native-entry/v1\x00" + g.nativeEntryKey))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return grant, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return grant, err
	}
	raw, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil || len(raw) < aead.NonceSize()+aead.Overhead() {
		return grant, errors.New("invalid App entry")
	}
	decoded, err := aead.Open(nil, raw[:aead.NonceSize()], raw[aead.NonceSize():], []byte(purpose))
	if err != nil || json.Unmarshal(decoded, &grant) != nil || grant.Token == "" || grant.Expires <= now.Unix() {
		return grant, errors.New("invalid App entry")
	}
	return grant, nil
}
func nativeSessionToken(r *http.Request) string {
	fields := strings.Fields(r.Header.Get("Authorization"))
	if len(fields) == 2 && strings.EqualFold(fields[0], "Bearer") {
		return fields[1]
	}
	if c, err := r.Cookie("edge_session"); err == nil {
		return c.Value
	}
	return ""
}
func (g *HTTPGateway) nativeEntryURLs(ctx context.Context, id string, r *http.Request) ([]string, error) {
	provider, ok := g.nativeApps.(interface {
		EntryURLs(context.Context, string, string) ([]string, error)
	})
	if !ok {
		return nil, errors.New("App entry is unavailable")
	}
	return provider.EntryURLs(ctx, id, g.nativeMainOrigin(r))
}
func (g *HTTPGateway) nativeEntryAllowed(ctx context.Context, id, token string) (contextx.Subject, time.Time, error) {
	if g.auth == nil || g.permission == nil || g.nativeApps == nil {
		return contextx.Subject{}, time.Time{}, errors.New("App entry is unavailable")
	}
	subject, expires, err := g.auth.ValidateMiniEntrySession(ctx, token)
	if err != nil {
		return subject, expires, err
	}
	allowed, _, err := g.permission.Allow(ctx, subject, "gateway", http.MethodGet, "/apps/"+id+"/")
	if err != nil || !allowed {
		return subject, expires, errors.New("App access is forbidden")
	}
	_, err = unsv2.ResolveNativeAppRoles(ctx, id, subject.UserID)
	return subject, expires, err
}
func safeNativeNext(id, entryPath, next string) (string, error) {
	if next == "" {
		next = entryPath
	}
	if next == "" {
		next = "/"
	}
	u, err := url.Parse(next)
	if len(next) > 4096 || strings.ContainsAny(next, "\\\x00\r\n") || err != nil || u.IsAbs() || u.Host != "" || u.Fragment != "" || !strings.HasPrefix(u.Path, "/") {
		return "", errors.New("invalid App path")
	}
	base := "/apps/" + id
	probe := u.Path
	for depth := 0; depth < 5; depth++ {
		if strings.HasPrefix(probe, "//") || strings.ContainsAny(probe, "\\\x00\r\n") {
			return "", errors.New("invalid App path")
		}
		for _, segment := range strings.Split(probe, "/") {
			if segment == "." || segment == ".." {
				return "", errors.New("invalid App path")
			}
		}
		if strings.HasPrefix(probe, "/apps/") && probe != base && !strings.HasPrefix(probe, base+"/") {
			return "", errors.New("invalid App path")
		}
		decoded, decodeErr := url.PathUnescape(probe)
		if decodeErr != nil {
			return "", errors.New("invalid App path")
		}
		if decoded == probe {
			break
		}
		if depth == 4 {
			return "", errors.New("invalid App path")
		}
		probe = decoded
	}
	if strings.HasPrefix(entryPath, base) && u.Path != base && !strings.HasPrefix(u.Path, base+"/") {
		u.Path = base + u.Path
		u.RawPath = ""
	}
	return u.RequestURI(), nil
}

// OpenNativeApp is an authenticated redirect, never a caller-selected proxy.
// It is also intercepted before generated middleware to support normal sign-in.
func (g *HTTPGateway) OpenNativeApp(w http.ResponseWriter, r *http.Request, id string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", 405)
		return
	}
	if _, err := uuid.Parse(id); err != nil || g.nativeApps == nil || g.auth == nil {
		g.nativeAppError(w, r, http.StatusNotFound, "404 page not found")
		return
	}
	query := r.URL.Query()
	if len(query["origin"]) > 1 || len(query["path"]) > 1 {
		g.nativeAppError(w, r, 400, "Invalid App entry")
		return
	}
	entries, err := g.nativeEntryURLs(r.Context(), id, r)
	if err != nil || len(entries) == 0 {
		if errors.Is(err, repo.ErrNotFound) && isNativeAppDocument(r) {
			g.nativeAppError(w, r, http.StatusNotFound, "404 page not found")
			return
		}
		g.nativeAppError(w, r, 503, "App entry is unavailable")
		return
	}
	selected := entries[0]
	requested := query.Get("origin")
	if requested != "" {
		requested, err = canonicalNativeOrigin(requested)
		if err != nil {
			g.nativeAppError(w, r, 400, "Invalid App origin")
			return
		}
		selected = ""
		for _, entry := range entries {
			u, e := url.Parse(entry)
			if e == nil {
				origin, _ := canonicalNativeOrigin(u.Scheme + "://" + u.Host)
				if origin == requested {
					selected = entry
					break
				}
			}
		}
		if selected == "" {
			g.nativeAppError(w, r, 400, "Invalid App origin")
			return
		}
	}
	target, err := url.Parse(selected)
	if err != nil {
		g.nativeAppError(w, r, 503, "App entry is unavailable")
		return
	}
	audience, err := canonicalNativeOrigin(target.Scheme + "://" + target.Host)
	if err != nil {
		g.nativeAppError(w, r, 503, "App entry is unavailable")
		return
	}
	requestOrigin := g.nativeRequestOrigin(r)
	entryPath := target.Path
	// A loopback port belongs to the browser's machine. Remote Launchpad users
	// can open the existing platform mount without sending a ticket to an alias.
	if requested == "" && requestOrigin != "" && target.Port() != "" && target.Path == "/" && nativeLoopbackHost(target.Hostname()) {
		requestURL := url.URL{Host: r.Host}
		if !nativeLoopbackHost(requestURL.Hostname()) {
			audience = requestOrigin
			entryPath = "/apps/" + id + "/"
		}
	}
	next, err := safeNativeNext(id, entryPath, query.Get("path"))
	if err != nil {
		g.nativeAppError(w, r, 400, "Invalid App path")
		return
	}
	token := nativeSessionToken(r)
	if _, _, err := g.auth.ValidateMiniEntrySession(r.Context(), token); err != nil {
		if !isNativeAppDocument(r) {
			http.Error(w, "Sign in to Tier0 to open this App", http.StatusUnauthorized)
			return
		}
		relay := &url.URL{Path: nativeOpenPrefix + id + "/open"}
		preserved := url.Values{}
		if requested != "" {
			preserved.Set("origin", requested)
		}
		if query.Get("path") != "" {
			preserved.Set("path", nativeLoginReturnPath(next))
		}
		relay.RawQuery = preserved.Encode()
		g.redirectNativeLogin(w, r, relay.String())
		return
	}
	_, expires, err := g.nativeEntryAllowed(r.Context(), id, token)
	if err != nil {
		g.nativeAppError(w, r, 403, "App access is forbidden")
		return
	}
	if _, err = g.nativeApps.Resolve(id); err != nil {
		g.nativeAppError(w, r, 503, "App is not running")
		return
	}
	if audience == requestOrigin {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	if g.nativeEntryStore == nil {
		g.nativeAppError(w, r, 503, "App session bridge is unavailable")
		return
	}
	random := make([]byte, 32)
	if _, err = rand.Read(random); err != nil {
		g.nativeAppError(w, r, 503, "App session bridge is unavailable")
		return
	}
	ticket := base64.RawURLEncoding.EncodeToString(random)
	encrypted, err := g.sealNativeEntry(nativeEntryGrant{AppID: id, Audience: audience, Token: token, Expires: expires.Unix(), Next: next}, "ticket/"+ticket)
	if err == nil {
		sum := sha256.Sum256([]byte(ticket))
		err = g.nativeEntryStore.SetString(r.Context(), "auth:native-entry:"+hex.EncodeToString(sum[:]), encrypted, time.Minute)
	}
	if err != nil {
		g.nativeAppError(w, r, 503, "App session bridge is unavailable")
		return
	}
	http.Redirect(w, r, audience+nativeBridgePrefix+id+"#"+ticket, http.StatusSeeOther)
}

func (g *HTTPGateway) handleNativeEntryRequests(w http.ResponseWriter, r *http.Request) bool {
	if strings.HasPrefix(r.URL.Path, nativeOpenPrefix) && strings.HasSuffix(r.URL.Path, "/open") {
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, nativeOpenPrefix), "/open")
		if strings.Contains(id, "/") {
			return false
		}
		g.OpenNativeApp(w, r, id)
		return true
	}
	if strings.HasPrefix(r.URL.Path, nativeBridgePrefix) {
		g.nativeBridgeCallback(w, r, strings.TrimPrefix(r.URL.Path, nativeBridgePrefix))
		return true
	}
	return false
}
func (g *HTTPGateway) nativeBridgeCallback(w http.ResponseWriter, r *http.Request, id string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if _, err := uuid.Parse(id); err != nil || r.URL.RawQuery != "" {
		g.nativeAppError(w, r, http.StatusNotFound, "404 page not found")
		return
	}
	if r.Method == http.MethodGet {
		// Browsers serialize a form POST's Origin as null under no-referrer.
		// The bridge URL has no ticket after history replacement, so a same-origin
		// referrer preserves the strict Origin check without exposing the ticket.
		w.Header().Set("Referrer-Policy", "same-origin")
		random := make([]byte, 18)
		if _, err := rand.Read(random); err != nil {
			g.nativeAppError(w, r, 503, "unavailable")
			return
		}
		nonce := base64.RawStdEncoding.EncodeToString(random)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'nonce-"+nonce+"'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
		fmt.Fprintf(w, nativeBridgeHTML, html.EscapeString(g.nativeAppHome(r)), nonce)
		return
	}
	origin, originErr := canonicalNativeOrigin(r.Header.Get("Origin"))
	contentType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if r.Method != http.MethodPost || originErr != nil || origin != g.nativeRequestOrigin(r) || contentType != "application/x-www-form-urlencoded" {
		g.nativeAppError(w, r, 403, "Invalid App entry origin")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1024)
	if err := r.ParseForm(); err != nil || len(r.PostForm) != 1 || len(r.PostForm["ticket"]) != 1 {
		g.nativeAppError(w, r, 401, "Invalid App entry")
		return
	}
	ticket := r.PostForm.Get("ticket")
	if len(ticket) != 43 || g.nativeEntryStore == nil {
		g.nativeAppError(w, r, 401, "App entry expired")
		return
	}
	if _, err := base64.RawURLEncoding.DecodeString(ticket); err != nil {
		g.nativeAppError(w, r, 401, "Invalid App entry")
		return
	}
	sum := sha256.Sum256([]byte(ticket))
	encrypted, err := g.nativeEntryStore.TakeString(r.Context(), "auth:native-entry:"+hex.EncodeToString(sum[:]))
	if err != nil {
		g.nativeAppError(w, r, 401, "App entry expired")
		return
	}
	grant, err := g.openNativeEntry(encrypted, "ticket/"+ticket)
	if err != nil || grant.AppID != id || grant.Audience != origin {
		g.nativeAppError(w, r, 401, "Invalid App entry")
		return
	}
	if _, _, err = g.nativeEntryAllowed(r.Context(), id, grant.Token); err != nil {
		g.nativeAppError(w, r, 403, "App access is forbidden")
		return
	}
	entries, err := g.nativeEntryURLs(r.Context(), id, r)
	found := false
	for _, entry := range entries {
		u, e := url.Parse(entry)
		if e == nil {
			aud, _ := canonicalNativeOrigin(u.Scheme + "://" + u.Host)
			if aud == origin {
				found = true
			}
		}
	}
	if err != nil || !found {
		g.nativeAppError(w, r, 403, "App entry is unavailable")
		return
	}
	cookieGrant := grant
	cookieGrant.Next = ""
	sealed, err := g.sealNativeEntry(cookieGrant, "cookie/"+id+"/"+origin)
	if err != nil || len(sealed) > 3800 {
		g.nativeAppError(w, r, 503, "App session bridge is unavailable")
		return
	}
	http.SetCookie(w, &http.Cookie{Name: nativeCookieName(id), Value: sealed, Path: "/", HttpOnly: true, Secure: strings.HasPrefix(origin, "https://"), SameSite: http.SameSiteLaxMode, Expires: time.Unix(grant.Expires, 0)})
	http.Redirect(w, r, grant.Next, http.StatusSeeOther)
}

func (g *HTTPGateway) nativeAppServesAtRoot(id string) bool {
	provider, ok := g.nativeApps.(interface{ ServesAtRoot(string) bool })
	return ok && provider.ServesAtRoot(id)
}

func (g *HTTPGateway) handleDedicatedNativeApp(w http.ResponseWriter, r *http.Request, id string) {
	origin := g.nativeRequestOrigin(r)
	rootMount := g.nativeAppServesAtRoot(id)
	r = r.WithContext(context.WithValue(r.Context(), nativeEntryContextKey{}, nativeEntryContext{appID: id, origin: origin, rootMount: rootMount}))
	if r.URL.Path == nativeBridgePrefix+id {
		g.nativeBridgeCallback(w, r, id)
		return
	}
	if strings.HasPrefix(r.URL.Path, nativeBridgePrefix) {
		g.nativeAppError(w, r, http.StatusNotFound, "404 page not found")
		return
	}
	base := "/apps/" + id
	if _, err := safeNativeNext(id, "/", r.URL.RequestURI()); err != nil {
		g.nativeAppError(w, r, http.StatusNotFound, "404 page not found")
		return
	}
	copy := r.Clone(r.Context())
	token := nativeSessionToken(r)
	if cookie, err := r.Cookie(nativeCookieName(id)); token == "" && err == nil {
		grant, e := g.openNativeEntry(cookie.Value, "cookie/"+id+"/"+origin)
		if e == nil && grant.AppID == id && grant.Audience == origin {
			token = grant.Token
		}
	}
	if token == "" {
		token = nativeSessionToken(r)
	}
	if _, _, err := g.auth.ValidateMiniEntrySession(r.Context(), token); err != nil {
		if isNativeAppDocument(r) {
			mainOrigin := g.nativeMainOrigin(r)
			if mainOrigin == "" {
				g.nativeAppError(w, r, http.StatusServiceUnavailable, "App entry is unavailable")
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Referrer-Policy", "no-referrer")
			redirect := mainOrigin + nativeOpenPrefix + id + "/open?origin=" + url.QueryEscape(origin) + "&path=" + url.QueryEscape(nativeLoginReturnPath(r.URL.RequestURI()))
			http.Redirect(w, r, redirect, http.StatusSeeOther)
		} else {
			http.Error(w, "Sign in to Tier0 to open this App", 401)
		}
		return
	}
	copy.Header.Set("Authorization", "Bearer "+token)
	if strings.HasPrefix(copy.URL.Path, "/apps/") && copy.URL.Path != base && !strings.HasPrefix(copy.URL.Path, base+"/") {
		g.nativeAppError(w, r, http.StatusNotFound, "404 page not found")
		return
	}
	u := *copy.URL
	copy.URL = &u
	if !rootMount && copy.URL.Path != base && !strings.HasPrefix(copy.URL.Path, base+"/") && copy.URL.Path != "/__tier0/runtime.js" {
		copy.URL.Path = base + copy.URL.Path
		copy.URL.RawPath = ""
	}
	if !g.handleNativeApp(w, copy) {
		g.nativeAppError(w, r, http.StatusNotFound, "404 page not found")
	}
}

const nativeBridgeHTML = `<!doctype html><html><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Tier0</title><body><p>Opening App…</p><a href="%s" target="_top" rel="noreferrer" hidden>Back to Launchpad</a>
<script nonce="%s">
(function () {
  var chinese = (navigator.language || '').toLowerCase().startsWith('zh');
  var message = document.querySelector('p');
  message.textContent = chinese ? '正在打开应用…' : 'Opening App…';
  var ticket = location.hash.slice(1);
  history.replaceState(null, '', location.pathname);
  if (!/^[A-Za-z0-9_-]{43}$/.test(ticket)) {
    message.textContent = chinese ? '应用入口已过期' : 'App entry expired';
    var home = document.querySelector('a');
    home.textContent = chinese ? '返回工作台' : 'Back to Launchpad';
    home.hidden = false;
    return;
  }
  var form = document.createElement('form');
  form.method = 'POST';
  form.action = location.pathname;
  var input = document.createElement('input');
  input.type = 'hidden';
  input.name = 'ticket';
  input.value = ticket;
  form.appendChild(input);
  document.body.appendChild(form);
  form.submit();
})();
</script></body></html>`
