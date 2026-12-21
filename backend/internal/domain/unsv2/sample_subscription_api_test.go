package unsv2_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"backend/internal/contextx"
	"backend/internal/domain/unsv2"
	"github.com/stretchr/testify/require"
)

func TestSampleSubscriptionHTTPRejectsHighAvailability(t *testing.T) {
	a := newAppAPI(t)
	key, _ := a.provision()
	t.Setenv("FLEET_HA_ENABLED", "true")
	a.post(key, "sample-subscriptions", object{}, http.StatusServiceUnavailable)
	t.Setenv("FLEET_HA_ENABLED", "false")
	created := a.post(key, "sample-subscriptions", object{}, http.StatusOK)
	id := created["subscriptionId"].(string)
	t.Setenv("FLEET_HA_ENABLED", "true")
	a.post(key, "sample-subscriptions:get", object{"subscriptionId": id}, http.StatusServiceUnavailable)
	t.Setenv("FLEET_HA_ENABLED", "false")
	a.post(key, "sample-subscriptions:delete", object{"subscriptionId": id}, http.StatusOK)
}

func TestSampleSubscriptionHTTPAppTwoHundredPoints(t *testing.T) {
	a := newAppAPI(t)
	key, _ := a.provision()
	require.NoError(t, a.svc.App.Store.UnsDB().Exec(`INSERT INTO public.uns_record(collection_id,id,data,created_at,updated_at)
		SELECT 'orders', 'point-' || lpad(g::text,3,'0'), '{}', 1, 1 FROM generate_series(0,200) g`).Error)
	ids := make([]string, 201)
	for i := range ids {
		ids[i] = fmt.Sprintf("point-%03d", i)
	}
	created := a.post(key, "sample-subscriptions", object{}, 200)
	id := created["subscriptionId"].(string)
	a.post(key, "sample-subscriptions:register", object{"subscriptionId": id, "collectionId": "orders", "recordIds": ids, "expectedVersion": created["version"]}, 422)
	registered := a.post(key, "sample-subscriptions:register", object{"subscriptionId": id, "collectionId": "orders", "recordIds": ids[:200], "expectedVersion": created["version"]}, 200)
	require.Len(t, registered["recordIds"], 200)
	request, err := http.NewRequest(http.MethodGet, a.server.URL+"/openapi/v2/uns/samples:subscribe?subscriptionId="+id, nil)
	require.NoError(t, err)
	request.Header.Set("Accept", "text/event-stream")
	request.Header.Set("X-API-Key", key)
	response, err := (&http.Client{Timeout: 15 * time.Second}).Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)
	reader := bufio.NewReader(response.Body)
	for _, recordID := range ids[:200] {
		event, err := reader.ReadString('\n')
		require.NoError(t, err)
		data, err := reader.ReadString('\n')
		require.NoError(t, err)
		require.Equal(t, "event: snapshot\n", event)
		require.Contains(t, data, `"recordId":"`+recordID+`"`)
		require.Contains(t, data, `"state":"missing"`)
		_, err = reader.ReadString('\n')
		require.NoError(t, err)
	}
	require.NoError(t, response.Body.Close())
	a.post(key, "sample-subscriptions:delete", object{"subscriptionId": id}, 200)
}

func TestSampleSubscriptionHTTPHotUpdateWithEmptyPoints(t *testing.T) {
	a := newAppAPI(t)
	key, _ := a.provision()
	a.apply(key, 200, order("first", 1, false))
	a.apply(key, 200, order("second", 1, false))
	created := a.post(key, "sample-subscriptions", object{}, http.StatusOK)
	id := created["subscriptionId"].(string)
	registered := a.post(key, "sample-subscriptions:register", object{"subscriptionId": id, "collectionId": "orders", "recordIds": []string{"first"}, "expectedVersion": created["version"]}, http.StatusOK)
	request, err := http.NewRequest(http.MethodGet, a.server.URL+"/openapi/v2/uns/samples:subscribe?subscriptionId="+id, nil)
	require.NoError(t, err)
	request.Header.Set("Accept", "text/event-stream")
	request.Header.Set("X-API-Key", key)
	response, err := (&http.Client{Timeout: 30 * time.Second}).Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)
	reader := bufio.NewReader(response.Body)
	read := func() (string, string) {
		t.Helper()
		event, err := reader.ReadString('\n')
		require.NoError(t, err)
		data, err := reader.ReadString('\n')
		require.NoError(t, err)
		_, err = reader.ReadString('\n')
		require.NoError(t, err)
		return event, data
	}
	event, data := read()
	require.Equal(t, "event: snapshot\n", event)
	require.Contains(t, data, `"recordId":"first"`)
	empty := a.post(key, "sample-subscriptions:unregister", object{"subscriptionId": id, "collectionId": "orders", "recordIds": []string{"first"}, "expectedVersion": registered["version"]}, http.StatusOK)
	event, _ = read()
	require.Equal(t, "event: heartbeat\n", event)
	a.post(key, "sample-subscriptions:register", object{"subscriptionId": id, "collectionId": "orders", "recordIds": []string{"second"}, "expectedVersion": empty["version"]}, http.StatusOK)
	event, data = read()
	require.Equal(t, "event: snapshot\n", event)
	require.Contains(t, data, `"recordId":"second"`)
}

func TestSampleSubscriptionUnregisterAfterRecordRemoval(t *testing.T) {
	a := newAppAPI(t)
	key, _ := a.provision()
	a.apply(key, 200, order("first", 1, false))
	a.apply(key, 200, order("second", 1, false))
	created := a.post(key, "sample-subscriptions", object{}, 200)
	id := created["subscriptionId"].(string)
	registered := a.post(key, "sample-subscriptions:register", object{"subscriptionId": id, "collectionId": "orders", "recordIds": []string{"first", "second"}, "expectedVersion": created["version"]}, 200)
	other := a.post(a.admin, "apps/keys/create", object{"appId": "maintenance", "name": "other-owner"}, 200)["apiKey"].(string)
	require.NoError(t, a.svc.App.Store.UnsDB().Exec("UPDATE public.uns_record SET deleted_at=NOW() WHERE collection_id=? AND id=?", "orders", "first").Error)
	remove := object{"subscriptionId": id, "collectionId": "orders", "recordIds": []string{"first"}, "expectedVersion": registered["version"]}
	a.post(other, "sample-subscriptions:unregister", remove, 404)
	require.NoError(t, a.svc.App.Store.UnsDB().Exec("UPDATE public.uns_record SET deleted_at=NOW() WHERE collection_id=? AND id=?", "orders", "second").Error)
	a.post(key, "sample-subscriptions:unregister", remove, 404)
	require.NoError(t, a.svc.App.Store.UnsDB().Exec("UPDATE public.uns_record SET deleted_at=NULL WHERE collection_id=? AND id=?", "orders", "second").Error)
	updated := a.post(key, "sample-subscriptions:unregister", remove, 200)
	require.Equal(t, []any{"second"}, updated["recordIds"])
	a.post(key, "sample-subscriptions:get", object{"subscriptionId": id}, 200)
	require.NoError(t, a.svc.App.Store.UnsDB().Exec("UPDATE public.uns_record SET deleted_at=NOW() WHERE collection_id=? AND id=?", "orders", "second").Error)
	updated = a.post(key, "sample-subscriptions:unregister", object{"subscriptionId": id, "collectionId": "orders", "recordIds": []string{"second"}, "expectedVersion": updated["version"]}, 200)
	require.Empty(t, updated["recordIds"])
}

func TestSampleSubscriptionDeleteAfterRecordRemoval(t *testing.T) {
	a := newAppAPI(t)
	key, _ := a.provision()
	a.apply(key, 200, order("first", 1, false))
	created := a.post(key, "sample-subscriptions", object{}, 200)
	id := created["subscriptionId"].(string)
	a.post(key, "sample-subscriptions:register", object{"subscriptionId": id, "collectionId": "orders", "recordIds": []string{"first"}, "expectedVersion": created["version"]}, 200)
	other := a.post(a.admin, "apps/keys/create", object{"appId": "maintenance", "name": "other-owner"}, 200)["apiKey"].(string)
	require.NoError(t, a.svc.App.Store.UnsDB().Exec("UPDATE public.uns_record SET deleted_at=NOW() WHERE collection_id=? AND id=?", "orders", "first").Error)
	a.post(key, "sample-subscriptions:get", object{"subscriptionId": id}, 404)
	a.post(other, "sample-subscriptions:delete", object{"subscriptionId": id}, 404)
	a.post(key, "sample-subscriptions:delete", object{"subscriptionId": id}, 200)
	a.post(key, "sample-subscriptions:delete", object{"subscriptionId": id}, 404)
}

func TestSampleSubscriptionHTTPAppAuthorization(t *testing.T) {
	a := newAppAPI(t)
	key, keyID := a.provision()
	a.apply(key, 200, order("first", 1, false))
	secondKey := a.post(a.admin, "apps/keys/create", object{"appId": "maintenance", "name": "other-server"}, 200)["apiKey"].(string)
	created := a.post(key, "sample-subscriptions", object{}, 200)
	id := created["subscriptionId"].(string)
	version := created["version"]
	a.post(secondKey, "sample-subscriptions:get", object{"subscriptionId": id}, 404)
	a.post(key, "sample-subscriptions:register", object{"subscriptionId": id, "collectionId": "private", "recordIds": []string{"secret"}, "expectedVersion": version}, 403)
	unchanged := a.post(key, "sample-subscriptions:get", object{"subscriptionId": id}, 200)
	require.Equal(t, version, unchanged["version"])
	registered := a.post(key, "sample-subscriptions:register", object{"subscriptionId": id, "collectionId": "orders", "recordIds": []string{"first"}, "expectedVersion": version}, 200)
	require.Equal(t, []any{"first"}, registered["recordIds"])
	request, err := http.NewRequest(http.MethodGet, a.server.URL+"/openapi/v2/uns/samples:subscribe?subscriptionId="+id, nil)
	require.NoError(t, err)
	request.Header.Set("Accept", "text/event-stream")
	request.Header.Set("X-API-Key", key)
	client := &http.Client{Timeout: 10 * time.Second}
	response, err := client.Do(request)
	require.NoError(t, err)
	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(response.Body)
		response.Body.Close()
		t.Fatalf("stream rejected with status %d: %s", response.StatusCode, body)
	}
	require.Equal(t, "text/event-stream", response.Header.Get("Content-Type"))
	reader := bufio.NewReader(response.Body)
	event, err := reader.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "event: snapshot\n", event)
	data, err := reader.ReadString('\n')
	require.NoError(t, err)
	require.True(t, strings.Contains(data, `"recordId":"first"`))
	require.NoError(t, response.Body.Close())
	a.post(key, "sample-subscriptions:delete", object{"subscriptionId": id}, 200)
	a.post(key, "sample-subscriptions:get", object{"subscriptionId": id}, 404)

	created = a.post(key, "sample-subscriptions", object{}, 200)
	id, version = created["subscriptionId"].(string), created["version"]
	a.post(key, "sample-subscriptions:register", object{"subscriptionId": id, "collectionId": "orders", "recordIds": []string{"first"}, "expectedVersion": version}, 200)
	request, err = http.NewRequest(http.MethodGet, a.server.URL+"/openapi/v2/uns/samples:subscribe?subscriptionId="+id, nil)
	require.NoError(t, err)
	request.Header.Set("Accept", "text/event-stream")
	request.Header.Set("X-API-Key", key)
	client.Timeout = 20 * time.Second
	response, err = client.Do(request)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, response.StatusCode)
	reader = bufio.NewReader(response.Body)
	for i := 0; i < 3; i++ {
		_, err = reader.ReadString('\n')
		require.NoError(t, err)
	}
	a.post(a.admin, "apps/keys/revoke", object{"appId": "maintenance", "keyId": keyID}, 200)
	_, err = io.ReadAll(reader)
	require.NoError(t, err, "revoked stream must close before client timeout")
	require.NoError(t, response.Body.Close())
	a.post(key, "sample-subscriptions:get", object{"subscriptionId": id}, 401)
}

func TestCollectSampleStreamDirectAndSubscriptionModes(t *testing.T) {
	a := newAppAPI(t)
	key, _ := a.provision()
	a.apply(key, 200, order("first", 1, false))
	// Resolve the exact middleware subject used by OpenAPI requests.
	var subject contextx.Subject
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/openapi/v2/uns/sample-subscriptions", nil)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-API-Key", key)
	a.svc.ApiKeyAuth(func(w http.ResponseWriter, r *http.Request) {
		subject, _ = contextx.SubjectFrom(r.Context())
		w.WriteHeader(http.StatusNoContent)
	})(recorder, request)
	require.Equal(t, http.StatusNoContent, recorder.Code)
	require.NotEmpty(t, subject.APIKeyID)
	ctx := contextx.WithSubject(context.Background(), subject)

	direct, err := a.svc.App.UnsV2.CollectSampleStream(ctx, unsv2.SampleStreamCollectInput{
		CollectionID: "orders", RecordIDs: []string{"first"}, IncludeSnapshot: true,
		MaxEvents: 2, Timeout: 100 * time.Millisecond,
	})
	require.NoError(t, err)
	require.Len(t, direct, 1)
	raw, err := json.Marshal(direct)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"event":"snapshot"`)
	require.Contains(t, string(raw), `"state":"missing"`)
	require.Contains(t, string(raw), `"recordId":"first"`)

	created, err := a.svc.App.UnsV2.CreateSampleSubscription(ctx)
	require.NoError(t, err)
	defer func() { _ = a.svc.App.UnsV2.DeleteSampleSubscription(ctx, created.ID) }()
	registered, err := a.svc.App.UnsV2.UpdateSampleSubscription(ctx, unsv2.SampleSubscriptionUpdate{
		SubscriptionID: created.ID, CollectionID: "orders", RecordIDs: []string{"first"}, ExpectedVersion: created.Version,
	}, true)
	require.NoError(t, err)
	require.Equal(t, []string{"first"}, registered.RecordIDs)
	events, err := a.svc.App.UnsV2.CollectSampleStream(ctx, unsv2.SampleStreamCollectInput{
		SubscriptionID: created.ID, IncludeSnapshot: false, MaxEvents: 10, Timeout: 100 * time.Millisecond,
	})
	require.NoError(t, err)
	require.Empty(t, events)
}
