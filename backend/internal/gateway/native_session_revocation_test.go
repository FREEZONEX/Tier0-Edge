package gateway

// 真实反向代理 SSE/WebSocket：注销关闭当前会话的连接，其他会话不受影响。
import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"backend/internal/domain/auth"
	"backend/internal/permission"
	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

func TestNativeAppLogoutClosesLiveConnections(t *testing.T) {
	t.Setenv("TIER0_RUNTIME_MODE", "native")
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	a := auth.New(ctx, "native logout test")
	login, err := a.Login(ctx, "tier0", "tier0")
	require.NoError(t, err)
	other, err := a.Login(ctx, "tier0", "tier0")
	require.NoError(t, err)
	id := uuid.NewString()
	definition, err := json.Marshal(map[string]any{"schemaVersion": 1, "name": "Logout test", "entry": map[string]string{"basePath": "/apps/" + id, "path": "/"}, "roles": []any{}})
	require.NoError(t, err)
	require.NoError(t, store.UnsDB().Create(&repo.UnsMeta{ID: id, Kind: "app", Data: definition, Revision: 1}).Error)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/ws") {
			upgrader := websocket.Upgrader{}
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			if err := conn.WriteMessage(websocket.TextMessage, []byte("ready")); err != nil {
				return
			}
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			if _, err := io.WriteString(w, "data: tick\n\n"); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-ticker.C:
			}
		}
	}))
	defer upstream.Close()
	g := &HTTPGateway{auth: a, permission: permission.New(ctx), nativeApps: testAppPort(upstream.Listener.Addr().(*net.TCPAddr).Port)}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.handleDedicatedNativeApp(w, r, id)
	}))
	defer server.Close()
	openEvents := func(token string) io.ReadCloser {
		t.Helper()
		r, err := http.NewRequest(http.MethodGet, server.URL+"/events", nil)
		require.NoError(t, err)
		r.Header.Set("Authorization", "Bearer "+token)
		resp, err := server.Client().Do(r)
		require.NoError(t, err)
		require.Equal(t, 200, resp.StatusCode)
		return resp.Body
	}
	events := openEvents(login.Token)
	defer events.Close()
	line, err := bufio.NewReader(events).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "data: tick\n", line)
	otherEvents := openEvents(other.Token)
	defer otherEvents.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/ws", http.Header{"Authorization": {"Bearer " + login.Token}})
	require.NoError(t, err)
	defer conn.Close()
	_, message, err := conn.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, "ready", string(message))
	r := httptest.NewRequest(http.MethodPost, "https://portal.test/api/core/auth/logout", nil)
	r.Header.Set("Authorization", "Bearer "+login.Token)
	require.NoError(t, a.RevokeBrowserSession(r))
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(3*time.Second)))
	_, _, err = conn.ReadMessage()
	require.Error(t, err)
	if timeout, ok := err.(net.Error); ok {
		require.False(t, timeout.Timeout(), "WebSocket must close, not merely stop sending")
	}
	closed := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, events)
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("SSE remained open after logout")
	}
	line, err = bufio.NewReader(otherEvents).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "data: tick\n", line)
}
