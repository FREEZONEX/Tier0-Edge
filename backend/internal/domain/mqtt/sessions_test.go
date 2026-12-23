package mqtt

import (
	"backend/internal/repo"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestListSessionsKeepsRealClientIDs(t *testing.T) {
	t.Setenv("EMQX_API_KEY", "test-key")
	t.Setenv("EMQX_API_SECRET", "test-secret")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, secret, ok := r.BasicAuth()
		if !ok || key != "test-key" || secret != "test-secret" {
			t.Error("missing broker credentials")
		}
		if r.URL.Path != "/api/v5/clients" || r.URL.Query().Get("conn_state") != "connected" || r.URL.Query().Get("like_clientid") != "device/测试" {
			t.Errorf("unexpected query: %s", r.URL.String())
		}
		fmt.Fprint(w, `{"data":[{"clientid":"device-1","username":"shared","ip_address":"127.0.0.1","connected_at":"2026-11-24T00:00:00Z"},{"clientid":"device-2","username":"shared"}],"meta":{"count":2,"hasnext":false}}`)
	}))
	defer server.Close()
	s := &Service{emqxURL: server.URL, httpClient: server.Client()}
	page, err := s.ListSessions(context.Background(), 1, 20, "device/测试")
	if err != nil {
		t.Fatal(err)
	}
	if page.Total == nil || *page.Total != 2 || len(page.List) != 2 || page.List[0].ClientID != "device-1" || page.List[1].ClientID != "device-2" {
		t.Fatalf("unexpected sessions: %+v", page)
	}
}

func TestSessionsFailClosed(t *testing.T) {
	t.Setenv("EMQX_API_KEY", "test-key")
	t.Setenv("EMQX_API_SECRET", "test-secret")
	for _, body := range []string{`{"data":[],"meta":{}}`, `{"data":null,"meta":{"count":0}}`, `invalid`} {
		t.Run(body, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, body) }))
			defer server.Close()
			s := &Service{emqxURL: server.URL, httpClient: server.Client()}
			_, err := s.ListSessions(context.Background(), 1, 20, "")
			var unavailable brokerUnavailable
			if !errors.As(err, &unavailable) || unavailable.HTTPStatus() != 503 {
				t.Fatalf("wanted broker unavailable, got %v", err)
			}
		})
	}
	s := &Service{}
	if _, err := s.ListSessions(context.Background(), 0, 20, ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid page: %v", err)
	}
	if _, err := s.ListSessions(context.Background(), 1, 20, ""); err == nil {
		t.Fatal("unconfigured broker must not report no clients")
	}
}

func TestDisconnectUsesExactEscapedClientID(t *testing.T) {
	t.Setenv("EMQX_API_KEY", "test-key")
	t.Setenv("EMQX_API_SECRET", "test-secret")
	status := http.StatusNoContent
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Method != http.MethodDelete || r.URL.EscapedPath() != "/api/v5/clients/device%2Fone%3F%23" {
			t.Errorf("unexpected disconnect: %s %s", r.Method, r.URL.String())
		}
		w.WriteHeader(status)
	}))
	defer server.Close()
	s := &Service{emqxURL: server.URL, httpClient: server.Client()}
	for _, code := range []int{204, 404, 503} {
		status = code
		err := s.DisconnectSession(context.Background(), "device/one?#")
		if (err == nil) != (code != 503) {
			t.Errorf("status %d: %v", code, err)
		}
	}
	if err := s.DisconnectSession(context.Background(), " "); !errors.Is(err, ErrInvalid) {
		t.Errorf("empty client ID: %v", err)
	}
	if calls != 3 {
		t.Errorf("unexpected request count: %d", calls)
	}
}

func TestListSearchWithoutCount(t *testing.T) {
	t.Setenv("EMQX_API_KEY", "test-key")
	t.Setenv("EMQX_API_SECRET", "test-secret")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[],"meta":{"page":1,"limit":20,"hasnext":false}}`)
	}))
	defer server.Close()
	s := &Service{emqxURL: server.URL, httpClient: server.Client()}
	page, err := s.ListSessions(context.Background(), 1, 20, "search")
	if err != nil || page.Total != nil || page.HasNext || len(page.List) != 0 {
		t.Fatalf("search pagination: %+v, %v", page, err)
	}
}

func TestNativeDeviceRevocation(t *testing.T) {
	t.Setenv("TIER0_RUNTIME_MODE", "native")
	t.Setenv("EMQX_API_KEY", "native")
	t.Setenv("EMQX_API_SECRET", "test-only")
	svc, ctx := newTestMQTT(t)
	device, err := svc.GenerateDeviceClient(ctx, ClientCommand{Name: "test", ClientIDRandomSuffixEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	requests := make(chan string, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, secret, ok := r.BasicAuth()
		if !ok || key != "native" || secret != "test-only" || r.Method != http.MethodDelete || r.URL.Path != "/api/v5/clients" {
			t.Error("expected an authenticated revocation")
		}
		requests <- r.URL.Query().Get("username")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	svc.emqxURL = server.URL
	svc.disconnectDevice(ctx, repo.ConnectClient{Type: repo.ConnectClientTypeSystem}, nil)
	reset, err := svc.ResetPassword(ctx, device.ID, 1)
	if err != nil || reset["sessionsRevoked"] != true {
		t.Fatal("reset failed")
	}
	status, err := svc.SetAuth(ctx, device.ID, 1, false)
	if err != nil || status["sessionsRevoked"] != true {
		t.Fatal("disable failed")
	}
	deleted, err := svc.DeleteClient(ctx, device.ID, 1)
	if err != nil || deleted["sessionsRevoked"] != true {
		t.Fatal("delete failed")
	}
	if len(requests) != 3 {
		t.Fatal("missing revocations")
	}
	for i := 0; i < 3; i++ {
		if <-requests != device.Username {
			t.Fatal("wrong device")
		}
	}
	server.Close()
	other, err := svc.GenerateDeviceClient(ctx, ClientCommand{Name: "other"})
	if err != nil {
		t.Fatal(err)
	}
	result, err := svc.ResetPassword(ctx, other.ID, 1)
	if err != nil || result["sessionsRevoked"] != false || result["password"] == other.Password || result["password"] == nil {
		t.Fatal("revocation failure must still deliver new credentials with a warning")
	}
}

func TestEMQXDisconnectCollectsAllDeviceIDsBeforeKicking(t *testing.T) {
	t.Setenv("TIER0_RUNTIME_MODE", "docker")
	// The native-only collection DELETE must never reach an EMQX installation.
	t.Setenv("EMQX_API_KEY", "native")
	t.Setenv("EMQX_API_SECRET", "test-only")
	var calls []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			q := r.URL.Query()
			if q.Get("like_username") != "42" || q.Get("conn_state") != "connected" {
				t.Error("unexpected account filter")
			}
			calls = append(calls, "page "+q.Get("page"))
			if q.Get("page") == "1" {
				fmt.Fprint(w, `{"data":[{"username":"42","clientid":"42-one"},{"username":"142","clientid":"142-other"}],"meta":{"hasnext":true}}`)
			} else {
				fmt.Fprint(w, `{"data":[{"username":"42&edgeNode","clientid":"42_two"}],"meta":{"hasnext":false}}`)
			}
			return
		}
		calls = append(calls, r.Method+" "+r.URL.Path)
		if r.URL.Path == "/api/v5/clients/42-one" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	svc := &Service{emqxURL: server.URL, httpClient: server.Client()}
	if err := svc.disconnectAccount(t.Context(), "42"); err == nil {
		t.Fatal("partial failure not reported")
	}
	if got := fmt.Sprint(calls); got != "[page 1 page 2 DELETE /api/v5/clients/42-one DELETE /api/v5/clients/42_two]" {
		t.Fatal(got)
	}
}
