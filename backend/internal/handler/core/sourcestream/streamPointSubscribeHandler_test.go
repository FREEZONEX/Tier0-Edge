package sourcestream_test

// 订阅同时需要 Stream 与数据读取权限。通过 HTTP 验证首帧、变化、断开清空与会话撤销。
import (
	"bufio"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"backend/internal/contextx"
	"backend/internal/domain/sourcestream"
	handler "backend/internal/handler/core/sourcestream"
	"backend/internal/repo"
	"backend/internal/streamexec"

	"github.com/stretchr/testify/require"
	zerohandler "github.com/zeromicro/go-zero/rest/handler"
	"github.com/zeromicro/go-zero/rest/pathvar"
)

func TestStreamPointSubscribe(t *testing.T) {
	service, streamID, versionID := pointStreamFixture(t)
	id := strconv.FormatInt(streamID, 10)
	path := "/api/core/uns/streams/" + id + "/points/subscribe"
	body := fmt.Sprintf(`{"activeVersion":"%d","entryId":"collect","keys":["[\"urn:plant\",\"s=T\"]"]}`, versionID)
	gate := service.Permission(handler.StreamPointSubscribeHandler(service))
	vars := map[string]string{"streamId": id}
	request := func(url, payload string) *http.Request {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url+path, strings.NewReader(payload))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "text/event-stream")
		return req
	}
	deny := func(req *http.Request, status int, resources ...string) {
		t.Helper()
		req = pathvar.WithVars(req, vars)
		rec := httptest.NewRecorder()
		if len(resources) == 0 {
			service.SessionAuth(gate)(rec, req)
		} else {
			actor := contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{}}
			for _, key := range resources {
				actor.ResourceKeys[key] = struct{}{}
			}
			gate(rec, req.WithContext(contextx.WithSubject(req.Context(), actor)))
		}
		require.Equal(t, status, rec.Code, rec.Body.String())
	}
	deny(request("", body), http.StatusUnauthorized)
	deny(request("", body), http.StatusForbidden, "uns.stream")
	deny(request("", body), http.StatusForbidden, "uns.read")
	hidden := request("", body)
	deny(hidden.WithContext(repo.WithHiddenStreams(hidden.Context(), []int64{streamID})), http.StatusForbidden, "uns.read", "uns.stream")
	for _, key := range []string{"Last-Event-ID", "X-Fleet-Node-Id"} {
		req := request("", body)
		req.Header.Set(key, "1")
		deny(req, http.StatusBadRequest, "uns.stream", "uns.read")
	}
	deny(request("", strings.Replace(body, strconv.FormatInt(versionID, 10), strconv.FormatInt(versionID+1, 10), 1)), http.StatusConflict, "uns.stream", "uns.read")
	deny(request("", `{"activeVersion":"1","entryId":"collect","keys":["T","T"]}`), http.StatusBadRequest, "uns.stream", "uns.read")

	login, err := service.App.Auth.Login(t.Context(), "tier0", "tier0")
	require.NoError(t, err)
	serve := service.SessionAuth(gate)
	wrapped := zerohandler.LogHandler(zerohandler.TimeoutHandler(100 * time.Millisecond)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serve(w, pathvar.WithVars(r, vars))
	})))
	server := httptest.NewServer(wrapped)
	defer server.Close()
	client := server.Client()
	client.Timeout = 8 * time.Second
	req := request(server.URL, body)
	req.Header.Set("Authorization", "Bearer "+login.Token)
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "text/event-stream", resp.Header.Get("Content-Type"))
	reader := bufio.NewReader(resp.Body)
	frame := func(name, want string) {
		t.Helper()
		line, err := reader.ReadString('\n')
		require.NoError(t, err)
		require.Equal(t, "event: "+name+"\n", line)
		line, err = reader.ReadString('\n')
		require.NoError(t, err)
		require.JSONEq(t, want, strings.TrimPrefix(line, "data: "))
		line, err = reader.ReadString('\n')
		require.NoError(t, err)
		require.Equal(t, "\n", line)
	}
	frame("snapshot", `{"list":[]}`)
	ref := sourcestream.ExecutionRef{StreamID: streamID, VersionID: versionID, EntryID: "collect", SourceID: 1}
	stop := service.App.SourceStream.OpenPointPreviews([]sourcestream.ExecutionPlan{{
		ExecutionRef: ref, Entry: &streamexec.ProgramEntry{Kind: "source-event", ResourceRefs: []string{"opcua:ns=2;s=T"}},
	}})
	frame("snapshot", `{"list":[]}`)
	preview := service.App.SourceStream.PointPreview(ref)
	require.NotNil(t, preview)
	preview.Observe(sourcestream.SourceInput{Data: map[string]any{"nodeId": "ns=2;s=T", "namespaceUri": "urn:plant", "value": 12.5, "statusCode": "Good", "sampleTime": int64(123)}})
	frame("change", `{"list":[{"key":"[\"urn:plant\",\"s=T\"]","value":12.5,"quality":"Good","sampleTime":123}]}`)
	stop()
	frame("snapshot", `{"list":[]}`)
	require.NoError(t, service.App.Auth.RevokeBrowserSession(req))
	_, err = reader.ReadByte()
	require.ErrorIs(t, err, io.EOF)
}
