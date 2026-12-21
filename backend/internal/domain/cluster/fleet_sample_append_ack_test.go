package cluster

import (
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

	"backend/internal/domain/unsmeta"
	"backend/internal/fleetlink"
	"backend/internal/repo"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// 验证正常入口按批提交、失败下标以及丢失回执后的幂等重放。
func TestFleetSampleBatchAcknowledgesOnlyFailures(t *testing.T) {
	f := newFleetMemberFixture(t, unsmeta.Document{})
	samples := []storageSampleAppendRow{
		{RecordID: "sensor", Time: f.stamp, Sample: json.RawMessage(`{"value":1}`)},
		{RecordID: "sensor", Time: f.stamp + 1, Sample: json.RawMessage(`{"value":2}`)},
	}
	for _, tc := range []struct {
		name     string
		rows     []storageSampleAppendRow
		failures []storageSampleAppendFailure
	}{
		{"all-good", samples, nil},
		{"all-failed", []storageSampleAppendRow{{}}, []storageSampleAppendFailure{{Index: 0, Code: "INVALID_REQUEST"}}},
		{"partial", append(append([]storageSampleAppendRow{}, samples...), storageSampleAppendRow{RecordID: "invalid", Time: f.stamp + 2, Sample: json.RawMessage(`null`)}), []storageSampleAppendFailure{{Index: 2, Code: "INVALID_REQUEST"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := json.Marshal(tc.rows)
			require.NoError(t, err)
			batch := storageSampleAppendBatch{BatchID: tc.name, SourceCollectionID: f.policy.CollectionID, Hash: storageSampleAppendHash(data), Samples: data}
			for range 2 {
				admission, err := f.cluster.AcceptCollectionStorage(f.ctx, f.claims, FleetStorageTargetRequest{Action: storageSampleAppendAction, AppendBatch: &batch}, nil)
				require.NoError(t, err)
				require.Equal(t, storageSampleAppendAdmission{Accepted: true}, admission)
				var ack storageSampleAppendAck
				require.Eventually(t, func() bool {
					response, e := f.cluster.AcceptCollectionStorage(f.ctx, f.claims, FleetStorageTargetRequest{Action: storageSampleAppendAckAction, BatchIDs: []string{batch.BatchID}}, nil)
					if e != nil {
						return false
					}
					acks := response.(storageSampleAppendAcks).Acks
					if len(acks) != 1 {
						return false
					}
					ack = acks[0]
					return true
				}, 5*time.Second, 10*time.Millisecond)
				require.True(t, ack.matches(batch, len(tc.rows)))
				require.ElementsMatch(t, tc.failures, ack.Failures)
				expected := map[string]any{"batchId": batch.BatchID, "hash": batch.Hash, "count": len(tc.rows)}
				if len(tc.failures) > 0 {
					expected["failures"] = tc.failures
				}
				require.JSONEq(t, string(storageJSON(expected)), string(storageJSON(ack)))
			}
		})
	}
	var count int64
	require.NoError(t, f.store.UnsDB().Model(&repo.UnsSample{}).Where("collection_id=?", f.target).Count(&count).Error)
	require.EqualValues(t, 2, count)
}

func TestFleetSampleBatchFailureRequiresIndex(t *testing.T) {
	for _, invalid := range []string{`{"code":"CONFLICT"}`, `{"index":null,"code":"CONFLICT"}`, `{"index":-1,"code":"CONFLICT"}`, `{"index":0}`, `null`} {
		var failure storageSampleAppendFailure
		require.Error(t, json.Unmarshal([]byte(invalid), &failure), invalid)
	}
	var first storageSampleAppendFailure
	require.NoError(t, json.Unmarshal([]byte(`{"index":0,"code":"CONFLICT"}`), &first))
	require.Equal(t, storageSampleAppendFailure{Index: 0, Code: "CONFLICT"}, first)
}

func TestFleetSampleRejectsMemberWritesBeforeAnyCommit(t *testing.T) {
	f := newFleetMemberFixture(t, unsmeta.Document{})
	record := f.delivery("r", "create", "sensor", 0, map[string]any{}, nil)
	for _, sample := range []repo.CollectionStorageDelivery{
		f.delivery("s", "sample", "sensor", 0, nil, map[string]any{"value": 1}),
		f.delivery("rs", "upsert", "sensor", 1, map[string]any{}, map[string]any{"value": 1}),
	} {
		for _, req := range []FleetStorageTargetRequest{
			{Action: "commit", Delivery: sample},
			{Action: "commitBatch", Deliveries: []repo.CollectionStorageDelivery{record, sample}},
			{Action: "commitBatch", ReceiptMode: storageMemberMode, Deliveries: []repo.CollectionStorageDelivery{record, sample}},
		} {
			result, err := f.cluster.AcceptCollectionStorage(f.ctx, f.claims, req, nil)
			require.ErrorIs(t, err, errSampleBatchRequired)
			require.Nil(t, result)
		}
	}
	for _, table := range []string{"uns_record", "uns_sample", "uns_collection_storage_receipt", "uns_collection_sample_batch_receipt"} {
		var count int64
		require.NoError(t, f.store.UnsDB().Table(table).Count(&count).Error)
		require.Zero(t, count)
	}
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

func TestFleetSampleReceiptIsAtomicAndScoped(t *testing.T) {
	f := newFleetMemberFixture(t, unsmeta.Document{})
	// Exceed the former per-item notification budget and keep one durable receipt.
	const count = 5000
	rows := make([]storageSampleAppendRow, count)
	for i := range rows {
		rows[i] = storageSampleAppendRow{RecordID: "sensor", Time: f.stamp + int64(i), Sample: json.RawMessage(`{"value":1}`)}
	}
	raw := storageJSON(rows)
	batch := storageSampleAppendBatch{BatchID: "durable", SourceCollectionID: f.policy.CollectionID, Hash: storageSampleAppendHash(raw), Samples: raw}
	db := f.store.UnsDB()
	require.NoError(t, db.Exec(`CREATE FUNCTION fail_batch_ack() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'fixture receipt unavailable'; END $$;
	CREATE TRIGGER fail_batch_ack BEFORE INSERT ON uns_collection_sample_batch_receipt FOR EACH ROW EXECUTE FUNCTION fail_batch_ack()`).Error)
	require.Error(t, f.cluster.commitStorageSampleAppend(f.ctx, f.claims, &batch))
	var n int64
	require.NoError(t, db.Model(&repo.UnsSample{}).Count(&n).Error)
	require.Zero(t, n)
	require.NoError(t, db.Exec("DROP TRIGGER fail_batch_ack ON uns_collection_sample_batch_receipt").Error)
	for range 2 {
		require.NoError(t, f.cluster.commitStorageSampleAppend(f.ctx, f.claims, &batch))
	}
	var state struct {
		ItemCount, Notifications int
		Failures                 string
	}
	require.NoError(t, db.Raw(`SELECT item_count,
	jsonb_array_length(CASE jsonb_typeof(notifications->'samples')
	 WHEN 'string' THEN (notifications->>'samples')::jsonb ELSE notifications->'samples' END) AS notifications,
	failures::text AS failures FROM uns_collection_sample_batch_receipt WHERE batch_id=?`, batch.BatchID).Scan(&state).Error)
	require.Equal(t, count, state.ItemCount)
	require.Equal(t, count, state.Notifications)
	require.JSONEq(t, "[]", state.Failures)
	require.NoError(t, db.Model(&repo.UnsSample{}).Count(&n).Error)
	require.EqualValues(t, count, n)
	require.NoError(t, db.Table("uns_collection_storage_receipt").Count(&n).Error)
	require.Zero(t, n)
	other := f.claims
	other.Subject = "another-edge"
	hidden, err := f.cluster.AcceptCollectionStorage(f.ctx, other, FleetStorageTargetRequest{Action: storageSampleAppendAckAction, BatchIDs: []string{batch.BatchID}}, nil)
	require.NoError(t, err)
	require.Empty(t, hidden.(storageSampleAppendAcks).Acks)
	_, err = f.cluster.AcceptCollectionStorage(f.ctx, other, FleetStorageTargetRequest{Action: storageSampleAppendAction, AppendBatch: &batch}, nil)
	require.ErrorIs(t, err, ErrUnauthorized)
	batch.Samples = storageJSON(rows[:1])
	batch.Hash = storageSampleAppendHash(batch.Samples)
	_, err = f.cluster.AcceptCollectionStorage(f.ctx, f.claims, FleetStorageTargetRequest{Action: storageSampleAppendAction, AppendBatch: &batch}, nil)
	require.ErrorIs(t, err, repo.ErrConflict)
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

func TestFleetSampleProjectionWaitsForBothCommits(t *testing.T) {
	f := newFleetMemberFixture(t, unsmeta.Document{})
	edge := &Service{}
	var loseAck atomic.Bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Payload FleetStorageTargetRequest }
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			http.Error(w, "invalid", 400)
			return
		}
		result, err := f.cluster.AcceptCollectionStorage(r.Context(), f.claims, req.Payload, nil)
		if err != nil {
			t.Errorf("action %s: %v", req.Payload.Action, err)
			http.Error(w, "invalid", 400)
			return
		}
		status := http.StatusOK
		if req.Payload.Action == storageSampleAppendAction {
			status = http.StatusAccepted
		}
		if acks, ok := result.(storageSampleAppendAcks); ok && len(acks.Acks) == 1 && !loseAck.Swap(true) {
			acks.Acks[0].Hash = "wrong"
		}
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"code": status, "data": result})
	}))
	defer server.Close()
	conn := configureSampleTestPeer(t, edge, server, f.policy.CenterID, f.claims.Subject, f.target)
	d := f.delivery("attached", "upsert", "sensor", 1, map[string]any{"value": 1}, map[string]any{"value": 2})
	sample, projection, err := splitStoredRecordProjection(d)
	require.NoError(t, err)
	require.NotNil(t, projection)
	require.ErrorIs(t, edge.deliverStoredRecordProjection(f.ctx, conn, *projection, sample, ""), errStorageBatchReceipt)
	var n int64
	require.NoError(t, f.store.UnsDB().Table("uns_collection_legacy_sample_batch_ack").Count(&n).Error)
	require.Zero(t, n)
	require.NoError(t, edge.deliverStoredRecordProjection(f.ctx, conn, *projection, sample, ""))
	record, err := repo.NewUnsMetaRepo(f.ctx).Record(f.ctx, f.target, "sensor")
	require.NoError(t, err)
	require.EqualValues(t, 1, record.Revision)
	for _, table := range []string{"uns_sample", "uns_collection_sample_batch_receipt", "uns_collection_legacy_sample_batch_ack"} {
		require.NoError(t, f.store.UnsDB().Table(table).Count(&n).Error)
		require.EqualValues(t, 1, n, table)
	}
	for _, id := range []string{
		f.claims.Subject + "/" + projectedStorageRecordID(d.EventID),
		repo.FleetBatchSampleReceiptID(f.claims.Subject, d.EventID),
		repo.FleetProjectedRecordProofID(f.claims.Subject, d.EventID, f.target, "sensor"),
	} {
		require.NoError(t, f.store.UnsDB().Table("uns_collection_storage_receipt").Where("event_id=?", id).Count(&n).Error)
		require.EqualValues(t, 1, n, id)
	}
}

func TestFleetRolloutBatchSampleRequiresRecordProjection(t *testing.T) {
	f := newFleetMemberFixture(t, unsmeta.Document{
		SampleSchema: &unsmeta.Schema{Type: "object", Properties: map[string]unsmeta.Schema{"temperature": {Type: "number"}}, Required: []string{"temperature"}},
	})
	const eventID, recordID = "rollout-event", "qa-point"
	delivery := f.delivery(eventID, "upsert", recordID, 1, map[string]any{}, map[string]any{"temperature": 2468})
	row, projection, err := splitStoredRecordProjection(delivery)
	require.NoError(t, err)
	require.NotNil(t, projection)
	body := storageJSON([]storageSampleAppendRow{row})
	batch := storageSampleAppendBatch{BatchID: "rollout-batch", SourceCollectionID: f.policy.CollectionID, Hash: storageSampleAppendHash(body), Samples: body}
	started := f.stamp - time.Minute.Milliseconds()
	lookup := func(node, collection, record, event, field string, stamp int64) (repo.FleetRolloutSampleReceipt, bool, error) {
		return repo.FindFleetRolloutSample(f.ctx, node, collection, record, event, field, stamp, started)
	}
	db := f.store.UnsDB()
	require.NoError(t, db.Exec(`CREATE FUNCTION fail_rollout_batch_receipt() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'fixture'; END $$;
		CREATE TRIGGER fail_rollout_batch_receipt BEFORE INSERT ON uns_collection_sample_batch_receipt FOR EACH ROW EXECUTE FUNCTION fail_rollout_batch_receipt()`).Error)
	require.Error(t, f.cluster.commitStorageSampleAppend(f.ctx, f.claims, &batch))
	var sampleCount, proofCount int64
	require.NoError(t, db.Model(&repo.UnsSample{}).Where("collection_id=? AND record_id=?", f.target, recordID).Count(&sampleCount).Error)
	require.NoError(t, db.Table("uns_collection_storage_receipt").Where("event_id=?", repo.FleetBatchSampleReceiptID(f.claims.Subject, eventID)).Count(&proofCount).Error)
	require.Zero(t, sampleCount)
	require.Zero(t, proofCount)
	require.NoError(t, db.Exec("DROP TRIGGER fail_rollout_batch_receipt ON uns_collection_sample_batch_receipt").Error)
	require.NoError(t, f.cluster.commitStorageSampleAppend(f.ctx, f.claims, &batch))
	require.NoError(t, f.store.UnsDB().Model(&repo.UnsSample{}).Where("collection_id=? AND record_id=?", f.target, recordID).Count(&sampleCount).Error)
	require.NoError(t, f.store.UnsDB().Table("uns_collection_storage_receipt").Where("event_id=?", repo.FleetBatchSampleReceiptID(f.claims.Subject, eventID)).Count(&proofCount).Error)
	require.EqualValues(t, 1, sampleCount)
	require.EqualValues(t, 1, proofCount)
	_, found, err := lookup(f.claims.Subject, f.policy.CollectionID, recordID, eventID, "temperature", f.stamp+1)
	require.NoError(t, err)
	require.False(t, found, "a Sample alone must not prove the Record projection")
	_, err = f.cluster.acceptStorageRecordProjection(f.ctx, f.claims, projection)
	require.NoError(t, err)
	receipt, found, err := lookup(f.claims.Subject, f.policy.CollectionID, recordID, eventID, "temperature", f.stamp+1)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, f.claims.Subject+"/"+eventID, receipt.EventID)
	require.Equal(t, f.target, receipt.TargetCollectionID)
	for _, tc := range []struct {
		node, collection, record, event, field string
		stamp                                  int64
	}{
		{"other-edge", f.policy.CollectionID, recordID, eventID, "temperature", f.stamp + 1},
		{f.claims.Subject, "other-collection", recordID, eventID, "temperature", f.stamp + 1},
		{f.claims.Subject, f.policy.CollectionID, "other-record", eventID, "temperature", f.stamp + 1},
		{f.claims.Subject, f.policy.CollectionID, recordID, "other-event", "temperature", f.stamp + 1},
		{f.claims.Subject, f.policy.CollectionID, recordID, eventID, "pressure", f.stamp + 1},
		{f.claims.Subject, f.policy.CollectionID, recordID, eventID, "temperature", f.stamp + 2},
	} {
		_, found, err := lookup(tc.node, tc.collection, tc.record, tc.event, tc.field, tc.stamp)
		require.NoError(t, err)
		require.False(t, found)
	}
	projectionProof := repo.FleetProjectedRecordProofID(f.claims.Subject, eventID, f.target, recordID)
	require.NoError(t, f.store.UnsDB().Table("uns_collection_storage_receipt").Where("event_id=?", projectionProof).Update("payload_hash", strings.Repeat("b", 64)).Error)
	_, found, err = lookup(f.claims.Subject, f.policy.CollectionID, recordID, eventID, "temperature", f.stamp+1)
	require.NoError(t, err)
	require.False(t, found, "mismatched Record and Sample payloads must not prove a rollout")
	require.NoError(t, f.store.UnsDB().Table("uns_collection_storage_receipt").Where("event_id=?", projectionProof).Update("payload_hash", projection.LegacyHash).Error)
	require.NoError(t, f.store.UnsDB().Table("uns_collection_storage_receipt").Where("event_id=?", projectionProof).Update("committed_at", started-1).Error)
	_, found, err = lookup(f.claims.Subject, f.policy.CollectionID, recordID, eventID, "temperature", f.stamp+1)
	require.NoError(t, err)
	require.False(t, found, "a Record projection older than the rollout must not prove success")
	require.NoError(t, f.store.UnsDB().Table("uns_collection_storage_receipt").Where("event_id=?", projectionProof).Update("committed_at", time.Now().UnixMilli()).Error)
	require.NoError(t, f.cluster.commitStorageSampleAppend(f.ctx, f.claims, &batch))
	batch.BatchID = "rollout-replay"
	require.NoError(t, f.cluster.commitStorageSampleAppend(f.ctx, f.claims, &batch))
	require.NoError(t, f.store.UnsDB().Table("uns_collection_storage_receipt").Where("event_id=?", repo.FleetBatchSampleReceiptID(f.claims.Subject, eventID)).Count(&proofCount).Error)
	require.EqualValues(t, 1, proofCount)
	row.LegacyHash = strings.Repeat("a", 64)
	changed := storageJSON([]storageSampleAppendRow{row})
	conflict := storageSampleAppendBatch{BatchID: "rollout-conflict", SourceCollectionID: f.policy.CollectionID, Hash: storageSampleAppendHash(changed), Samples: changed}
	require.NoError(t, f.cluster.commitStorageSampleAppend(f.ctx, f.claims, &conflict))
	var stored storageSampleAppendReceipt
	require.NoError(t, sampleAppendReceipt(f.store.UnsDB(), f.claims, conflict.BatchID).Take(&stored).Error)
	require.JSONEq(t, `[{"index":0,"code":"CONFLICT"}]`, string(stored.Failures))
}

func TestFleetRolloutRejectedRecordDoesNotProduceProjectionProof(t *testing.T) {
	f := newFleetMemberFixture(t, unsmeta.Document{})
	const eventID, recordID = "rejected-rollout", "rejected-point"
	delivery := f.delivery(eventID, "create", recordID, 1, map[string]any{"_id": "reserved"}, map[string]any{"value": 1})
	row, projection, err := splitStoredRecordProjection(delivery)
	require.NoError(t, err)
	body := storageJSON([]storageSampleAppendRow{row})
	batch := storageSampleAppendBatch{BatchID: "rejected-projection", SourceCollectionID: f.policy.CollectionID, Hash: storageSampleAppendHash(body), Samples: body}
	require.NoError(t, f.cluster.commitStorageSampleAppend(f.ctx, f.claims, &batch))
	result, err := f.cluster.acceptStorageRecordProjection(f.ctx, f.claims, projection)
	require.NoError(t, err)
	var response storageMemberResponse
	require.NoError(t, json.Unmarshal(storageJSON(result), &response))
	projected := projection.Record
	projected.EventID = projectedStorageRecordID(projected.EventID)
	members, err := response.members([]repo.CollectionStorageDelivery{projected})
	require.NoError(t, err)
	require.NotEqual(t, "committed", members[projected.EventID].Status)
	var proofCount int64
	require.NoError(t, f.store.UnsDB().Table("uns_collection_storage_receipt").Where("event_id=?", repo.FleetProjectedRecordProofID(f.claims.Subject, eventID, f.target, recordID)).Count(&proofCount).Error)
	require.Zero(t, proofCount)
	_, found, err := repo.FindFleetRolloutSample(f.ctx, f.claims.Subject, f.policy.CollectionID, recordID, eventID, "value", f.stamp+1, f.stamp-time.Minute.Milliseconds())
	require.NoError(t, err)
	require.False(t, found)
}

func TestFleetBatchSampleProofsExcludeRejectedMembers(t *testing.T) {
	f := newFleetMemberFixture(t, unsmeta.Document{})
	rows := []storageSampleAppendRow{
		{RecordID: "a", Time: f.stamp, Sample: json.RawMessage(`{"value":1}`), LegacyEventID: "event-a", LegacyHash: strings.Repeat("a", 64)},
		{RecordID: "b", Time: f.stamp + 1, Sample: json.RawMessage(`null`), LegacyEventID: "event-b", LegacyHash: strings.Repeat("b", 64)},
		{RecordID: "c", Time: f.stamp + 2, Sample: json.RawMessage(`{"value":3}`), LegacyEventID: "event-c", LegacyHash: strings.Repeat("c", 64)},
	}
	body := storageJSON(rows)
	batch := storageSampleAppendBatch{BatchID: "mixed-legacy-members", SourceCollectionID: f.policy.CollectionID, Hash: storageSampleAppendHash(body), Samples: body}
	require.NoError(t, f.cluster.commitStorageSampleAppend(f.ctx, f.claims, &batch))
	var receipt storageSampleAppendReceipt
	require.NoError(t, sampleAppendReceipt(f.store.UnsDB(), f.claims, batch.BatchID).Take(&receipt).Error)
	require.JSONEq(t, `[{"index":1,"code":"INVALID_REQUEST"}]`, string(receipt.Failures))
	for _, tc := range []struct {
		event string
		want  int64
	}{{"event-a", 1}, {"event-b", 0}, {"event-c", 1}} {
		var count int64
		require.NoError(t, f.store.UnsDB().Table("uns_collection_storage_receipt").Where("event_id=?", repo.FleetBatchSampleReceiptID(f.claims.Subject, tc.event)).Count(&count).Error)
		require.Equal(t, tc.want, count, tc.event)
	}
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
	socket := new(fleetlink.DataServer)
	defer socket.Close()
	defer edge.data.close()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/node/v1/fleet/execution/tokens/exchange" {
			_ = json.NewEncoder(w).Encode(map[string]any{"code": http.StatusOK, "data": map[string]any{"token": "fixture", "expiresAt": time.Now().Add(time.Hour).UnixMilli()}})
			return
		}
		if r.URL.Path == fleetlink.DataPath {
			socket.Upgrade(w, r, node, dataLimits, func(ctx context.Context, scope, token string, body []byte) fleetlink.Result {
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

func TestCollectorBackfillBatchWritesCenterAndReplays(t *testing.T) {
	f := newFleetMemberFixture(t, unsmeta.Document{})
	db, ctx := f.store.UnsDB(), f.ctx
	doc := unsmeta.Document{Name: "Local source", RecordSchema: &unsmeta.Schema{Type: "object"}, SampleSchema: &unsmeta.Schema{Type: "object"}}
	_, err := unsmeta.New().Save(ctx, f.policy.CollectionID, "collection", 0, doc)
	require.NoError(t, err)
	_, err = unsmeta.New().SaveRecord(ctx, f.policy.CollectionID, "sensor", 0, map[string]any{})
	require.NoError(t, err)
	result := f.commit(t, []repo.CollectionStorageDelivery{f.delivery("source-parent", "create", "sensor", 0, map[string]any{}, nil)})
	require.Equal(t, "committed", result[0]["status"])
	const count = 128
	base := time.UnixMilli(f.stamp).UTC()
	samples := make([]repo.UnsSample, count)
	for i := range samples {
		at := base.Add(time.Duration(i) * time.Millisecond)
		samples[i] = repo.UnsSample{CollectionID: f.policy.CollectionID, RecordID: "sensor", Time: at, ReceivedAt: at, Data: []byte(fmt.Sprintf(`{"value":%d}`, i))}
	}
	err = repo.NewUnsMetaRepo(db).SampleWriteTransaction(ctx, func(tx *gorm.DB) error {
		if err := tx.Exec(`SELECT set_config('public.collection_storage_write',?,true)`, f.policy.CollectionID).Error; err != nil {
			return err
		}
		if err := repo.PrepareUnsSampleWrites(tx, base); err != nil {
			return err
		}
		_, err := repo.InsertCollectorSamplesWithBackfill(tx, f.policy, samples)
		return err
	})
	require.NoError(t, err)
	binding, err := repo.NextCollectionSampleBackfillBinding(ctx)
	require.NoError(t, err)
	require.True(t, binding.HasBatches)
	staged, err := unsmeta.StageCollectionStorageBackfillBatchWindow(ctx, binding.ID, count, 8*1024*1024)
	require.NoError(t, err)
	require.Equal(t, count, staged)
	windows, err := repo.ClaimCollectionStorageAppendWindows(ctx, "real-center-test", 1, time.Minute.Milliseconds(), f.policy.CenterID)
	require.NoError(t, err)
	require.Len(t, windows, 1)
	page, err := repo.NextCollectionStorageWindowPage(ctx, windows[0])
	require.NoError(t, err)
	wire, err := json.Marshal(json.RawMessage(page.Payload))
	require.NoError(t, err)
	batch := storageSampleAppendBatch{BatchID: page.BatchID, SourceCollectionID: f.policy.CollectionID, Samples: wire, Hash: storageSampleAppendHash(wire)}
	for range 2 {
		admission, err := f.cluster.AcceptCollectionStorage(ctx, f.claims, FleetStorageTargetRequest{Action: storageSampleAppendAction, AppendBatch: &batch}, nil)
		require.NoError(t, err)
		require.Equal(t, storageSampleAppendAdmission{Accepted: true}, admission)
	}
	var ack storageSampleAppendAck
	require.Eventually(t, func() bool {
		response, err := f.cluster.AcceptCollectionStorage(ctx, f.claims, FleetStorageTargetRequest{Action: storageSampleAppendAckAction, BatchIDs: []string{batch.BatchID}}, nil)
		if err != nil {
			return false
		}
		acks := response.(storageSampleAppendAcks).Acks
		if len(acks) != 1 {
			return false
		}
		ack = acks[0]
		return true
	}, 10*time.Second, 10*time.Millisecond)
	require.True(t, ack.matches(batch, count))
	require.Empty(t, ack.Failures)
	var matched, targetCount int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM public.uns_sample source JOIN public.uns_sample target
		ON target.collection_id=? AND target.record_id=source.record_id AND target.time=source.time AND target.data=source.data
		WHERE source.collection_id=?`, f.target, f.policy.CollectionID).Scan(&matched).Error)
	require.NoError(t, db.Raw(`SELECT count(*) FROM public.uns_sample WHERE collection_id=?`, f.target).Scan(&targetCount).Error)
	require.EqualValues(t, count, matched)
	require.EqualValues(t, count, targetCount)
	ackJSON, err := json.Marshal(ack)
	require.NoError(t, err)
	require.NoError(t, repo.AcknowledgeCollectionStorageWindowPage(ctx, windows[0], page, false, true, ackJSON))
	var status string
	require.NoError(t, db.Raw(`SELECT status FROM public.uns_collection_storage_window WHERE id=?`, windows[0].ID).Scan(&status).Error)
	require.Equal(t, "done", status)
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
	f := newFleetMemberFixture(t, unsmeta.Document{})
	var upgrades, appends, lookups, posts atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != fleetlink.DataPath || r.Header.Get("Authorization") != "Bearer fixture" {
			posts.Add(1)
			http.Error(w, "no fallback", http.StatusForbidden)
			return
		}
		upgrades.Add(1)
		socket := new(fleetlink.DataServer)
		socket.Upgrade(w, r, f.claims.Subject, dataLimits, func(ctx context.Context, scope, token string, body []byte) fleetlink.Result {
			var wire struct {
				ResourceID string
				Payload    FleetStorageTargetRequest
			}
			if json.Unmarshal(body, &wire) != nil || wire.ResourceID != f.target || token != "fixture" || scope != f.claims.Scope {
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
			ctx = context.WithValue(ctx, dataBindingKey{}, dataBinding{node: f.claims.Subject})
			got, err := f.cluster.AcceptCollectionStorage(ctx, f.claims, wire.Payload, nil)
			if err != nil {
				t.Errorf("receiver: %v", err)
				return response(500, nil)
			}
			if wire.Payload.Action == storageSampleAppendAction {
				socket.Close() // drop the committed ACK
			}
			return response(200, got)
		})
	}))
	defer srv.Close()
	edge := &Service{}
	defer edge.data.close()
	conn := configureSampleTestPeer(t, edge, srv, f.policy.CenterID, f.claims.Subject, f.target)
	edge.cfg.DataTransport = fleetlink.WSS
	data := storageJSON([]storageSampleAppendRow{{RecordID: "sensor", Time: f.stamp, Sample: json.RawMessage(`{"value":2}`)}})
	send := func(id string) (storageSampleAppendAck, error) {
		return edge.sendStorageSampleAppendBody(t.Context(), conn, f.target, f.policy.CollectionID, id, data, 1)
	}
	ack, err := send("lost")
	require.NoError(t, err)
	require.Equal(t, "lost", ack.BatchID)
	require.Equal(t, storageSampleAppendHash(data), ack.Hash)
	require.EqualValues(t, 2, upgrades.Load())
	require.EqualValues(t, 1, appends.Load())
	require.EqualValues(t, 1, lookups.Load())
	var count int64
	require.NoError(t, f.store.UnsDB().Model(&repo.UnsSample{}).Where("collection_id=?", f.target).Count(&count).Error)
	require.EqualValues(t, 1, count)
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
	socket := new(fleetlink.DataServer)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrades.Add(1)
		socket.Upgrade(w, r, "edge", dataLimits, func(context.Context, string, string, []byte) fleetlink.Result {
			return fleetlink.Result{Status: 200, Body: []byte(`{"code":200,"data":true}`)}
		})
	}))
	defer srv.Close()
	defer socket.Close()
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
