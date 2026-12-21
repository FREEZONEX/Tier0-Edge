package handler

// Native 回环 HTTP 登录继续可用，但认证 Cookie 必须由服务器持有并标记 HttpOnly。
import (
	"net/http"
	"net/http/httptest"
	"testing"

	"backend/internal/httpx"
	"backend/internal/svc/svctest"
	"github.com/stretchr/testify/require"
)

func TestNativeDesktopBrowserSession(t *testing.T) {
	c := svctest.NewTestServiceContext(t)
	d := &nativeDesktop{ctx: c}
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8088/native/open", nil)
	d.login(w, r, "/")
	require.Equal(t, http.StatusSeeOther, w.Code)
	require.Equal(t, "/", w.Header().Get("Location"))
	cookies := w.Result().Cookies()
	require.Equal(t, httpx.BrowserSessionCookie, cookies[0].Name)
	require.True(t, cookies[0].HttpOnly)
	require.False(t, cookies[0].Secure, "plain loopback deployments retain HTTP compatibility")
	require.Equal(t, httpx.BrowserSessionHint, cookies[1].Name)
}
