package samplesubscribe

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"backend/internal/contextx"
	"backend/internal/domain/unsmeta"
	"backend/internal/domain/unsv2"
	"backend/internal/repo"
	"backend/internal/testkit"

	"github.com/stretchr/testify/require"
)

func TestLiveTwoHundredPointsPacedInput(t *testing.T) {
	const points, rounds = 200, 10
	t.Setenv("TIER0_RUNTIME_MODE", "native")
	store, _ := testkit.NewTestDB(t)
	ctx := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{"uns.read": {}, "uns.write": {}}})
	require.NoError(t, repo.ConfigureResourceEventPublisher(store.UnsDB(), func(context.Context, string, string, []byte) error { return nil }))
	metadata := unsmeta.New()
	doc := unsmeta.Document{Name: "Paced points", RecordSchema: &unsmeta.Schema{Type: "object"}, SampleSchema: &unsmeta.Schema{Type: "object"}, SamplePolicy: &unsmeta.SamplePolicy{RealtimeStream: unsmeta.SampleRealtimePolicy{Enabled: true}, Persistence: unsmeta.SamplePersistencePolicy{Mode: unsmeta.SamplePersistenceNone}}}
	_, err := metadata.Save(ctx, "paced-points", "collection", 0, doc)
	require.NoError(t, err)
	require.NoError(t, store.UnsDB().Exec(`INSERT INTO public.uns_record(collection_id,id,data,created_at,updated_at)
		SELECT 'paced-points', 'point-' || lpad(g::text,3,'0'), '{}', 1, 1 FROM generate_series(0,199) g`).Error)
	service := unsv2.New(metadata, func(_ context.Context, subject contextx.Subject) (contextx.Subject, error) { return subject, nil })
	require.NoError(t, service.ConfigureSampleRealtime(store.UnsDB()))
	t.Cleanup(service.Close)
	definition, err := service.CreateSampleSubscription(ctx)
	require.NoError(t, err)
	ids := make([]string, points)
	for i := range ids {
		ids[i] = fmt.Sprintf("point-%03d", i)
	}
	definition, err = service.UpdateSampleSubscription(ctx, unsv2.SampleSubscriptionUpdate{SubscriptionID: definition.ID, CollectionID: "paced-points", RecordIDs: ids, ExpectedVersion: definition.Version}, true)
	require.NoError(t, err)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		Serve(w, r.WithContext(contextx.WithSubject(r.Context(), contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{"uns.read": {}, "uns.write": {}}})), service)
	}))
	defer server.Close()
	request, err := http.NewRequest(http.MethodGet, server.URL+"?subscriptionId="+definition.ID, nil)
	require.NoError(t, err)
	request.Header.Set("Accept", "text/event-stream")
	client := &http.Client{Timeout: 30 * time.Second}
	response, err := client.Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)
	reader := bufio.NewReader(response.Body)
	for range points {
		event, err := reader.ReadString('\n')
		require.NoError(t, err)
		data, err := reader.ReadString('\n')
		require.NoError(t, err)
		require.Equal(t, "event: snapshot\n", event)
		require.Contains(t, data, `"state":"missing"`)
		_, err = reader.ReadString('\n')
		require.NoError(t, err)
	}
	var changes atomic.Int64
	changeSignal := make(chan struct{}, 1)
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			if line == "event: change\n" {
				changes.Add(1)
				select {
				case changeSignal <- struct{}{}:
				default:
				}
			}
		}
	}()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	started := time.Now()
	for round := range rounds {
		<-ticker.C
		now := time.Now().UnixMilli()
		samples := make([]unsmeta.SampleInput, points)
		for i, id := range ids {
			samples[i] = unsmeta.SampleInput{RecordID: id, Time: now, Quality: "Good", Data: map[string]any{"value": round}}
		}
		result, err := metadata.AppendSamples(ctx, "paced-points", samples)
		require.NoError(t, err)
		require.Equal(t, false, result["historyStored"])
	}
	elapsed := time.Since(started)
	require.Eventually(t, func() bool { return changes.Load() > 0 }, 5*time.Second, 20*time.Millisecond)
	quiet := time.NewTimer(250 * time.Millisecond)
	deadline := time.NewTimer(2 * time.Second)
settle:
	for {
		select {
		case <-changeSignal:
			if !quiet.Stop() {
				select {
				case <-quiet.C:
				default:
				}
			}
			quiet.Reset(250 * time.Millisecond)
		case <-quiet.C:
			break settle
		case <-deadline.C:
			break settle
		}
	}
	quiet.Stop()
	deadline.Stop()
	received := changes.Load()
	require.NoError(t, response.Body.Close())
	<-readerDone
	var history int64
	require.NoError(t, store.UnsDB().Model(&repo.UnsSample{}).Where("collection_id=?", "paced-points").Count(&history).Error)
	require.Zero(t, history)
	t.Logf("200 points, 10 paced batches: %d accepted, %d change frames observed, elapsed %s", points*rounds, received, elapsed.Round(time.Millisecond))
}

func TestAuthenticatedLiveSampleOverHTTP(t *testing.T) {
	t.Setenv("TIER0_RUNTIME_MODE", "native")
	store, _ := testkit.NewTestDB(t)
	ctx := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{"uns.read": {}, "uns.write": {}}})
	require.NoError(t, repo.ConfigureResourceEventPublisher(store.UnsDB(), func(context.Context, string, string, []byte) error { return nil }))
	metadata := unsmeta.New()
	doc := unsmeta.Document{Name: "Live points", RecordSchema: &unsmeta.Schema{Type: "object"}, SampleSchema: &unsmeta.Schema{Type: "object"}, SamplePolicy: &unsmeta.SamplePolicy{RealtimeStream: unsmeta.SampleRealtimePolicy{Enabled: true}, Persistence: unsmeta.SamplePersistencePolicy{Mode: unsmeta.SamplePersistenceNone}}}
	_, err := metadata.Save(ctx, "live-points", "collection", 0, doc)
	require.NoError(t, err)
	_, err = metadata.SaveRecord(ctx, "live-points", "motor-1", 0, map[string]any{"name": "motor"})
	require.NoError(t, err)
	service := unsv2.New(metadata, func(_ context.Context, subject contextx.Subject) (contextx.Subject, error) { return subject, nil })
	require.NoError(t, service.ConfigureSampleRealtime(store.UnsDB()))
	t.Cleanup(service.Close)
	definition, err := service.CreateSampleSubscription(ctx)
	require.NoError(t, err)
	_, err = service.UpdateSampleSubscription(ctx, unsv2.SampleSubscriptionUpdate{SubscriptionID: definition.ID, CollectionID: "live-points", RecordIDs: []string{"motor-1", "missing"}, ExpectedVersion: definition.Version}, true)
	require.Error(t, err)
	unchanged, err := service.GetSampleSubscription(ctx, definition.ID)
	require.NoError(t, err)
	require.Empty(t, unchanged.RecordIDs)
	require.Equal(t, definition.Version, unchanged.Version)
	definition, err = service.UpdateSampleSubscription(ctx, unsv2.SampleSubscriptionUpdate{SubscriptionID: definition.ID, CollectionID: "live-points", RecordIDs: []string{"motor-1"}, ExpectedVersion: definition.Version}, true)
	require.NoError(t, err)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		Serve(w, r.WithContext(contextx.WithSubject(r.Context(), contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{"uns.read": {}, "uns.write": {}}})), service)
	}))
	defer server.Close()
	request, err := http.NewRequest(http.MethodGet, server.URL+"?subscriptionId="+definition.ID, nil)
	require.NoError(t, err)
	request.Header.Set("Accept", "application/json, text/event-stream; q=0.9")
	client := &http.Client{Timeout: 10 * time.Second}
	response, err := client.Do(request)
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
	kind, initial := frame()
	require.Equal(t, "snapshot", kind)
	require.Equal(t, "missing", initial["state"])
	now := time.Now().UnixMilli()
	batch := unsmeta.ProgramCommit{RunID: "http-live", StreamID: 1, VersionID: 1, EntryID: "collect", ReceivedAt: now,
		Writes: []unsmeta.ProgramWrite{{CollectionID: "live-points", ProgramWriteOptions: unsmeta.ProgramWriteOptions{Mode: "upsert"}, Value: unsmeta.IngestValue{RecordID: "motor-1", Record: map[string]any{"name": "motor"}, Sample: map[string]any{"temperature": 25}, Time: now, Quality: "Good"}}}}
	committed, err := unsmeta.CommitProgram(ctx, batch)
	require.NoError(t, err)
	require.True(t, committed)
	kind, sample := frame()
	require.Equal(t, "change", kind)
	require.Equal(t, "motor-1", sample["recordId"])
	require.Equal(t, "Good", sample["quality"])
	require.EqualValues(t, 25, sample["data"].(map[string]any)["temperature"])
	result, err := metadata.AppendSamples(ctx, "live-points", []unsmeta.SampleInput{{RecordID: "motor-1", Time: now + 1, Quality: "Uncertain", Data: map[string]any{"temperature": 26}}})
	require.NoError(t, err)
	require.Equal(t, false, result["historyStored"])
	kind, sample = frame()
	require.Equal(t, "change", kind)
	require.Equal(t, "Uncertain", sample["quality"])
	require.EqualValues(t, 26, sample["data"].(map[string]any)["temperature"])
	var count int64
	require.NoError(t, store.UnsDB().Model(&repo.UnsSample{}).Where("collection_id=?", "live-points").Count(&count).Error)
	require.Zero(t, count)

	require.NoError(t, metadata.DeleteRecord(ctx, "live-points", "motor-1", 1))
	restored, err := metadata.RestoreRecord(ctx, "live-points", "motor-1")
	require.NoError(t, err)
	require.EqualValues(t, 3, restored.Revision, "deletion and restore each advance the Record revision")
	recreated, err := service.CreateSampleSubscription(ctx)
	require.NoError(t, err)
	recreated, err = service.UpdateSampleSubscription(ctx, unsv2.SampleSubscriptionUpdate{SubscriptionID: recreated.ID, CollectionID: "live-points", RecordIDs: []string{"motor-1"}, ExpectedVersion: recreated.Version}, true)
	require.NoError(t, err)
	request, err = http.NewRequest(http.MethodGet, server.URL+"?subscriptionId="+recreated.ID, nil)
	require.NoError(t, err)
	request.Header.Set("Accept", "text/event-stream")
	next, err := client.Do(request)
	require.NoError(t, err)
	defer next.Body.Close()
	require.Equal(t, http.StatusOK, next.StatusCode)
	nextReader := bufio.NewReader(next.Body)
	event, err := nextReader.ReadString('\n')
	require.NoError(t, err)
	data, err := nextReader.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "event: snapshot\n", event)
	require.Contains(t, data, `"state":"missing"`, "restored Record must not inherit the deleted Record's cached Sample")
	_, err = nextReader.ReadString('\n')
	require.NoError(t, err)
	_, err = metadata.AppendSamples(ctx, "live-points", []unsmeta.SampleInput{{RecordID: "motor-1", Time: now + 2, Quality: "Good", Data: map[string]any{"temperature": 27}}})
	require.NoError(t, err)
	event, err = nextReader.ReadString('\n')
	require.NoError(t, err)
	data, err = nextReader.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "event: change\n", event)
	require.Contains(t, data, `"temperature":27`)

	require.NoError(t, store.UnsDB().Exec("DELETE FROM public.uns_record WHERE collection_id=? AND id=?", "live-points", "motor-1").Error)
	fresh, err := metadata.SaveRecord(ctx, "live-points", "motor-1", 0, map[string]any{"name": "recreated"})
	require.NoError(t, err)
	require.EqualValues(t, 1, fresh.Revision)
	third, err := service.CreateSampleSubscription(ctx)
	require.NoError(t, err)
	third, err = service.UpdateSampleSubscription(ctx, unsv2.SampleSubscriptionUpdate{SubscriptionID: third.ID, CollectionID: "live-points", RecordIDs: []string{"motor-1"}, ExpectedVersion: third.Version}, true)
	require.NoError(t, err)
	request, err = http.NewRequest(http.MethodGet, server.URL+"?subscriptionId="+third.ID, nil)
	require.NoError(t, err)
	request.Header.Set("Accept", "text/event-stream")
	shortClient := &http.Client{Timeout: 2 * time.Second}
	last, err := shortClient.Do(request)
	require.NoError(t, err)
	defer last.Body.Close()
	lastReader := bufio.NewReader(last.Body)
	for i := 0; i < 3; i++ {
		_, err = lastReader.ReadString('\n')
		require.NoError(t, err)
	}
	_, err = metadata.AppendSamples(ctx, "live-points", []unsmeta.SampleInput{{RecordID: "motor-1", Time: now + 3, Quality: "Good", Data: map[string]any{"temperature": 28}}})
	require.NoError(t, err)
	event, err = lastReader.ReadString('\n')
	require.NoError(t, err, "newly created Record must not be blocked by the previous Record's higher revision")
	data, err = lastReader.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "event: change\n", event)
	require.Contains(t, data, `"temperature":28`)

	request, err = http.NewRequest(http.MethodGet, server.URL+"?collectionId=live-points&recordIds=motor-1&freshnessMs=60000", nil)
	require.NoError(t, err)
	request.Header.Set("Accept", "text/event-stream")
	direct, err := shortClient.Do(request)
	require.NoError(t, err)
	defer direct.Body.Close()
	require.Equal(t, http.StatusOK, direct.StatusCode)
	directReader := bufio.NewReader(direct.Body)
	event, err = directReader.ReadString('\n')
	require.NoError(t, err)
	data, err = directReader.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "event: snapshot\n", event)
	require.Contains(t, data, `"temperature":28`)
	require.Contains(t, data, `"freshness":"fresh"`)
}
