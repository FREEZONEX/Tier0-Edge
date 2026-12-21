package lineage

// 测试目标：直连目录的 HTTP 投递沿用 HTTP Source 的地址规则，且令牌只发往填写的地址。
// 正常路径：按地址和路径 POST 事件，带 JSON 与 Bearer 头，返回状态码和响应摘要；无令牌时不带认证头。
// 异常路径：解析到回环、链路本地/云元数据地址时拒绝连接；重定向不跟随（令牌不会被带到别处）。

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"
)

// catalogDestination resolves catalog.test to a private address and connects
// to the local test server, the way a real catalog on a private network would be reached.
func catalogDestination(t *testing.T, server *httptest.Server, resolved string) (*HTTPDestination, string) {
	t.Helper()
	d := NewHTTPDestination()
	d.resolve = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr(resolved)}, nil
	}
	d.dial = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	}
	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(t, err)
	return d, "http://catalog.test:" + port
}

func TestHTTPDestination_PostsEventsWithToken(t *testing.T) {
	type received struct{ method, path, auth, contentType, body string }
	var got []received
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = append(got, received{r.Method, r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("Content-Type"), string(body)})
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"accepted":true}`))
	}))
	defer server.Close()
	d, base := catalogDestination(t, server, "10.20.30.40")

	status, excerpt, err := d.Post(context.Background(), Target{URL: base + "/api/v1/lineage", Token: "secret"}, []byte(`{"eventType":"COMPLETE"}`))
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, status)
	require.Equal(t, `{"accepted":true}`, excerpt)
	require.Equal(t, []received{{http.MethodPost, "/api/v1/lineage", "Bearer secret", "application/json", `{"eventType":"COMPLETE"}`}}, got)

	_, _, err = d.Post(context.Background(), Target{URL: base + "/api/v1/lineage"}, []byte(`{}`))
	require.NoError(t, err)
	require.Empty(t, got[1].auth, "no Authorization header without a token")
}

func TestHTTPDestination_RefusesForbiddenAddresses(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer server.Close()
	for _, resolved := range []string{"127.0.0.1", "::1", "169.254.169.254", "0.0.0.0"} {
		d, base := catalogDestination(t, server, resolved)
		_, _, err := d.Post(context.Background(), Target{URL: base + "/lineage", Token: "secret"}, []byte(`{}`))
		require.ErrorIs(t, err, ErrAddressNotAllowed, resolved)
	}
	// Without a test resolver a literal loopback address is refused as well.
	_, _, err := NewHTTPDestination().Post(context.Background(), Target{URL: server.URL + "/lineage"}, []byte(`{}`))
	require.ErrorIs(t, err, ErrAddressNotAllowed)
}

func TestHTTPDestination_DoesNotFollowRedirects(t *testing.T) {
	hits := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		http.Redirect(w, r, "https://elsewhere.example/collect", http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	d, base := catalogDestination(t, server, "10.20.30.40")
	status, _, err := d.Post(context.Background(), Target{URL: base + "/lineage", Token: "secret"}, []byte(`{}`))
	require.NoError(t, err)
	require.Equal(t, http.StatusTemporaryRedirect, status, "the redirect is reported as a failed delivery")
	require.Equal(t, 1, hits)
}
