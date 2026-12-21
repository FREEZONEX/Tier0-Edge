package gateway

import (
	_ "embed"
	"html/template"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"

	"golang.org/x/text/language"
)

//go:embed native_app_error_page.html
var nativeAppErrorHTML string

var nativeAppErrorTemplate = template.Must(template.New("app-error").Parse(nativeAppErrorHTML))

// A top-level or frame navigation can display a page. An API or asset keeps its
// existing error contract even if a browser opens its URL directly.
func isNativeAppDocument(r *http.Request) bool {
	if r.Method != http.MethodGet || r.Header.Get("Upgrade") != "" {
		return false
	}
	p := r.URL.Path
	if strings.HasPrefix(p, nativeOpenPrefix) {
		id, suffix, ok := strings.Cut(strings.TrimPrefix(p, nativeOpenPrefix), "/")
		if !ok || id == "" || suffix != "open" {
			return false
		}
	} else {
		route := strings.TrimPrefix(p, "/")
		if rest, mounted := strings.CutPrefix(p, "/apps/"); mounted {
			_, route, _ = strings.Cut(rest, "/")
		}
		first, _, _ := strings.Cut(route, "/")
		switch first {
		case "api", "openapi", "assets", "_build", "_server", "_serverFn", "__tier0":
			return false
		}
	}
	switch strings.ToLower(path.Ext(p)) {
	case ".js", ".mjs", ".css", ".json", ".map", ".wasm", ".woff", ".woff2", ".ttf", ".otf", ".ico", ".png", ".jpg", ".jpeg", ".webp", ".gif", ".svg":
		return false
	}
	if mode := r.Header.Get("Sec-Fetch-Mode"); mode != "" && !strings.EqualFold(mode, "navigate") {
		return false
	}
	if dest := r.Header.Get("Sec-Fetch-Dest"); dest != "" {
		return strings.EqualFold(dest, "document") || strings.EqualFold(dest, "iframe") || strings.EqualFold(dest, "frame")
	}
	for _, item := range strings.Split(r.Header.Get("Accept"), ",") {
		media, params, err := mime.ParseMediaType(item)
		if err != nil || (media != "text/html" && media != "application/xhtml+xml") {
			continue
		}
		if weight, ok := params["q"]; ok {
			if q, err := strconv.ParseFloat(weight, 64); err != nil || !(q > 0 && q <= 1) {
				continue
			}
		}
		return true
	}
	return false
}

var nativeAppLanguages = language.NewMatcher([]language.Tag{language.English, language.Chinese})

func nativeAppPageChinese(r *http.Request) bool {
	// Match the Cloud access page's explicit locale preference and legacy cookie.
	for _, name := range []string{"tier0_locale_preference", "tier0_language"} {
		if c, err := r.Cookie(name); err == nil {
			tag, err := language.Parse(c.Value)
			if err == nil {
				base, _ := tag.Base()
				switch base.String() {
				case "zh":
					return true
				case "en":
					return false
				}
			}
		}
	}
	tags, _, _ := language.ParseAcceptLanguage(r.Header.Get("Accept-Language"))
	_, i, _ := nativeAppLanguages.Match(tags...)
	return i == 1
}

func writeNativeAppPageError(w http.ResponseWriter, r *http.Request, status int, plainMessage string, mainHome string) {
	// The dedicated entry bridge submits a single-use ticket as a form navigation.
	// Show a recovery link if it expires, without offering to resubmit the ticket.
	bridgeForm := r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, nativeBridgePrefix) &&
		r.Header.Get("Sec-Fetch-Mode") == "navigate"
	if !isNativeAppDocument(r) && !bridgeForm {
		http.Error(w, plainMessage, status)
		return
	}
	page := struct {
		Lang, Title, Description, Home, HomeLabel, RetryLabel string
		Gone, Retry                                           bool
	}{
		Lang: "en", Home: mainHome, HomeLabel: "Back to Launchpad", RetryLabel: "Try again",
		Gone:  status == http.StatusForbidden || status == http.StatusNotFound,
		Retry: status >= 500 && r.Method == http.MethodGet,
	}
	zh := nativeAppPageChinese(r)
	if zh {
		page.Lang, page.HomeLabel, page.RetryLabel = "zh-CN", "返回工作台", "重试"
	}
	switch {
	case page.Gone:
		page.Title = "App not found"
		page.Description = "This app doesn't exist, has been deleted, or you don't have access to it. Check the link or contact your workspace admin."
		if zh {
			page.Title = "找不到这个应用"
			page.Description = "应用不存在、已被删除，或者你没有访问权限。请检查链接，或联系工作区管理员。"
		}
	case status == http.StatusUnauthorized:
		page.Title = "Sign in required"
		page.Description = "Sign in to Tier0 in the main window, then open the app again."
		if zh {
			page.Title = "需要登录"
			page.Description = "请在主窗口登录 Tier0，然后重新打开应用。"
		}
	default:
		page.Title = "Unable to open app right now"
		page.Description = "Open the app again from Launchpad. If the problem persists, contact your workspace admin."
		if zh {
			page.Title = "暂时无法打开应用"
			page.Description = "请从工作台重新打开应用。如果问题仍然存在，请联系工作区管理员。"
		}
	}
	h := w.Header()
	h.Del("Content-Length")
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Language", page.Lang)
	h.Set("Cache-Control", "private, no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Add("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'")
	h.Add("Vary", "Accept, Sec-Fetch-Dest, Sec-Fetch-Mode, Accept-Language, Cookie")
	w.WriteHeader(status)
	_ = nativeAppErrorTemplate.Execute(w, page)
}
