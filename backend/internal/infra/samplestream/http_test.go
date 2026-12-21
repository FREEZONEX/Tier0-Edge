package samplestream

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func readFrame(t *testing.T, reader *bufio.Reader) (string, map[string]any) {
	t.Helper()
	event, err := reader.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	data, err := reader.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	blank, err := reader.ReadString('\n')
	if err != nil || blank != "\n" {
		t.Fatalf("frame delimiter %q: %v", blank, err)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(strings.TrimPrefix(data, "data: ")), &payload); err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(strings.TrimPrefix(event, "event: ")), payload
}

func TestSampleFrameFreshness(t *testing.T) {
	now := time.UnixMilli(10000)
	for _, tc := range []struct {
		name       string
		receivedAt int64
		window     time.Duration
		want       string
	}{
		{"unspecified", 1000, 0, "unknown"},
		{"recent", 9500, time.Second, "fresh"},
		{"boundary", 9000, time.Second, "fresh"},
		{"old", 8999, time.Second, "stale"},
		{"future", 10001, time.Second, "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			value := sampleFrame(Sample{ReceivedAt: tc.receivedAt, Quality: "Good"}, tc.window, now)
			if value.Freshness != tc.want || value.Quality != "Good" {
				t.Fatalf("unexpected freshness or quality: %+v", value)
			}
		})
	}
}

func TestAcceptsEventStream(t *testing.T) {
	for _, test := range []struct {
		header string
		want   bool
	}{
		{"text/event-stream", true},
		{"application/json, text/event-stream; q=0.9", true},
		{"text/event-stream; charset=utf-8", true},
		{"text/event-stream; q=0", false},
		{"text/event-stream; q=NaN", false},
		{"text/event-stream; q=2", false},
		{"application/json", false},
		{"", false},
	} {
		t.Run(test.header, func(t *testing.T) {
			header := http.Header{}
			header.Set("Accept", test.header)
			if got := AcceptsEventStream(header); got != test.want {
				t.Fatalf("AcceptsEventStream(%q) = %v, want %v", test.header, got, test.want)
			}
		})
	}
}

func TestStreamHTTPDeliversSnapshotAndChanges(t *testing.T) {
	hub, err := New(200, 1<<20, 64<<10, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	registry, err := NewRegistry(10, 200, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	definition, err := registry.Create("owner")
	if err != nil {
		t.Fatal(err)
	}
	definition, err = registry.Modify("owner", definition.ID, "machines", []string{"a", "b"}, definition.Version, true)
	if err != nil {
		t.Fatal(err)
	}
	a, b := Point{CollectionID: "machines", RecordID: "a"}, Point{CollectionID: "machines", RecordID: "b"}
	if err := hub.Publish(testSample(a, `{"value":1}`)); err != nil {
		t.Fatal(err)
	}
	handler := &StreamHandler{Hub: hub, Registry: registry, Authorize: func(context.Context, Definition) error { return nil }, Heartbeat: time.Second, ReauthorizeEvery: time.Second, Lifetime: time.Minute, WriteTimeout: time.Second}
	subscriptionID := definition.ID
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { handler.Serve(w, r, "owner", subscriptionID, true) }))
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
	req.Header.Set("Accept", "application/json, text/event-stream; q=0.9")
	response, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("unexpected response: %v", response.Status)
	}
	reader := bufio.NewReader(response.Body)
	kind, present := readFrame(t, reader)
	if kind != "snapshot" || present["state"] != "present" || present["recordId"] != "a" || present["quality"] != "Good" {
		t.Fatalf("invalid initial snapshot: %s %#v", kind, present)
	}
	kind, missing := readFrame(t, reader)
	if kind != "snapshot" || missing["state"] != "missing" || missing["recordId"] != "b" {
		t.Fatalf("invalid missing snapshot: %s %#v", kind, missing)
	}
	if err := hub.Publish(testSample(b, `{"value":2}`)); err != nil {
		t.Fatal(err)
	}
	kind, change := readFrame(t, reader)
	if kind != "change" || change["recordId"] != "b" || change["sequence"] == "" {
		t.Fatalf("invalid change: %s %#v", kind, change)
	}
	definition, err = registry.Modify("owner", definition.ID, "machines", []string{"b"}, definition.Version, false)
	if err != nil {
		t.Fatal(err)
	}
	definition, err = registry.Modify("owner", definition.ID, "machines", []string{"c"}, definition.Version, true)
	if err != nil {
		t.Fatal(err)
	}
	kind, added := readFrame(t, reader)
	if kind != "snapshot" || added["state"] != "missing" || added["recordId"] != "c" {
		t.Fatalf("unexpected added point: %s %#v", kind, added)
	}
	c := Point{CollectionID: "machines", RecordID: "c"}
	if err := hub.Publish(testSample(b, `{"value":3}`)); err != nil {
		t.Fatal(err)
	}
	if err := hub.Publish(testSample(c, `{"value":4}`)); err != nil {
		t.Fatal(err)
	}
	kind, change = readFrame(t, reader)
	if kind != "change" || change["recordId"] != "c" {
		t.Fatalf("unexpected change after update: %s %#v", kind, change)
	}
	definition, err = registry.Modify("owner", definition.ID, "machines", []string{"a", "c"}, definition.Version, false)
	if err != nil {
		t.Fatal(err)
	}
	kind, _ = readFrame(t, reader)
	if kind != "heartbeat" {
		t.Fatalf("empty subscription did not remain open: %s", kind)
	}
	definition, err = registry.Modify("owner", definition.ID, "machines", []string{"a"}, definition.Version, true)
	if err != nil {
		t.Fatal(err)
	}
	kind, restored := readFrame(t, reader)
	if kind != "snapshot" || restored["recordId"] != "a" {
		t.Fatalf("unexpected restored point: %s %#v", kind, restored)
	}
	if err := registry.Delete("owner", definition.ID); err != nil {
		t.Fatal(err)
	}
	kind, reset := readFrame(t, reader)
	if kind != "reset" || reset["reason"] != "SUBSCRIPTION_CHANGED" || reset["retryable"] != false {
		t.Fatalf("unexpected reset: %s %#v", kind, reset)
	}
}

func TestStreamHTTPCoalescesBurst(t *testing.T) {
	hub, _ := New(10, 1<<20, 64<<10, time.Minute)
	registry, _ := NewRegistry(10, 200, time.Minute)
	definition, _ := registry.Create("owner")
	definition, _ = registry.Modify("owner", definition.ID, "machines", []string{"a"}, definition.Version, true)
	id := definition.ID
	handler := &StreamHandler{Hub: hub, Registry: registry, Authorize: func(context.Context, Definition) error { return nil }, Heartbeat: time.Second, ReauthorizeEvery: time.Second, Lifetime: time.Minute, WriteTimeout: time.Second, Throttle: 50 * time.Millisecond}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { handler.Serve(w, r, "owner", id, true) }))
	defer server.Close()
	request, _ := http.NewRequest(http.MethodGet, server.URL, nil)
	request.Header.Set("Accept", "text/event-stream")
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	reader := bufio.NewReader(response.Body)
	readFrame(t, reader)
	point := Point{CollectionID: "machines", RecordID: "a"}
	for _, value := range []string{`{"value":1}`, `{"value":2}`, `{"value":3}`} {
		if err := hub.Publish(testSample(point, value)); err != nil {
			t.Fatal(err)
		}
	}
	kind, change := readFrame(t, reader)
	data, ok := change["data"].(map[string]any)
	if kind != "change" || !ok || data["value"] != float64(3) {
		t.Fatalf("burst did not converge to newest value: %s %#v", kind, change)
	}
}

func TestStreamHTTPWithTwoHundredPoints(t *testing.T) {
	const count = 200
	hub, err := New(count, 8<<20, 64<<10, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	registry, err := NewRegistry(1, count, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	definition, err := registry.Create("owner")
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, count)
	for i := range ids {
		ids[i] = fmt.Sprintf("point-%03d", i)
		if i%2 == 0 {
			if err := hub.Publish(testSample(Point{CollectionID: "machines", RecordID: ids[i]}, `{"value":1}`)); err != nil {
				t.Fatal(err)
			}
		}
	}
	definition, err = registry.Modify("owner", definition.ID, "machines", ids, definition.Version, true)
	if err != nil {
		t.Fatal(err)
	}
	handler := &StreamHandler{Hub: hub, Registry: registry, Authorize: func(context.Context, Definition) error { return nil }, Heartbeat: time.Second, ReauthorizeEvery: time.Second, Lifetime: time.Minute, WriteTimeout: time.Second}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { handler.Serve(w, r, "owner", definition.ID, true) }))
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
	req.Header.Set("Accept", "text/event-stream")
	response, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("unexpected response: %v", response.Status)
	}
	reader := bufio.NewReader(response.Body)
	seen := make(map[string]bool, count)
	present := 0
	for range count {
		kind, frame := readFrame(t, reader)
		id, _ := frame["recordId"].(string)
		if kind != "snapshot" || id == "" || seen[id] {
			t.Fatalf("invalid snapshot: %s %#v", kind, frame)
		}
		seen[id] = true
		switch frame["state"] {
		case "present":
			present++
			if frame["quality"] != "Good" || frame["data"] == nil {
				t.Fatalf("invalid present snapshot: %#v", frame)
			}
		case "missing":
		default:
			t.Fatalf("invalid snapshot state: %#v", frame)
		}
	}
	if len(seen) != count || present != count/2 {
		t.Fatalf("received %d snapshot points, %d present", len(seen), present)
	}
	for _, id := range ids {
		if err := hub.Publish(testSample(Point{CollectionID: "machines", RecordID: id}, `{"value":2}`)); err != nil {
			t.Fatal(err)
		}
	}
	clear(seen)
	for len(seen) < count {
		kind, frame := readFrame(t, reader)
		if kind == "heartbeat" {
			continue
		}
		id, _ := frame["recordId"].(string)
		if kind != "change" || id == "" || seen[id] {
			t.Fatalf("invalid change: %s %#v", kind, frame)
		}
		seen[id] = true
	}
}

func TestStreamHTTPSlowClientDoesNotBlockOtherClients(t *testing.T) {
	if os.Getenv("TEST_SAMPLE_SSE_SLOW") != "1" {
		t.Skip("requires explicit slow-network acceptance")
	}
	const points, rounds = 200, 10
	hub, err := New(points, 32<<20, 64<<10, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	registry, err := NewRegistry(2, points, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, points)
	for i := range ids {
		ids[i] = fmt.Sprintf("point-%03d", i)
	}
	definitions := make(map[string]Definition)
	for _, owner := range []string{"slow", "fast"} {
		created, err := registry.Create(owner)
		if err != nil {
			t.Fatal(err)
		}
		definitions[owner], err = registry.Modify(owner, created.ID, "machines", ids, created.Version, true)
		if err != nil {
			t.Fatal(err)
		}
	}
	slowClosed := make(chan struct{})
	handler := &StreamHandler{Hub: hub, Registry: registry, Authorize: func(context.Context, Definition) error { return nil }, Heartbeat: time.Second, ReauthorizeEvery: time.Second, Lifetime: time.Minute, WriteTimeout: 500 * time.Millisecond}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		owner := strings.TrimPrefix(r.URL.Path, "/")
		handler.Serve(w, r, owner, definitions[owner].ID, false)
		if owner == "slow" {
			close(slowClosed)
		}
	}))
	defer server.Close()
	transport := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
		if err == nil {
			if tcp, ok := conn.(*net.TCPConn); ok {
				if err = tcp.SetReadBuffer(1024); err != nil {
					conn.Close()
					return nil, err
				}
			}
		}
		return conn, err
	}}
	defer transport.CloseIdleConnections()
	open := func(client *http.Client, owner string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, server.URL+"/"+owner, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Accept", "text/event-stream")
		response, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if response.StatusCode != http.StatusOK {
			response.Body.Close()
			t.Fatalf("%s: %s", owner, response.Status)
		}
		return response
	}
	slow := open(&http.Client{Transport: transport, Timeout: 20 * time.Second}, "slow")
	defer slow.Body.Close()
	fast := open(&http.Client{Timeout: 20 * time.Second}, "fast")
	defer fast.Body.Close()
	var observed atomic.Int64
	fastDone := make(chan struct{})
	go func() {
		defer close(fastDone)
		scanner := bufio.NewScanner(fast.Body)
		scanner.Buffer(make([]byte, 4096), 1<<20)
		for scanner.Scan() {
			if scanner.Text() == "event: change" {
				observed.Add(1)
			}
		}
	}()
	payload := `{"value":"` + strings.Repeat("x", 16<<10) + `"}`
	start := time.Now()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for range rounds {
		<-ticker.C
		for _, id := range ids {
			if err := hub.Publish(testSample(Point{CollectionID: "machines", RecordID: id}, payload)); err != nil {
				t.Fatal(err)
			}
		}
	}
	select {
	case <-slowClosed:
	case <-time.After(5 * time.Second):
		t.Fatal("slow client did not hit its bounded write deadline")
	}
	if observed.Load() == 0 {
		t.Fatal("slow client blocked the normal client")
	}
	if err := fast.Body.Close(); err != nil {
		t.Fatal(err)
	}
	<-fastDone
	t.Logf("%d points x %d rounds; slow stream closed and normal stream received %d frames; elapsed %s", points, rounds, observed.Load(), time.Since(start).Round(time.Millisecond))
}

func TestStreamHTTPReconnectsAfterLifetime(t *testing.T) {
	hub, err := New(200, 1<<20, 64<<10, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	registry, err := NewRegistry(1, 200, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	definition, err := registry.Create("owner")
	if err != nil {
		t.Fatal(err)
	}
	definition, err = registry.Modify("owner", definition.ID, "machines", []string{"a"}, definition.Version, true)
	if err != nil {
		t.Fatal(err)
	}
	slots := make(chan struct{}, 1)
	handler := &StreamHandler{Hub: hub, Registry: registry, Slots: slots, Authorize: func(context.Context, Definition) error { return nil }, Heartbeat: 10 * time.Millisecond, ReauthorizeEvery: 20 * time.Millisecond, Lifetime: 100 * time.Millisecond, WriteTimeout: time.Second}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { handler.Serve(w, r, "owner", definition.ID, true) }))
	defer server.Close()
	client := &http.Client{Timeout: 3 * time.Second}
	for attempt := 0; attempt < 2; attempt++ {
		req, err := http.NewRequest(http.MethodGet, server.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Accept", "text/event-stream")
		response, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if response.StatusCode != http.StatusOK {
			response.Body.Close()
			t.Fatalf("attempt %d: %s", attempt, response.Status)
		}
		body, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil || !strings.Contains(string(body), "event: snapshot\n") || !strings.Contains(string(body), "event: heartbeat\n") || !strings.Contains(string(body), `event: reset`+"\n"+`data: {"reason":"STREAM_EXPIRED","retryable":true}`) {
			t.Fatalf("attempt %d: body=%q error=%v", attempt, body, err)
		}
		if len(slots) != 0 {
			t.Fatal("connection slot not released")
		}
	}
}

func TestStreamHTTPReauthorizesAddedPoints(t *testing.T) {
	hub, _ := New(200, 1<<20, 64<<10, time.Minute)
	registry, _ := NewRegistry(10, 200, time.Minute)
	definition, _ := registry.Create("owner")
	definition, _ = registry.Modify("owner", definition.ID, "machines", []string{"a"}, definition.Version, true)
	b := Point{CollectionID: "machines", RecordID: "b"}
	if err := hub.Publish(testSample(b, `{"secret":1}`)); err != nil {
		t.Fatal(err)
	}
	handler := &StreamHandler{Hub: hub, Registry: registry, Authorize: func(_ context.Context, definition Definition) error {
		if len(definition.RecordIDs) > 1 {
			return errors.New("access revoked")
		}
		return nil
	}, Heartbeat: time.Second, ReauthorizeEvery: time.Second, Lifetime: time.Minute, WriteTimeout: time.Second}
	id := definition.ID
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { handler.Serve(w, r, "owner", id, true) }))
	defer server.Close()
	req, _ := http.NewRequest(http.MethodGet, server.URL, nil)
	req.Header.Set("Accept", "text/event-stream")
	response, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	reader := bufio.NewReader(response.Body)
	readFrame(t, reader)
	if _, err := registry.Modify("owner", id, "machines", []string{"b"}, definition.Version, true); err != nil {
		t.Fatal(err)
	}
	kind, reset := readFrame(t, reader)
	if kind != "reset" || reset["reason"] != "AUTHORIZATION_LOST" || reset["retryable"] != false {
		t.Fatalf("unauthorized point delivered: %s %#v", kind, reset)
	}
}

func TestStreamHTTPDistinguishesAuthorizationUnavailable(t *testing.T) {
	hub, _ := New(200, 1<<20, 64<<10, time.Minute)
	registry, _ := NewRegistry(10, 200, time.Minute)
	definition, _ := registry.Create("owner")
	definition, _ = registry.Modify("owner", definition.ID, "machines", []string{"a"}, definition.Version, true)
	var available atomic.Bool
	available.Store(true)
	handler := &StreamHandler{Hub: hub, Registry: registry, Authorize: func(context.Context, Definition) error {
		if !available.Load() {
			return errors.New("dependency unavailable")
		}
		return nil
	}, AuthorizationUnavailable: func(error) bool { return true }, Heartbeat: time.Second, ReauthorizeEvery: 20 * time.Millisecond, Lifetime: time.Minute, WriteTimeout: time.Second}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { handler.Serve(w, r, "owner", definition.ID, true) }))
	defer server.Close()
	req, _ := http.NewRequest(http.MethodGet, server.URL, nil)
	req.Header.Set("Accept", "text/event-stream")
	response, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	reader := bufio.NewReader(response.Body)
	readFrame(t, reader)
	available.Store(false)
	kind, reset := readFrame(t, reader)
	if kind != "reset" || reset["reason"] != "AUTHORIZATION_UNAVAILABLE" || reset["retryable"] != true {
		t.Fatalf("unexpected reset: %s %#v", kind, reset)
	}
	if _, err := reader.ReadString('\n'); err == nil {
		t.Fatal("stream continued while authorization was unavailable")
	}
}

func TestStreamHTTPRejectsAndStopsOnRevocation(t *testing.T) {
	hub, _ := New(200, 1<<20, 64<<10, time.Minute)
	registry, _ := NewRegistry(10, 200, time.Minute)
	definition, _ := registry.Create("owner")
	definition, _ = registry.Modify("owner", definition.ID, "machines", []string{"a"}, definition.Version, true)
	var permitted atomic.Bool
	permitted.Store(true)
	handler := &StreamHandler{Hub: hub, Registry: registry, Authorize: func(context.Context, Definition) error {
		if !permitted.Load() {
			return errors.New("revoked")
		}
		return nil
	}, Heartbeat: time.Second, ReauthorizeEvery: 20 * time.Millisecond, Lifetime: time.Minute, WriteTimeout: time.Second}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { handler.Serve(w, r, "owner", definition.ID, true) }))
	defer server.Close()
	req, _ := http.NewRequest(http.MethodGet, server.URL, nil)
	req.Header.Set("Accept", "text/event-stream")
	response, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(response.Body)
	readFrame(t, reader)
	permitted.Store(false)
	kind, reset := readFrame(t, reader)
	if kind != "reset" || reset["reason"] != "AUTHORIZATION_LOST" || reset["retryable"] != false {
		t.Fatalf("unexpected reset: %s %#v", kind, reset)
	}
	if _, err := reader.ReadString('\n'); err == nil {
		t.Fatal("stream continued after access was revoked")
	}
	response.Body.Close()
	req, _ = http.NewRequest(http.MethodGet, server.URL, nil)
	req.Header.Set("Accept", "text/event-stream")
	response, err = server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusForbidden {
		t.Fatal(fmt.Errorf("expected 403, got %s", response.Status))
	}
}
