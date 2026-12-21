package sourcestreamworker_test

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"backend/internal/config"
	"backend/internal/contextx"
	"backend/internal/domain/auth"
	"backend/internal/domain/dataingest"
	"backend/internal/domain/sourcestream"
	"backend/internal/domain/unsmeta"
	"backend/internal/domain/unsv2"
	"backend/internal/infra/sourceprotocol"
	"backend/internal/infra/sourcestreamworker"
	"backend/internal/logic/samplesubscribe"
	"backend/internal/middleware"
	"backend/internal/permission"
	"backend/internal/repo"
	"backend/internal/runtimeenv"
	"backend/internal/testkit"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type timeoutRecordingWriter struct {
	http.ResponseWriter
	timedOut *atomic.Bool
}

func (w *timeoutRecordingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *timeoutRecordingWriter) Write(data []byte) (int, error) {
	n, err := w.ResponseWriter.Write(data)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		w.timedOut.Store(true)
	}
	return n, err
}

func (w *timeoutRecordingWriter) FlushError() error {
	err := http.NewResponseController(w.ResponseWriter).Flush()
	if errors.Is(err, os.ErrDeadlineExceeded) {
		w.timedOut.Store(true)
	}
	return err
}

func TestManagedMQTTSourceStreamSampleSSE(t *testing.T) {
	t.Run("single", func(t *testing.T) { testManagedMQTTSampleSSE(t, 1) })
	t.Run("fifty", func(t *testing.T) { testManagedMQTTSampleSSE(t, 50) })
	t.Run("two-hundred", func(t *testing.T) { testManagedMQTTSampleSSE(t, 200) })
}

func testManagedMQTTSampleSSE(t *testing.T, points int) {
	slowMode := points == 200 && os.Getenv("TEST_SAMPLE_SSE_MQTT_SLOW") == "1"
	longSeconds := 0
	if value := os.Getenv("TEST_SAMPLE_SSE_LONG_SECONDS"); value != "" && points == 200 {
		var err error
		longSeconds, err = strconv.Atoi(value)
		require.NoError(t, err)
		require.GreaterOrEqual(t, longSeconds, 600)
		require.LessOrEqual(t, longSeconds, 840)
	}
	broker, natsURL := os.Getenv("TEST_SOURCE_MQTT_URL"), os.Getenv("TEST_SOURCE_NATS_URL")
	if broker == "" || natsURL == "" || os.Getenv("TEST_STREAM_EXECUTOR_BINARY") == "" {
		t.Skip("requires isolated MQTT, NATS, PostgreSQL and a prebuilt Stream executor")
	}
	previousDeployment := runtimeenv.BuildDeployment
	runtimeenv.BuildDeployment = runtimeenv.Native
	t.Cleanup(func() { runtimeenv.BuildDeployment = previousDeployment })
	store, dsn := testkit.NewTestDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	subject := contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{
		"uns.read": {}, "uns.write": {}, "uns.source": {}, "uns.stream.manage": {}, "uns.stream.execute": {},
	}}
	ctx = contextx.WithSubject(ctx, subject)
	executor := capacityExecutor(t, ctx)
	sink, err := dataingest.New(ctx, config.DataIngestConf{Enabled: true}, dsn)
	require.NoError(t, err)
	t.Cleanup(sink.Close)
	runtime := sourceprotocol.New()
	runtime.RegisterServer(sourcestream.MQTT, sourceprotocol.MQTTServerDriver{
		Endpoint:   strings.Replace(broker, "tcp://", "mqtt://", 1),
		Credential: sourcestream.Credential{Kind: "basic", Username: "bridge", Secret: "test-only"},
	})
	stream := sourcestream.New(runtime, executor, base64.StdEncoding.EncodeToString(make([]byte, 32)))
	t.Cleanup(stream.Close)
	stream.SetProgramUNS(nil, sink)
	require.NoError(t, stream.StartProgramExecutions(ctx))
	worker, err := sourcestreamworker.Start(ctx, natsURL, stream, sink)
	require.NoError(t, err)
	t.Cleanup(worker.Close)
	stream.SetAsyncReady(worker.Ready)
	stream.SetWatchState(worker.WatchState)
	require.Eventually(t, worker.Ready, 10*time.Second, 50*time.Millisecond)

	name := "sample-sse-" + uuid.NewString()
	source, err := stream.CreateSource(ctx, sourcestream.SourceDefinition{Name: name, Protocol: sourcestream.MQTT,
		Role: sourcestream.ServerRole, Endpoint: "mqtt://managed", RuntimeLocation: "local",
		MQTT: &sourcestream.MQTTOptions{ClientID: name, QoS: 1, TopicFilters: []string{"telemetry/+"}}}, 0)
	require.NoError(t, err)
	sourceID := source["id"].(int64)
	source, err = stream.SaveCredential(ctx, sourceID, source["revision"].(int64), sourcestream.Credential{Kind: "basic", Username: "device", Secret: "test-only"}, "")
	require.NoError(t, err)
	source, err = testkit.SetLegacySourceState(ctx, stream, sourceID, source["revision"].(int64), "enabled")
	require.NoError(t, err)
	_, err = stream.Probe(ctx, sourceID, nil, 5000)
	require.NoError(t, err)
	_, err = stream.Discover(ctx, sourceID, source["revision"].(int64), "")
	require.NoError(t, err)
	source, err = stream.Source(ctx, sourceID)
	require.NoError(t, err)
	prefix := source["mqttServer"].(map[string]any)["topicPrefix"].(string)
	configRevision := source["configRevision"].(int64)
	metadata := unsmeta.New()
	pair, err := metadata.CreateCollection(ctx, "", unsmeta.Document{Name: name,
		RecordSchema: &unsmeta.Schema{Type: "object"}, SampleSchema: &unsmeta.Schema{Type: "object"},
		SamplePolicy: &unsmeta.SamplePolicy{RealtimeStream: unsmeta.SampleRealtimePolicy{Enabled: true}, Persistence: unsmeta.SamplePersistencePolicy{Mode: unsmeta.SamplePersistenceNone}}})
	require.NoError(t, err)
	collectionID := pair["collection"].(repo.UnsMeta).ID
	ids := make([]string, points)
	for i := range ids {
		ids[i] = fmt.Sprintf("sensor-%03d", i)
	}
	require.NoError(t, store.UnsDB().Exec(`INSERT INTO public.uns_record(collection_id,id,data,created_at,updated_at)
		SELECT ?, 'sensor-' || lpad(g::text,3,'0'), jsonb_build_object('name','sensor-' || lpad(g::text,3,'0')), 1, 1 FROM generate_series(0,? - 1) g`, collectionID, points).Error)
	authService := auth.New(ctx, "sample-sse-test-secret")
	_, key, err := repo.NewAPIKeyRepo(ctx).CreateAPIKey(ctx, "sample-sse-reader", 1, 1, "full_access", "external", "personal", []string{"uns.read"})
	require.NoError(t, err)
	keySubject, err := authService.AuthenticateAPIKey(ctx, key)
	require.NoError(t, err)
	keyCtx := contextx.WithSubject(ctx, keySubject)
	v2 := unsv2.New(metadata, authService.RefreshSubject)
	require.NoError(t, unsmeta.ConfigureSampleAdmissionCache(store.UnsDB()))
	require.NoError(t, v2.ConfigureSampleRealtime(store.UnsDB()))
	t.Cleanup(v2.Close)
	subscription, err := v2.CreateSampleSubscription(keyCtx)
	require.NoError(t, err)
	subscription, err = v2.UpdateSampleSubscription(keyCtx, unsv2.SampleSubscriptionUpdate{SubscriptionID: subscription.ID, CollectionID: collectionID, RecordIDs: ids, ExpectedVersion: subscription.Version}, true)
	require.NoError(t, err)
	var slowSubscriptionID string
	if slowMode {
		created, err := v2.CreateSampleSubscription(keyCtx)
		require.NoError(t, err)
		registered, err := v2.UpdateSampleSubscription(keyCtx, unsv2.SampleSubscriptionUpdate{SubscriptionID: created.ID, CollectionID: collectionID, RecordIDs: ids, ExpectedVersion: created.Version}, true)
		require.NoError(t, err)
		slowSubscriptionID = registered.ID
	}
	slowClosed := make(chan struct{})
	var slowTimedOut atomic.Bool
	protected := middleware.NewApiKeyAuthMiddleware(authService, permission.New(ctx), nil).Handle(func(w http.ResponseWriter, r *http.Request) {
		samplesubscribe.Serve(w, r, v2)
	})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if slowMode && r.URL.Query().Get("subscriptionId") == slowSubscriptionID {
			defer close(slowClosed)
			protected(&timeoutRecordingWriter{ResponseWriter: w, timedOut: &slowTimedOut}, r)
			return
		}
		protected(w, r)
	}))
	t.Cleanup(server.Close)
	url := server.URL + "/openapi/v2/uns/samples:subscribe?subscriptionId=" + subscription.ID
	unauthenticated, err := http.NewRequest(http.MethodGet, url, nil)
	require.NoError(t, err)
	unauthenticated.Header.Set("Accept", "text/event-stream")
	denied, err := (&http.Client{Timeout: 5 * time.Second}).Do(unauthenticated)
	require.NoError(t, err)
	require.Equal(t, http.StatusUnauthorized, denied.StatusCode)
	require.NoError(t, denied.Body.Close())
	otherKeyRow, otherKey, err := repo.NewAPIKeyRepo(ctx).CreateAPIKey(ctx, "sample-sse-other", 1, 1, "full_access", "external", "personal", []string{"uns.read"})
	require.NoError(t, err)
	foreign, err := http.NewRequest(http.MethodGet, url, nil)
	require.NoError(t, err)
	foreign.Header.Set("Accept", "text/event-stream")
	foreign.Header.Set("X-API-Key", otherKey)
	denied, err = (&http.Client{Timeout: 5 * time.Second}).Do(foreign)
	require.NoError(t, err)
	require.Equal(t, http.StatusNotFound, denied.StatusCode)
	require.NoError(t, denied.Body.Close())
	request, err := http.NewRequest(http.MethodGet, url, nil)
	require.NoError(t, err)
	request.Header.Set("Accept", "text/event-stream")
	request.Header.Set("X-API-Key", key)
	response, err := (&http.Client{Timeout: 90 * time.Second}).Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)
	reader := bufio.NewReader(response.Body)
	frame := func() (string, map[string]any) {
		t.Helper()
		event, err := reader.ReadString('\n')
		require.NoError(t, err)
		data, err := reader.ReadString('\n')
		require.NoError(t, err)
		_, err = reader.ReadString('\n')
		require.NoError(t, err)
		var value map[string]any
		require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(data, "data: ")), &value))
		return strings.TrimSpace(strings.TrimPrefix(event, "event: ")), value
	}
	for _, id := range ids {
		kind, initial := frame()
		require.Equal(t, "snapshot", kind)
		require.Equal(t, "missing", initial["state"])
		require.Equal(t, id, initial["recordId"])
	}
	if slowMode {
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
		slowRequest, err := http.NewRequest(http.MethodGet, server.URL+"/openapi/v2/uns/samples:subscribe?subscriptionId="+slowSubscriptionID+"&includeSnapshot=false", nil)
		require.NoError(t, err)
		slowRequest.Header.Set("Accept", "text/event-stream")
		slowRequest.Header.Set("X-API-Key", key)
		slowResponse, err := (&http.Client{Transport: transport, Timeout: 90 * time.Second}).Do(slowRequest)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, slowResponse.StatusCode)
		defer slowResponse.Body.Close()
	}
	resource := "mqtt:telemetry/+"
	code := fmt.Sprintf(`module.exports=api=>{const source=api.sources.use("sensor");const target=api.uns.use({collectionId:%q,access:"write"});api.stream.onMessage({id:"collect",source,resourceRefs:[%q],qos:1},async ctx=>{await target.write({recordId:ctx.input.id,record:{name:ctx.input.id},time:ctx.input.time,sample:{value:ctx.input.value,payload:ctx.input.payload||""},quality:"Good"});});};`, collectionID, resource)
	definition := sourcestream.StreamDefinition{Name: name, Model: sourcestream.ProgramAccess, Script: sourcestream.ScriptDefinition{Code: code, TimeoutMs: 5000},
		ProgramSources: []sourcestream.ProgramSourceBinding{{Alias: "sensor", SourceID: fmt.Sprint(sourceID), ConfigRevision: configRevision, Resources: []string{resource}, Acquisition: map[string]json.RawMessage{"qos": json.RawMessage("1")}}}}
	release, err := stream.SaveStream(ctx, 0, 0, definition)
	require.NoError(t, err)
	_, err = stream.Deploy(ctx, release["id"].(int64), release["revision"].(int64), configRevision, 0)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		plans, err := stream.Plans(ctx)
		return err == nil && len(plans) == 1 && plans[0].SourceAcquisitionKey() != "" && worker.WatchState(plans[0].ProgramWatchQuery()) == "ready"
	}, 20*time.Second, 100*time.Millisecond)
	device := mqtt.NewClient(mqtt.NewClientOptions().AddBroker(broker).SetClientID("device-" + uuid.NewString()).SetConnectTimeout(3 * time.Second))
	token := device.Connect()
	require.True(t, token.WaitTimeout(5*time.Second))
	require.NoError(t, token.Error())
	defer device.Disconnect(100)
	rounds, padding := 3, ""
	if slowMode {
		rounds, padding = 10, strings.Repeat("x", 16<<10)
	}
	type receiveResult struct {
		seen   map[string]struct{}
		frames int
		err    error
	}
	received := make(chan receiveResult, 1)
	go func() {
		result := receiveResult{seen: make(map[string]struct{}, points)}
		defer func() { received <- result }()
		for len(result.seen) < points {
			event, err := reader.ReadString('\n')
			if err != nil {
				result.err = err
				return
			}
			data, err := reader.ReadString('\n')
			if err != nil {
				result.err = err
				return
			}
			if _, err = reader.ReadString('\n'); err != nil {
				result.err = err
				return
			}
			kind := strings.TrimSpace(strings.TrimPrefix(event, "event: "))
			if kind == "heartbeat" {
				continue
			}
			var change map[string]any
			if err = json.Unmarshal([]byte(strings.TrimPrefix(data, "data: ")), &change); err != nil {
				result.err = err
				return
			}
			id, validID := change["recordId"].(string)
			payload, validPayload := change["data"].(map[string]any)
			value, validValue := payload["value"].(float64)
			if kind != "change" || !validID || !validPayload || !validValue || change["quality"] != "Good" || value < 41 || value > float64(40+rounds) {
				result.err = fmt.Errorf("unexpected Sample event %s: %v", kind, change)
				return
			}
			result.seen[id] = struct{}{}
			result.frames++
		}
	}()
	started := time.Now()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	var roundStarts []time.Time
	for round := range rounds {
		<-ticker.C
		roundStarts = append(roundStarts, time.Now())
		stamp := roundStarts[len(roundStarts)-1].UnixMilli()
		tokens := make([]mqtt.Token, 0, len(ids))
		for _, id := range ids {
			tokens = append(tokens, device.Publish(prefix+"telemetry/temperature", 1, false, fmt.Sprintf(`{"id":%q,"time":%d,"value":%d,"payload":%q}`, id, stamp, 41+round, padding)))
		}
		for _, token := range tokens {
			require.True(t, token.WaitTimeout(5*time.Second))
			require.NoError(t, token.Error())
		}
	}
	publishElapsed := time.Since(started)
	var maxInterval time.Duration
	for i := 1; i < len(roundStarts); i++ {
		maxInterval = max(maxInterval, roundStarts[i].Sub(roundStarts[i-1]))
	}
	t.Logf("MQTT round cadence: requested 100ms, max observed %s", maxInterval.Round(time.Millisecond))
	result := <-received
	t.Logf("MQTT delivery progress: %d/%d distinct points, %d frames, publish duration %s", len(result.seen), points, result.frames, publishElapsed.Round(time.Millisecond))
	require.NoError(t, result.err)
	for id := range result.seen {
		require.Contains(t, ids, id)
	}
	t.Logf("%d MQTT points, %d rounds at 100ms requested: publish %s, %d change frames for %d distinct points", points, rounds, publishElapsed.Round(time.Millisecond), result.frames, len(result.seen))
	if slowMode {
		select {
		case <-slowClosed:
		case <-time.After(45 * time.Second):
			t.Fatal("slow MQTT stream did not reach its write deadline")
		}
		require.True(t, slowTimedOut.Load(), "slow stream must close because of its network write deadline")
		require.NoError(t, v2.DeleteSampleSubscription(keyCtx, slowSubscriptionID))
	}
	require.NoError(t, response.Body.Close())
	var reconnected *http.Response
	require.Eventually(t, func() bool {
		req, err := http.NewRequest(http.MethodGet, url, nil)
		if err != nil {
			return false
		}
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Set("X-API-Key", key)
		timeout := 30 * time.Second
		if longSeconds > 0 {
			timeout = time.Duration(longSeconds+60) * time.Second
		}
		candidate, err := (&http.Client{Timeout: timeout}).Do(req)
		if err != nil {
			return false
		}
		if candidate.StatusCode != http.StatusOK {
			candidate.Body.Close()
			return false
		}
		reconnected = candidate
		return true
	}, 10*time.Second, 50*time.Millisecond)
	defer reconnected.Body.Close()
	reader = bufio.NewReader(reconnected.Body)
	for _, id := range ids {
		kind, snapshot := frame()
		require.Equal(t, "snapshot", kind)
		require.Equal(t, id, snapshot["recordId"])
		require.Equal(t, "present", snapshot["state"])
		require.Equal(t, "Good", snapshot["quality"])
	}
	if longSeconds > 0 {
		longStarted := time.Now()
		publisherCtx, stopPublisher := context.WithCancel(ctx)
		publisherDone := make(chan error, 1)
		go func() {
			period := time.NewTicker(20 * time.Second)
			defer period.Stop()
			for {
				select {
				case <-publisherCtx.Done():
					publisherDone <- nil
					return
				case <-period.C:
					stamp := time.Now().UnixMilli()
					token := device.Publish(prefix+"telemetry/temperature", 1, false, fmt.Sprintf(`{"id":%q,"time":%d,"value":%d}`, ids[0], stamp, 99))
					if !token.WaitTimeout(5 * time.Second) {
						publisherDone <- fmt.Errorf("MQTT publish timeout")
						return
					}
					if err := token.Error(); err != nil {
						publisherDone <- err
						return
					}
				}
			}
		}()
		defer stopPublisher()
		heartbeats, changes := 0, 0
		for time.Since(longStarted) < time.Duration(longSeconds)*time.Second {
			kind, _ := frame()
			switch kind {
			case "heartbeat":
				heartbeats++
			case "change":
				changes++
			default:
				t.Fatalf("unexpected long connection event: %s", kind)
			}
		}
		stopPublisher()
		require.NoError(t, <-publisherDone)
		require.Greater(t, heartbeats, 0)
		require.Greater(t, changes, 0)
		t.Logf("200-point SSE remained connected for %s with %d heartbeats and %d MQTT-driven changes", time.Since(longStarted).Round(time.Second), heartbeats, changes)
	}
	updated, err := v2.UpdateSampleSubscription(keyCtx, unsv2.SampleSubscriptionUpdate{SubscriptionID: subscription.ID, CollectionID: collectionID, RecordIDs: ids[:1], ExpectedVersion: subscription.Version}, false)
	require.NoError(t, err)
	require.Len(t, updated.RecordIDs, points-1)
	for {
		kind, _ := frame()
		if kind == "heartbeat" {
			break
		}
		require.Equal(t, "change", kind)
	}
	_, err = v2.UpdateSampleSubscription(keyCtx, unsv2.SampleSubscriptionUpdate{SubscriptionID: subscription.ID, CollectionID: collectionID, RecordIDs: ids[:1], ExpectedVersion: updated.Version}, true)
	require.NoError(t, err)
	for {
		kind, event := frame()
		if kind == "snapshot" && event["recordId"] == ids[0] {
			require.Equal(t, "present", event["state"])
			break
		}
		require.Contains(t, []string{"change", "heartbeat"}, kind)
	}
	otherSubject, err := authService.AuthenticateAPIKey(ctx, otherKey)
	require.NoError(t, err)
	otherCtx := contextx.WithSubject(ctx, otherSubject)
	otherSubscription, err := v2.CreateSampleSubscription(otherCtx)
	require.NoError(t, err)
	otherSubscription, err = v2.UpdateSampleSubscription(otherCtx, unsv2.SampleSubscriptionUpdate{SubscriptionID: otherSubscription.ID, CollectionID: collectionID, RecordIDs: ids[:1], ExpectedVersion: otherSubscription.Version}, true)
	require.NoError(t, err)
	otherRequest, err := http.NewRequest(http.MethodGet, server.URL+"/openapi/v2/uns/samples:subscribe?subscriptionId="+otherSubscription.ID, nil)
	require.NoError(t, err)
	otherRequest.Header.Set("Accept", "text/event-stream")
	otherRequest.Header.Set("X-API-Key", otherKey)
	otherResponse, err := (&http.Client{Timeout: 20 * time.Second}).Do(otherRequest)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, otherResponse.StatusCode)
	otherReader := bufio.NewReader(otherResponse.Body)
	for i := 0; i < 3; i++ {
		_, err = otherReader.ReadString('\n')
		require.NoError(t, err)
	}
	require.NoError(t, repo.NewAPIKeyRepo(ctx).DeleteAPIKey(ctx, otherKeyRow.ID, 1))
	_, err = io.ReadAll(otherReader)
	require.NoError(t, err, "revoked API Key must close its active stream before the client timeout")
	require.NoError(t, otherResponse.Body.Close())
	require.NoError(t, v2.DeleteSampleSubscription(keyCtx, subscription.ID))
	var count int64
	require.NoError(t, store.UnsDB().Model(&repo.UnsSample{}).Where("collection_id=?", collectionID).Count(&count).Error)
	require.Zero(t, count)
	t.Log("real MQTT -> Source -> Stream -> Sample SSE delivered values and quality; Sample history is empty")
}
