package auth

// 旧浏览器 Cookie 迁移只接受已校验签名且有有效期的会话 JWT，保持凭据选择优先级。
import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
)

func TestBrowserSessionVerifiesCredentialAndExpiry(t *testing.T) {
	s := &Service{jwtSecret: []byte("browser-session-test-secret")}
	expires := time.Now().Add(time.Hour).Truncate(time.Second)
	sign := func(claims jwt.MapClaims, secret []byte) string {
		value, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(secret)
		require.NoError(t, err)
		return value
	}
	valid := sign(jwt.MapClaims{"uid": 1, "exp": expires.Unix()}, s.jwtSecret)
	for _, tc := range []struct {
		name, bearer, cookie string
		want                 bool
	}{
		{name: "legacy cookie", cookie: valid, want: true},
		{name: "explicit bearer", bearer: valid, cookie: "unrelated", want: true},
		{name: "bad bearer cannot fall back", bearer: "invalid", cookie: valid},
		{name: "forged signature", cookie: sign(jwt.MapClaims{"uid": 1, "exp": expires.Unix()}, []byte("other"))},
		{name: "expired", cookie: sign(jwt.MapClaims{"uid": 1, "exp": time.Now().Add(-time.Hour).Unix()}, s.jwtSecret)},
		{name: "no expiry", cookie: sign(jwt.MapClaims{"uid": 1}, s.jwtSecret)},
		{name: "UI hint only"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/api/core/auth/me", nil)
			r.AddCookie(&http.Cookie{Name: "edge_session_hint", Value: "not-a-credential"})
			if tc.bearer != "" {
				r.Header.Set("Authorization", "Bearer "+tc.bearer)
			}
			if tc.cookie != "" {
				r.AddCookie(&http.Cookie{Name: "edge_session", Value: tc.cookie})
			}
			value, expiry, ok := s.BrowserSession(r)
			require.Equal(t, tc.want, ok)
			if ok {
				require.Equal(t, valid, value)
				require.Equal(t, expires, expiry)
			}
		})
	}
}
