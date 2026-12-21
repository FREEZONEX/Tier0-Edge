package gateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestNativeAppDocumentIntent(t *testing.T) {
	const app = "/apps/603f135d-1436-4a15-99f4-76b6ad28173a/"
	const open = "/api/core/app-runtime/apps/603f135d-1436-4a15-99f4-76b6ad28173a/open"
	for _, tc := range []struct {
		path, method, dest, mode, accept string
		want                             bool
	}{
		{app, "GET", "document", "navigate", "*/*", true},
		{open, "GET", "iframe", "navigate", "*/*", true},
		{open, "GET", "", "", "text/html", true},
		{app + "report", "GET", "", "", "text/html,application/xhtml+xml", true},
		{app, "POST", "document", "navigate", "text/html", false},
		{app, "HEAD", "", "", "text/html", false},
		{app, "GET", "empty", "cors", "text/html", false},
		{app, "GET", "", "cors", "text/html", false},
		{app, "GET", "", "", "application/json,text/html;q=0.0", false},
		{app, "GET", "", "", "*/*", false},
		{app + "api/jobs", "GET", "document", "navigate", "text/html", false},
		{app + "assets/entry", "GET", "iframe", "navigate", "text/html", false},
		{"/assets/entry", "GET", "document", "navigate", "text/html", false},
		{app + "icon.PNG", "GET", "document", "navigate", "text/html", false},
		{"/api/core/app-runtime/apps/id/open/more", "GET", "document", "navigate", "text/html", false},
	} {
		t.Run(tc.method+" "+tc.path+" "+tc.accept+tc.mode, func(t *testing.T) {
			r := httptest.NewRequest(tc.method, tc.path, nil)
			r.Header.Set("Sec-Fetch-Dest", tc.dest)
			r.Header.Set("Sec-Fetch-Mode", tc.mode)
			r.Header.Set("Accept", tc.accept)
			if got := isNativeAppDocument(r); got != tc.want {
				t.Fatalf("document = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestNativeAppPageErrors(t *testing.T) {
	const home = "http://localhost:8080/launchpad"
	const detail = "private runtime diagnostic"
	for _, tc := range []struct {
		status                      int
		accept, cookie, lang, title string
		retry                       bool
	}{
		{403, "en-US", "", "en", "App not found", false},
		{404, "en-US", "", "en", "App not found", false},
		{404, "en;q=0.2,zh-CN;q=0.9", "", "zh-CN", "找不到这个应用", false},
		{401, "zh", "", "zh-CN", "需要登录", false},
		{502, "zh", "en", "en", "Unable to open app right now", true},
		{503, "en", "zh-CN", "zh-CN", "暂时无法打开应用", true},
	} {
		r := httptest.NewRequest(http.MethodGet, "/apps/example/jobs?private_query=1", nil)
		r.Header.Set("Sec-Fetch-Dest", "document")
		r.Header.Set("Accept-Language", tc.accept)
		if tc.cookie != "" {
			r.AddCookie(&http.Cookie{Name: "tier0_locale_preference", Value: tc.cookie})
		}
		w := httptest.NewRecorder()
		writeNativeAppPageError(w, r, tc.status, detail, home)
		html := w.Body.String()
		if w.Code != tc.status || w.Header().Get("Content-Language") != tc.lang || !strings.Contains(html, "<h1>"+tc.title+"</h1>") {
			t.Fatalf("%d %s: wrong status, language or heading", tc.status, tc.lang)
		}
		for _, must := range []string{"<svg", `href="` + home + `" target="_top"`, `<html lang="` + tc.lang + `">`} {
			if !strings.Contains(html, must) {
				t.Errorf("%d missing %s", tc.status, must)
			}
		}
		for _, unexpected := range []string{detail, "private_query", "<script"} {
			if strings.Contains(html, unexpected) {
				t.Errorf("%d unexpectedly rendered %s", tc.status, unexpected)
			}
		}
		if strings.Contains(html, `href=""`) != tc.retry {
			t.Errorf("%d retry action mismatch", tc.status)
		}
		if !strings.Contains(w.Header().Get("Content-Security-Policy"), "default-src 'none'") ||
			!strings.Contains(w.Header().Get("Cache-Control"), "no-store") {
			t.Errorf("%d wrong page headers", tc.status)
		}
	}
	r := httptest.NewRequest(http.MethodGet, "/apps/example/api/jobs", nil)
	r.Header.Set("Accept", "text/html")
	w := httptest.NewRecorder()
	writeNativeAppPageError(w, r, 403, detail, home)
	if w.Code != 403 || w.Body.String() != detail+"\n" || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") {
		t.Fatal("non-document error contract changed")
	}
}

func TestNativeBridgeFormFailureDoesNotRetryTicket(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, nativeBridgePrefix+"example", nil)
	r.Header.Set("Sec-Fetch-Mode", "navigate")
	w := httptest.NewRecorder()
	writeNativeAppPageError(w, r, 503, "bridge unavailable", "/launchpad")
	if !strings.Contains(w.Header().Get("Content-Type"), "text/html") ||
		!strings.Contains(w.Body.String(), `href="/launchpad"`) || strings.Contains(w.Body.String(), `href=""`) {
		t.Fatal("bridge form recovery should offer to return to Launchpad without replaying the ticket")
	}
}
