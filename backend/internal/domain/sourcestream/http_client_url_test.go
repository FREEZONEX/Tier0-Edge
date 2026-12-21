package sourcestream

// 验证分页 URL 与查询串保真、Source 地址边界，以及真实 HTTP 请求仍由脚本逐页发起。
import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"backend/internal/repo"
	"backend/internal/streamexec"
	"github.com/stretchr/testify/require"
)

func TestHTTPClientURLQueryAndBoundary(t *testing.T) {
	const endpoint = "https://api.example.com/v1"
	const rawQuery = "%24skiptoken=a%2Bb%2fc%3D&tag=one&tag=two&space=a%20b"
	for _, path := range []string{"items?" + rawQuery, "/items?" + rawQuery, endpoint + "/items?" + rawQuery} {
		actual, err := httpRequestURL(endpoint, HTTPRequestOptions{Path: path})
		require.NoError(t, err)
		require.Equal(t, endpoint+"/items?"+rawQuery, actual)
	}
	for _, path := range []string{"items", "https://api.example.com/v1/tenant%3Bscope/items"} {
		actual, err := httpRequestURL(endpoint+"/tenant%3Bscope", HTTPRequestOptions{Path: path})
		require.NoError(t, err)
		require.Equal(t, endpoint+"/tenant%3Bscope/items", actual, "保留 Source 基址中的有效路径转义")
	}
	longQuery := "%24skiptoken=" + strings.Repeat("a", 5*1024)
	for _, path := range []string{"items?" + longQuery, endpoint + "/items?" + longQuery} {
		actual, err := httpRequestURL(endpoint, HTTPRequestOptions{Path: path})
		require.NoError(t, err, "查询串使用独立预算，不能算入路径长度")
		require.Equal(t, endpoint+"/items?"+longQuery, actual)
	}
	actual, err := httpRequestURL(endpoint, HTTPRequestOptions{
		Path:  "items?tag=one&tag=two&page=1&keep=a%2Bb",
		Query: map[string]string{"page": "2"}, QueryValues: map[string][]string{"tag": {"three", "four"}},
	})
	require.NoError(t, err)
	target, err := url.Parse(actual)
	require.NoError(t, err)
	require.Equal(t, url.Values{"page": {"2"}, "tag": {"three", "four"}, "keep": {"a+b"}}, target.Query())
	for _, path := range []string{"https://other.example.com/v1/items", "http://api.example.com/v1/items", "https://api.example.com:444/v1/items", "https://api.example.com/v10/items", "https://reader@api.example.com/v1/items", "//api.example.com/v1/items", "../items", "%2e%2e/items", "%252e%252e/items", "%2fitems", "%5citems"} {
		_, err := httpRequestURL(endpoint, HTTPRequestOptions{Path: path})
		require.ErrorIs(t, err, ErrForbidden, path)
	}
	for _, options := range []HTTPRequestOptions{
		{Path: "items#fragment"}, {Path: "items#"}, {Path: "items?cursor=%zz"}, {Path: "items?a=b;c=d"},
		{Path: "items", Query: map[string]string{"tag": "one"}, QueryValues: map[string][]string{"tag": {"two"}}},
		{Path: "items", Query: map[string]string{"cursor": strings.Repeat("x", maxHTTPQueryValueBytes+1)}},
		{Path: "items?" + strings.Repeat("tag=x&", maxHTTPQueryValues+1)},
		{Path: "items?cursor=" + strings.Repeat("x", maxHTTPQueryValueBytes+1)},
		{Path: strings.Repeat("x", maxHTTPPathBytes-len("/v1/")+1)},
		{Path: strings.Repeat("%41", maxHTTPPathBytes/3+1)},
		{Path: "items?cursor=" + strings.Repeat("x", maxHTTPBytes)},
	} {
		_, err := httpRequestURL(endpoint, options)
		var invalid *ValidationError
		require.ErrorAs(t, err, &invalid, options)
		require.NotErrorIs(t, err, ErrForbidden)
	}
	query := make(map[string]string, maxHTTPQueryKeys)
	for i := 0; i < maxHTTPQueryKeys; i++ {
		query[fmt.Sprint(i)] = "v"
	}
	_, err = httpRequestURL(endpoint, HTTPRequestOptions{Path: "items?existing=v", Query: query})
	var invalid *ValidationError
	require.ErrorAs(t, err, &invalid, "URL 和显式参数合并后共用数量预算")
}

func TestHTTPClientPaginationLinkUsesBoundSource(t *testing.T) {
	const nextLink = "http://fixture.internal/api/pages?%24skiptoken=a%2Bb%2fc%3D&tag=one&tag=two&space=a%20b"
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		require.Equal(t, "/api/pages", r.URL.Path)
		if r.URL.RawQuery == "" {
			require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"nextLink": nextLink}))
			return
		}
		require.Equal(t, strings.SplitN(nextLink, "?", 2)[1], r.URL.RawQuery)
		require.Equal(t, []string{"one", "two"}, r.URL.Query()["tag"])
		require.Equal(t, "a+b/c=", r.URL.Query().Get("$skiptoken"))
		_, _ = w.Write([]byte(`{"complete":true}`))
	}))
	defer server.Close()
	s := New(nil, nil, "")
	httpTestManager(t, s.httpManager, server)
	def := SourceDefinition{Name: "分页验证", Protocol: HTTP, Endpoint: "http://fixture.internal/api", RuntimeLocation: "local", HTTP: &HTTPConnection{Authentication: "none"}}
	source := repo.Source{ID: 1, ConfigRevision: 1}
	call := streamexec.ProgramCall{ID: 1, Kind: "source.request", SourceID: "1", Options: json.RawMessage(`{"path":"pages"}`)}
	raw, err := s.HTTPProgramCall(context.Background(), source, def, call)
	require.NoError(t, err)
	require.Equal(t, int32(1), calls.Load(), "平台不能自动翻页")
	var page struct {
		Data struct {
			NextLink string `json:"nextLink"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(raw, &page))
	call.Options, err = json.Marshal(HTTPRequestOptions{Path: page.Data.NextLink})
	require.NoError(t, err)
	_, err = s.HTTPProgramCall(context.Background(), source, def, call)
	require.NoError(t, err)
	require.Equal(t, int32(2), calls.Load())
	call.Options = json.RawMessage(`{"path":"http://other.internal/api/pages?cursor=next"}`)
	_, err = s.HTTPProgramCall(context.Background(), source, def, call)
	require.ErrorIs(t, err, streamexec.ErrSourceDenied)
	call.Options = json.RawMessage(`{"path":"pages#fragment"}`)
	_, err = s.HTTPProgramCall(context.Background(), source, def, call)
	require.ErrorIs(t, err, streamexec.ErrSourceDenied)
	call.Options = json.RawMessage(`{"path":"pages","query":{"tag":"one"},"queryValues":{"tag":["two"]}}`)
	_, err = s.HTTPProgramCall(context.Background(), source, def, call)
	require.ErrorIs(t, err, streamexec.ErrSourceDenied)
	require.Equal(t, int32(2), calls.Load(), "越界和格式错误均不能发出网络请求")
}
