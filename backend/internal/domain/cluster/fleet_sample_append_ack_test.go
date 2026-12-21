package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"backend/internal/domain/unsmeta"
	"backend/internal/fleetlink"
	"backend/internal/repo"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestFleetSampleBatchFailureRequiresIndex(t *testing.T) {
	for _, invalid := range []string{`{"code":"CONFLICT"}`, `{"index":null,"code":"CONFLICT"}`, `{"index":-1,"code":"CONFLICT"}`, `{"index":0}`, `null`} {
		var failure storageSampleAppendFailure
		require.Error(t, json.Unmarshal([]byte(invalid), &failure), invalid)
	}
	var first storageSampleAppendFailure
	require.NoError(t, json.Unmarshal([]byte(`{"index":0,"code":"CONFLICT"}`), &first))
	require.Equal(t, storageSampleAppendFailure{Index: 0, Code: "CONFLICT"}, first)
}

func TestFleetSampleHTTPSReceiptDelay(t *testing.T) {
	plan, err := fleetlink.SelectPlan(fleetlink.WSS, fleetlink.HTTPS, "", false)
	require.NoError(t, err)
	cloud := storageConnection{CenterType: "cloud", ManagementTransport: fleetlink.WSS, Channels: plan}
	legacy := storageConnection{CenterType: "cloud"}
	enterprise := storageConnection{ManagementTransport: fleetlink.WSS, Channels: plan}
	for i, ms := range []time.Duration{15, 30, 60, 120, 120, 120} {
		require.Equal(t, ms*time.Millisecond, cloud.sampleAckDelay(uint(i)))
		require.Equal(t, 15*time.Millisecond, legacy.sampleAckDelay(uint(i)))
		require.Equal(t, 15*time.Millisecond, enterprise.sampleAckDelay(uint(i)))
	}
}

func TestFleetSampleCloudOutboxBatchReplayAndRetention(t *testing.T) {
	store, edge := newTestCluster(t)
	edge.cfg.DataTransport = fleetlink.WSS // local enterprise setting must not change cloud delivery
	const center, node, source = "center", "edge", "source"
	target := storageMetadataID(node, source)
	policy := repo.CollectionStoragePolicy{CenterID: center, CollectionID: source, TargetCollectionID: target, Mode: "both", Revision: 1}
	events := samplePipelineEvents(repo.MaxCollectionStorageSampleBatch, 32, time.Now().UnixMilli(), policy)
	limits := defaultStorageBatchLimits
	limits.Sample = len(events)
	edge.storageLimits = limits
	var ackAttempts atomic.Int32
	var mu sync.Mutex
	var batches []storageSampleAppendBatch
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var wire struct {
			ResourceID string
			Payload    FleetStorageTargetRequest
		}
		if json.NewDecoder(r.Body).Decode(&wire) != nil || wire.ResourceID != target || r.Header.Get("Authorization") != "Bearer fixture" {
			http.Error(w, "invalid request", 400)
			return
		}
		var result any
		status := http.StatusOK
		switch wire.Payload.Action {
		case "capabilities":
			result = storagePeerCapabilities{Limits: limits}
		case storageSampleAppendAction:
			batch := wire.Payload.AppendBatch
			if batch == nil || storageSampleAppendHash(batch.Samples) != batch.Hash {
				http.Error(w, "invalid batch", 400)
				return
			}
			mu.Lock()
			batches = append(batches, *batch)
			mu.Unlock()
			status = http.StatusAccepted
			result = storageSampleAppendAdmission{Accepted: true}
		case storageSampleAppendAckAction:
			mu.Lock()
			batch := batches[len(batches)-1]
			mu.Unlock()
			if len(wire.Payload.BatchIDs) != 1 || wire.Payload.BatchIDs[0] != batch.BatchID {
				http.Error(w, "wrong batch", 400)
				return
			}
			ack := storageSampleAppendAck{BatchID: batch.BatchID, Hash: batch.Hash, Count: len(events)}
			switch ackAttempts.Add(1) {
			case 1:
				result = storageSampleAppendAcks{} // Admission preceded visibility of the durable ACK.
			case 2:
				ack.Hash = "different"
				result = storageSampleAppendAcks{Acks: []storageSampleAppendAck{ack}}
			default:
				ack.Failures = []storageSampleAppendFailure{{Index: 1, Code: "CONFLICT"}}
				result = storageSampleAppendAcks{Acks: []storageSampleAppendAck{ack}}
			}
		default:
			t.Errorf("unexpected Sample action %q", wire.Payload.Action)
			http.Error(w, "unexpected", 400)
			return
		}
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"code": status, "data": result})
	}))
	defer server.Close()
	conn := configureSampleTestPeer(t, edge, server, center, node, target)
	conn.CenterType = "cloud"
	require.NoError(t, writeFleetState(edge.cfg.IdentityDir, "connection.json", conn))
	ctx := context.Background()
	pending := edge.DeliverCollectionStorageBatch(ctx, events)
	_, appendCenter, _, mergeLimits := edge.collectionStorageWindowClaimLimit()
	require.Equal(t, center, appendCenter)
	require.Equal(t, limits.Sample, mergeLimits.Sample)
	require.Equal(t, limits.MaxRequestBytes, mergeLimits.MaxRequestBytes)
	for _, event := range events {
		if pending[event.EventID] == nil {
			t.Fatalf("acknowledged %s without matching batch receipt", event.EventID)
		}
	}
	var proofs int64
	require.NoError(t, store.UnsDB().Table("uns_collection_legacy_sample_batch_ack").Count(&proofs).Error)
	require.Zero(t, proofs)
	result := edge.DeliverCollectionStorageBatch(ctx, events)
	for i, event := range events {
		if i == 1 {
			require.Equal(t, repo.CollectionMemberFailure{Status: "rejected", Code: "CONFLICT"}, result[event.EventID])
		} else if err := result[event.EventID]; err != nil {
			t.Fatalf("member %d: %v", i, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, batches, 2)
	require.Equal(t, batches[0].BatchID, batches[1].BatchID)
	require.Equal(t, batches[0].Hash, batches[1].Hash)
	var proof struct {
		Count          int
		IncludesFailed bool
	}
	require.NoError(t, store.UnsDB().Raw("SELECT jsonb_array_length(event_ids) AS count, jsonb_exists(event_ids, ?) AS includes_failed FROM uns_collection_legacy_sample_batch_ack WHERE batch_id=?", events[1].EventID, batches[0].BatchID).Scan(&proof).Error)
	require.Equal(t, len(events)-1, proof.Count)
	require.False(t, proof.IncludesFailed)
}

func TestFleetSampleBackfillWindowKeepsUnconfirmedPage(t *testing.T) {
	unsmeta.SetCollectionStorageWindowCenter("")
	t.Cleanup(func() { unsmeta.SetCollectionStorageWindowCenter("") })
	store, edge := newTestCluster(t)
	ctx := context.Background()
	db := store.UnsDB()
	service := unsmeta.New()
	collection, err := service.Save(ctx, "", "collection", 0, unsmeta.Document{Name: "Batch backfill", RecordSchema: &unsmeta.Schema{Type: "object"}, SampleSchema: &unsmeta.Schema{Type: "object"}})
	require.NoError(t, err)
	_, err = service.SaveRecord(ctx, collection.ID, "point", 0, map[string]any{})
	require.NoError(t, err)
	const node, center = "edge", "center"
	target := storageMetadataID(node, collection.ID)
	require.NoError(t, repo.SaveGlobalStorage(db, repo.GlobalStoragePolicy{ID: "edge", Mode: "both", CenterID: center, Revision: 1}))
	require.NoError(t, repo.SaveStorageSyncScope(db, repo.StorageSyncScope{ID: "edge", Mode: "selected", CollectionIDs: []string{collection.ID}, Revision: 1}))
	require.NoError(t, db.Create(&repo.StorageCollectionMapping{CollectionID: collection.ID, CenterID: center, TargetCollectionID: target, SourceRevision: collection.Revision}).Error)
	require.NoError(t, repo.NewStorageOutboxRepo(db).EnqueueOutbox(ctx, repo.OutboxEvent{EventID: "capacity", EventType: repo.CollectionStorageEvent, AggregateID: "seed", Payload: json.RawMessage(`{}`)}))
	require.NoError(t, db.Exec("UPDATE uns_storage_queue_budget SET max_events=1 WHERE budget_id='collection-storage'").Error)
	base := time.Now().UnixMilli()
	const total = 20
	samples := make([]unsmeta.SampleInput, total)
	for i := range samples {
		samples[i] = unsmeta.SampleInput{RecordID: "point", Time: base + int64(i), Data: map[string]any{"v": i}}
	}
	_, err = service.AppendSamples(ctx, collection.ID, samples)
	require.NoError(t, err)
	require.NoError(t, db.Exec("UPDATE uns_storage_queue_budget SET max_events=1000 WHERE budget_id='collection-storage'").Error)
	var numericReady atomic.Bool
	var firstAck atomic.Bool
	var posted []storageSampleAppendBatch
	var mu sync.Mutex
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/node/v1/fleet/execution/tokens/exchange" {
			_ = json.NewEncoder(w).Encode(map[string]any{"code": http.StatusOK, "data": map[string]any{"token": "fixture", "expiresAt": time.Now().Add(time.Hour).UnixMilli()}})
			return
		}
		var request struct{ Payload FleetStorageTargetRequest }
		if json.NewDecoder(r.Body).Decode(&request) != nil {
			http.Error(w, "invalid", 400)
			return
		}
		var data any
		code := http.StatusOK
		switch request.Payload.Action {
		case "capabilities":
			if !numericReady.Load() {
				http.Error(w, "numeric limits temporarily unavailable", http.StatusServiceUnavailable)
				return
			}
			data = storagePeerCapabilities{Limits: defaultStorageBatchLimits}
		case storageSampleAppendAction:
			mu.Lock()
			posted = append(posted, *request.Payload.AppendBatch)
			mu.Unlock()
			code = http.StatusAccepted
			data = storageSampleAppendAdmission{Accepted: true}
		case storageSampleAppendAckAction:
			mu.Lock()
			batch := posted[len(posted)-1]
			mu.Unlock()
			var rows []storageSampleAppendRow
			_ = json.Unmarshal(batch.Samples, &rows)
			ack := storageSampleAppendAck{BatchID: batch.BatchID, Hash: batch.Hash, Count: len(rows), Failures: []storageSampleAppendFailure{{Index: 0, Code: "CONFLICT"}}}
			if !firstAck.Swap(true) {
				ack.Count++
			}
			data = storageSampleAppendAcks{Acks: []storageSampleAppendAck{ack}}
		default:
			t.Errorf("unexpected window action %s", request.Payload.Action)
			http.Error(w, "invalid", 400)
			return
		}
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]any{"code": code, "data": data})
	}))
	defer server.Close()
	conn := configureSampleTestPeer(t, edge, server, center, node, target)
	n, err := edge.stageCollectionStorageBackfillAppend(ctx)
	require.NoError(t, err)
	require.Equal(t, legacyStorageBatchLimits.Sample, n)
	var pending int64
	require.NoError(t, db.Table("uns_collection_storage_sample_backfill").Count(&pending).Error)
	require.EqualValues(t, total-legacyStorageBatchLimits.Sample, pending)
	windows, err := repo.ClaimCollectionStorageWindows(ctx, "test", 1, time.Minute.Milliseconds())
	require.NoError(t, err)
	require.Len(t, windows, 1)
	var intent unsmeta.CollectionStorageWindow
	require.NoError(t, json.Unmarshal(windows[0].Payload, &intent))
	require.ErrorIs(t, edge.appendCollectionStorageWindow(ctx, windows[0], intent, false), errStorageBatchReceipt)
	page, err := repo.NextCollectionStorageWindowPage(ctx, windows[0])
	require.NoError(t, err)
	require.NotEmpty(t, page.BatchID)
	numericReady.Store(true)
	edge.mu.Lock()
	delete(edge.storagePeers, conn)
	edge.mu.Unlock()
	require.NoError(t, edge.appendCollectionStorageWindow(ctx, windows[0], intent, false))
	var result struct {
		Status string
		Result json.RawMessage
	}
	require.NoError(t, db.Table("uns_collection_storage_window_page").Where("window_id=?", windows[0].ID).Take(&result).Error)
	require.Equal(t, "rejected", result.Status)
	var ack storageSampleAppendAck
	require.NoError(t, json.Unmarshal(result.Result, &ack))
	require.Equal(t, []storageSampleAppendFailure{{Index: 0, Code: "CONFLICT"}}, ack.Failures)
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, posted, 2)
	require.Equal(t, page.BatchID, posted[0].BatchID)
	require.Equal(t, posted[0], posted[1])
}

func configureSampleTestPeer(t *testing.T, edge *Service, server *httptest.Server, center, node, target string) storageConnection {
	t.Helper()
	conn := storageConnection{CenterID: center, NodeID: node, CenterURL: server.URL, CenterTLSFingerprint: digest(server.Certificate().RawSubjectPublicKeyInfo)}
	edge.cfg.CollaborationEnabled = true
	edge.cfg.IdentityDir, edge.cfg.TLSCAFile = t.TempDir(), filepath.Join(t.TempDir(), "peer-ca.pem")
	require.NoError(t, os.Chmod(edge.cfg.IdentityDir, 0700))
	require.NoError(t, writeFleetState(edge.cfg.IdentityDir, "connection.json", conn))
	require.NoError(t, os.WriteFile(edge.cfg.TLSCAFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600))
	edge.fleetTokens = map[string]cachedFleetToken{server.URL + "/" + node + "/storage.target/" + target + "//0": {Token: "fixture", ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}}
	return conn
}

func TestFleetSampleWorkerConfirmsConcurrentPages(t *testing.T) {
	store, edge := newTestCluster(t)
	const center, node, source = "center", "edge", "source"
	target := storageMetadataID(node, source)
	policy := repo.CollectionStoragePolicy{CenterID: center, CollectionID: source, TargetCollectionID: target, Revision: 1, Mode: "center"}
	edge.storageLimits = legacyStorageBatchLimits
	events := samplePipelineEvents(64, 1, time.Now().UnixMilli(), policy)
	for i := range events {
		events[i].AggregateID, events[i].Status, events[i].LockedBy, events[i].LockedUntilTime = source, "pending", "", 0
		events[i].CreatedTime = time.Now().Add(-time.Second)
	}
	require.NoError(t, store.UnsDB().Table("uns_collection_storage_outbox").Create(&events).Error)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	gate := make(chan struct{})
	arrived := make(chan struct{}, 4)
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	var mu sync.Mutex
	acks := map[string]storageSampleAppendAck{}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct{ Payload FleetStorageTargetRequest }
		if json.NewDecoder(r.Body).Decode(&request) != nil {
			http.Error(w, "invalid", 400)
			return
		}
		var data any
		status := http.StatusOK
		switch request.Payload.Action {
		case "capabilities":
			data = storagePeerCapabilities{Limits: legacyStorageBatchLimits}
		case storageSampleAppendAction:
			batch := request.Payload.AppendBatch
			var rows []storageSampleAppendRow
			if batch == nil || json.Unmarshal(batch.Samples, &rows) != nil || len(rows) != 16 {
				http.Error(w, "page size", 400)
				return
			}
			ack := storageSampleAppendAck{BatchID: batch.BatchID, Hash: batch.Hash, Count: len(rows)}
			for i, row := range rows {
				if row.LegacyEventID == events[1].EventID {
					ack.Failures = []storageSampleAppendFailure{{Index: i, Code: "CONFLICT"}}
				}
			}
			mu.Lock()
			acks[batch.BatchID] = ack
			mu.Unlock()
			select {
			case arrived <- struct{}{}:
			case <-ctx.Done():
				return
			}
			select {
			case <-gate:
			case <-ctx.Done():
				return
			}
			status = http.StatusAccepted
			data = storageSampleAppendAdmission{Accepted: true}
		case storageSampleAppendAckAction:
			mu.Lock()
			ack := acks[request.Payload.BatchIDs[0]]
			mu.Unlock()
			data = storageSampleAppendAcks{Acks: []storageSampleAppendAck{ack}}
		default:
			t.Errorf("unexpected Sample action %s", request.Payload.Action)
			http.Error(w, "invalid", 400)
			return
		}
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"code": status, "data": data})
	}))
	defer server.Close()
	conn := configureSampleTestPeer(t, edge, server, center, node, target)
	require.Equal(t, legacyStorageBatchLimits.Sample, edge.storageCollectionLimits(ctx, conn, target).Sample)
	seedStorageWindow(t, &edge.storageWindow, storageSampleWindowKey(conn), 3)
	worker := edge.collectionStorageWorker(ctx)
	worker.Start(ctx)
	defer func() { release(); cancel(); worker.Stop() }()
	for range 3 {
		select {
		case <-arrived:
		case <-ctx.Done():
			t.Fatal("three negotiated Sample pages did not start")
		}
	}
	other, err := repo.NewStorageOutboxRepo(store.UnsDB()).ClaimOutboxByTypes(ctx, "competing", []string{repo.CollectionStorageEvent}, 64, 60000)
	require.NoError(t, err)
	require.Empty(t, other)
	release()
	require.Eventually(t, func() bool {
		var state struct{ Done, Rejected int }
		err := store.UnsDB().Raw("SELECT count(*) FILTER (WHERE status='done') AS done, count(*) FILTER (WHERE status='rejected' AND event_id=?) AS rejected FROM uns_collection_storage_outbox", events[1].EventID).Scan(&state).Error
		return err == nil && state.Done == 63 && state.Rejected == 1
	}, 10*time.Second, 20*time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, acks, 4)
}

func TestFleetBatchBackfillRetriesFrozenPage(t *testing.T) {
	for _, retry := range []string{"https", fleetlink.WSS} {
		t.Run(retry, func(t *testing.T) { testBackfillRetry(t, retry) })
	}
}

func testBackfillRetry(t *testing.T, retry string) {
	store, edge := newTestCluster(t)
	ctx, db := context.Background(), store.UnsDB()
	service := unsmeta.New()
	collection, err := service.Save(ctx, "", "collection", 0, unsmeta.Document{Name: "Batch recovery", RecordSchema: &unsmeta.Schema{Type: "object"}, SampleSchema: &unsmeta.Schema{Type: "object"}})
	require.NoError(t, err)
	_, err = service.SaveRecord(ctx, collection.ID, "point", 0, map[string]any{})
	require.NoError(t, err)
	const node, center = "edge", "center"
	target := storageMetadataID(node, collection.ID)
	require.NoError(t, repo.SaveGlobalStorage(db, repo.GlobalStoragePolicy{ID: "edge", Mode: "both", CenterID: center, Revision: 1}))
	require.NoError(t, repo.SaveStorageSyncScope(db, repo.StorageSyncScope{ID: "edge", Mode: "selected", CollectionIDs: []string{collection.ID}, Revision: 1}))
	require.NoError(t, db.Create(&repo.StorageCollectionMapping{CollectionID: collection.ID, CenterID: center, TargetCollectionID: target, SourceRevision: collection.Revision}).Error)
	require.NoError(t, repo.NewStorageOutboxRepo(db).EnqueueOutbox(ctx, repo.OutboxEvent{EventID: "capacity", EventType: repo.CollectionStorageEvent, AggregateID: "seed", Payload: json.RawMessage(`{}`)}))
	require.NoError(t, db.Exec(`UPDATE public.uns_storage_queue_budget SET max_events=1 WHERE budget_id='collection-storage'`).Error)
	stamp := time.Now().UnixMilli()
	_, err = service.AppendSamples(ctx, collection.ID, []unsmeta.SampleInput{{RecordID: "point", Time: stamp, Data: map[string]any{"v": 1}}, {RecordID: "point", Time: stamp + 1, Data: map[string]any{"v": 2}}})
	require.NoError(t, err)
	require.NoError(t, db.Exec(`UPDATE public.uns_storage_queue_budget SET max_events=1000 WHERE budget_id='collection-storage'`).Error)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		result := tx.Exec(`INSERT INTO public.uns_collection_storage_sample_backfill_batch(binding_id,collection_id,generation,identities)
			SELECT binding_id,collection_id,generation,jsonb_agg(jsonb_build_object('recordId',record_id,'time',(extract(epoch FROM sample_time)*1000)::bigint) ORDER BY record_id,sample_time)
			FROM public.uns_collection_storage_sample_backfill WHERE collection_id=? GROUP BY binding_id,collection_id,generation`, collection.ID)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return repo.ErrConflict
		}
		return tx.Exec(`DELETE FROM public.uns_collection_storage_sample_backfill WHERE collection_id=?`, collection.ID).Error
	}))
	var firstAck, viaSocket atomic.Bool
	var posted []storageSampleAppendBatch
	var mu sync.Mutex
	defer edge.data.close()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/node/v1/fleet/execution/tokens/exchange" {
			_ = json.NewEncoder(w).Encode(map[string]any{"code": http.StatusOK, "data": map[string]any{"token": "fixture", "expiresAt": time.Now().Add(time.Hour).UnixMilli()}})
			return
		}
		if r.URL.Path == fleetlink.DataPath {
			serveTestData(w, r, func(ctx context.Context, scope, token string, body []byte) fleetlink.Result {
				var request struct{ Payload FleetStorageTargetRequest }
				if json.Unmarshal(body, &request) != nil || request.Payload.Action != storageSampleAppendAction || request.Payload.AppendBatch == nil {
					return fleetlink.Result{Status: 400, Body: []byte("{}")}
				}
				batch := *request.Payload.AppendBatch
				mu.Lock()
				posted = append(posted, batch)
				mu.Unlock()
				viaSocket.Store(true)
				ack := storageSampleAppendAck{BatchID: batch.BatchID, Hash: batch.Hash, Count: 2}
				return fleetlink.Result{Status: 200, Body: storageJSON(map[string]any{"code": 200, "data": storageSampleAppendAcks{Acks: []storageSampleAppendAck{ack}}})}
			})
			return
		}
		var request struct{ Payload FleetStorageTargetRequest }
		if json.NewDecoder(r.Body).Decode(&request) != nil {
			http.Error(w, "invalid", 400)
			return
		}
		var data any
		code := http.StatusOK
		switch request.Payload.Action {
		case "capabilities":
			data = storagePeerCapabilities{Limits: defaultStorageBatchLimits}
		case storageSampleAppendAction:
			mu.Lock()
			posted = append(posted, *request.Payload.AppendBatch)
			mu.Unlock()
			code = http.StatusAccepted
			data = storageSampleAppendAdmission{Accepted: true}
		case storageSampleAppendAckAction:
			mu.Lock()
			batch := posted[len(posted)-1]
			mu.Unlock()
			var rows []storageSampleAppendRow
			_ = json.Unmarshal(batch.Samples, &rows)
			ack := storageSampleAppendAck{BatchID: batch.BatchID, Hash: batch.Hash, Count: len(rows)}
			if !firstAck.Swap(true) {
				ack.Count++
			}
			data = storageSampleAppendAcks{Acks: []storageSampleAppendAck{ack}}
		default:
			t.Errorf("unexpected action %s", request.Payload.Action)
			http.Error(w, "invalid", 400)
			return
		}
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]any{"code": code, "data": data})
	}))
	defer server.Close()
	configureSampleTestPeer(t, edge, server, center, node, target)
	count, err := edge.stageCollectionStorageBackfillAppend(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, count)
	windows, err := repo.ClaimCollectionStorageWindows(ctx, "batch-test", 1, time.Minute.Milliseconds())
	require.NoError(t, err)
	require.Len(t, windows, 1)
	var intent unsmeta.CollectionStorageWindow
	require.NoError(t, json.Unmarshal(windows[0].Payload, &intent))
	require.ErrorIs(t, edge.appendCollectionStorageWindow(ctx, windows[0], intent, false), errStorageBatchReceipt)
	page, err := repo.NextCollectionStorageWindowPage(ctx, windows[0])
	require.NoError(t, err)
	require.NotEmpty(t, page.BatchID)
	// Operator changes transport while a previously admitted HTTP batch
	// is still unconfirmed. Resume the identical stored batch and rows.
	edge.cfg.DataTransport = retry
	require.NoError(t, edge.appendCollectionStorageWindow(ctx, windows[0], intent, false))
	require.Equal(t, retry == fleetlink.WSS, viaSocket.Load())
	var status string
	require.NoError(t, db.Raw(`SELECT status FROM public.uns_collection_storage_window WHERE id=?`, windows[0].ID).Scan(&status).Error)
	require.Equal(t, "done", status)
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, posted, 2)
	require.Equal(t, page.BatchID, posted[0].BatchID)
	require.Equal(t, posted[0], posted[1])
}

func TestFleetBackfillWorkersDrainBatches(t *testing.T) {
	unsmeta.SetCollectionStorageWindowCenter("")
	t.Cleanup(func() { unsmeta.SetCollectionStorageWindowCenter("") })
	store, edge := newTestCluster(t)
	ctx, db := context.Background(), store.UnsDB()
	service := unsmeta.New()
	collection, err := service.Save(ctx, "", "collection", 0, unsmeta.Document{Name: "Parallel recovery", RecordSchema: &unsmeta.Schema{Type: "object"}, SampleSchema: &unsmeta.Schema{Type: "object"}})
	require.NoError(t, err)
	const points = 8
	for i := range points {
		_, err := service.SaveRecord(ctx, collection.ID, fmt.Sprintf("point-%d", i), 0, map[string]any{})
		require.NoError(t, err)
	}
	const node, center = "edge", "center"
	target := storageMetadataID(node, collection.ID)
	require.NoError(t, repo.SaveGlobalStorage(db, repo.GlobalStoragePolicy{ID: "edge", Mode: "both", CenterID: center, Revision: 1}))
	require.NoError(t, repo.SaveStorageSyncScope(db, repo.StorageSyncScope{ID: "edge", Mode: "selected", CollectionIDs: []string{collection.ID}, Revision: 1}))
	require.NoError(t, db.Create(&repo.StorageCollectionMapping{CollectionID: collection.ID, CenterID: center, TargetCollectionID: target, SourceRevision: collection.Revision}).Error)
	require.NoError(t, repo.NewStorageOutboxRepo(db).EnqueueOutbox(ctx, repo.OutboxEvent{EventID: "capacity", EventType: repo.CollectionStorageEvent, AggregateID: "seed", Payload: json.RawMessage(`{}`)}))
	require.NoError(t, db.Exec(`UPDATE public.uns_storage_queue_budget SET max_events=1 WHERE budget_id='collection-storage'`).Error)
	stamp := time.Now().UnixMilli()
	samples := make([]unsmeta.SampleInput, points)
	for i := range samples {
		samples[i] = unsmeta.SampleInput{RecordID: fmt.Sprintf("point-%d", i), Time: stamp, Data: map[string]any{"v": i}}
	}
	_, err = service.AppendSamples(ctx, collection.ID, samples)
	require.NoError(t, err)
	require.NoError(t, db.Exec(`UPDATE public.uns_storage_queue_budget SET max_events=1000 WHERE budget_id='collection-storage'`).Error)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		result := tx.Exec(`INSERT INTO public.uns_collection_storage_sample_backfill_batch(binding_id,collection_id,generation,identities)
			SELECT binding_id,collection_id,generation,jsonb_agg(jsonb_build_object('recordId',record_id,'time',(extract(epoch FROM sample_time)*1000)::bigint))
			FROM public.uns_collection_storage_sample_backfill WHERE collection_id=? GROUP BY binding_id,collection_id,generation,record_id`, collection.ID)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != points {
			return repo.ErrConflict
		}
		return tx.Exec(`DELETE FROM public.uns_collection_storage_sample_backfill WHERE collection_id=?`, collection.ID).Error
	}))
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/node/v1/fleet/execution/tokens/exchange" {
			_ = json.NewEncoder(w).Encode(map[string]any{"code": http.StatusOK, "data": map[string]any{"token": "fixture", "expiresAt": time.Now().Add(time.Hour).UnixMilli()}})
			return
		}
		var request struct{ Payload FleetStorageTargetRequest }
		if json.NewDecoder(r.Body).Decode(&request) != nil || request.Payload.Action != "capabilities" {
			http.Error(w, "invalid", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": http.StatusOK, "data": storagePeerCapabilities{Limits: defaultStorageBatchLimits}})
	}))
	defer server.Close()
	configureSampleTestPeer(t, edge, server, center, node, target)
	workCtx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	for range collectionStorageBackfillWorkers {
		workers.Add(1)
		go func() { defer workers.Done(); edge.runCollectionStorageBackfill(workCtx) }()
	}
	defer func() { cancel(); workers.Wait() }()
	require.Eventually(t, func() bool {
		var pending, staged int64
		if db.Raw(`SELECT count(*) FROM public.uns_collection_storage_sample_backfill_batch WHERE collection_id=? AND status='pending'`, collection.ID).Scan(&pending).Error != nil {
			return false
		}
		if db.Raw(`SELECT COALESCE(sum(p.sample_count),0) FROM public.uns_collection_storage_window_page p JOIN public.uns_collection_storage_window w ON w.id=p.window_id WHERE w.collection_id=?`, collection.ID).Scan(&staged).Error != nil {
			return false
		}
		return pending == 0 && staged == points
	}, 20*time.Second, 25*time.Millisecond)
	var exact int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM public.uns_collection_storage_window w
		JOIN public.uns_collection_storage_window_page p ON p.window_id=w.id
		CROSS JOIN LATERAL jsonb_to_recordset(p.payload) AS row("recordId" text,"time" bigint,sample jsonb)
		JOIN public.uns_sample s ON s.collection_id=w.collection_id AND s.record_id=row."recordId"
		 AND s.time=TIMESTAMPTZ 'epoch'+row."time"*interval '1 millisecond' AND s.data=row.sample
		WHERE w.collection_id=?`, collection.ID).Scan(&exact).Error)
	require.EqualValues(t, points, exact)
}

// The Center loses its first socket after the transaction commits. Only a
// lookup on a new connection may complete the call without replaying the POST.
func TestFleetSampleWSSLostReplyAndReceiptValidation(t *testing.T) {
	var lost atomic.Pointer[storageSampleAppendAck]
	var upgrades, appends, lookups, posts atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != fleetlink.DataPath || r.Header.Get("Authorization") != "Bearer fixture" {
			posts.Add(1)
			http.Error(w, "no fallback", http.StatusForbidden)
			return
		}
		upgrades.Add(1)
		serveTestData(w, r, func(ctx context.Context, scope, token string, body []byte) fleetlink.Result {
			var wire struct {
				ResourceID string
				Payload    FleetStorageTargetRequest
			}
			if json.Unmarshal(body, &wire) != nil || wire.ResourceID != "target" || token != "fixture" || scope != "storage.target" {
				return fleetlink.Result{Status: 400, Body: []byte("{}")}
			}
			response := func(code int, data any) fleetlink.Result {
				return fleetlink.Result{Status: code, Body: storageJSON(map[string]any{"code": code, "data": data})}
			}
			switch wire.Payload.Action {
			case storageSampleAppendAction:
				appends.Add(1)
				b := wire.Payload.AppendBatch
				switch b.BatchID {
				case "admitted":
					return response(202, storageSampleAppendAdmission{Accepted: true})
				case "wrong":
					return response(200, storageSampleAppendAcks{Acks: []storageSampleAppendAck{{BatchID: b.BatchID, Hash: "wrong", Count: 1}}})
				case "missing":
					return response(200, storageSampleAppendAcks{})
				}
			case storageSampleAppendAckAction:
				lookups.Add(1)
			default:
				return response(400, nil)
			}
			if wire.Payload.Action == storageSampleAppendAction {
				b := wire.Payload.AppendBatch
				lost.Store(&storageSampleAppendAck{BatchID: b.BatchID, Hash: b.Hash, Count: 1})
				return fleetlink.Result{} // lost reply
			}
			return response(200, storageSampleAppendAcks{Acks: []storageSampleAppendAck{*lost.Load()}})

		})
	}))
	defer srv.Close()
	edge := &Service{}
	defer edge.data.close()
	conn := configureSampleTestPeer(t, edge, srv, "center", "edge", "target")
	edge.cfg.DataTransport = fleetlink.WSS
	data := storageJSON([]storageSampleAppendRow{{RecordID: "sensor", Time: time.Now().UnixMilli(), Sample: json.RawMessage(`{"value":2}`)}})
	send := func(id string) (storageSampleAppendAck, error) {
		return edge.sendStorageSampleAppendBody(t.Context(), conn, "target", "source", id, data, 1)
	}
	ack, err := send("lost")
	require.NoError(t, err)
	require.Equal(t, "lost", ack.BatchID)
	require.Equal(t, storageSampleAppendHash(data), ack.Hash)
	require.EqualValues(t, 2, upgrades.Load())
	require.EqualValues(t, 1, appends.Load())
	require.EqualValues(t, 1, lookups.Load())
	for _, id := range []string{"admitted", "wrong", "missing"} {
		_, err := send(id)
		require.Error(t, err, id)
	}
	require.EqualValues(t, 4, appends.Load())
	require.EqualValues(t, 1, lookups.Load())
	require.EqualValues(t, 2, upgrades.Load())
	require.Zero(t, posts.Load())
}

func TestFleetDataPeerTrustAndConcurrency(t *testing.T) {
	var upgrades atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrades.Add(1)
		serveTestData(w, r, func(context.Context, string, string, []byte) fleetlink.Result {
			return fleetlink.Result{Status: 200, Body: []byte(`{"code":200,"data":true}`)}
		})
	}))
	defer srv.Close()
	edge := &Service{}
	defer edge.data.close()
	conn := configureSampleTestPeer(t, edge, srv, "center", "edge", "target")
	edge.cfg.DataTransport = fleetlink.WSS
	request := func(c storageConnection) error {
		_, err := edge.sendStorageWSS(t.Context(), c, "storage.target", "fixture", []byte("{}"), fleetResponseBytes)
		return err
	}
	wrong := conn
	wrong.CenterTLSFingerprint = strings.Repeat("0", 64)
	require.Error(t, request(wrong))
	noCA := conn
	noCA.CenterTLSFingerprint = ""
	ca := edge.cfg.TLSCAFile
	edge.cfg.TLSCAFile = ""
	require.Error(t, request(noCA))
	edge.cfg.TLSCAFile = ca
	require.Zero(t, upgrades.Load())
	results := make(chan error, 3*storageWindowMax)
	for range cap(results) {
		go func() { results <- request(conn) }()
	}
	for range cap(results) {
		require.NoError(t, <-results)
	}
	require.EqualValues(t, 1, upgrades.Load())
	require.NoError(t, os.WriteFile(ca, []byte("invalid CA"), 0600))
	require.Error(t, request(conn), "a pooled socket must not bypass changed trust")
	require.EqualValues(t, 1, upgrades.Load())
	edge.data.close()
	require.ErrorIs(t, request(conn), context.Canceled)
}

// The fixture speaks only the framing required by the Edge upload tests.
// A zero status simulates losing the reply after the peer committed the batch.
func serveTestData(w http.ResponseWriter, r *http.Request, reply func(context.Context, string, string, []byte) fleetlink.Result) {
	ws, err := new(websocket.Upgrader).Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer ws.Close()
	for {
		_, frame, err := ws.ReadMessage()
		if err != nil {
			return
		}
		header, body, ok := bytes.Cut(frame, []byte{'\n'})
		var request struct {
			ID           uint64
			Scope, Token string
			Size         int
		}
		if !ok || json.Unmarshal(header, &request) != nil || request.Size != len(body) {
			return
		}
		result := reply(r.Context(), request.Scope, request.Token, body)
		if result.Status == 0 {
			return
		}
		prefix := storageJSON(map[string]any{"id": request.ID, "status": result.Status, "size": len(result.Body)})
		if ws.WriteMessage(websocket.BinaryMessage, append(append(prefix, '\n'), result.Body...)) != nil {
			return
		}
	}
}
