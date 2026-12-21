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
	"sync/atomic"
	"testing"
	"time"

	"backend/internal/contextx"
	"backend/internal/domain/unsmeta"
	"backend/internal/domain/unsv2"
	"backend/internal/infra/outbox"
	"backend/internal/repo"
	"backend/internal/runtimeenv"

	"github.com/stretchr/testify/require"
)

func parseStorageMembers(batch []repo.CollectionStorageDelivery, raw []byte) (map[string]storageMemberReceipt, error) {
	var response storageMemberResponse
	if json.Unmarshal(raw, &response) != nil {
		return nil, errStorageBatchReceipt
	}
	return response.members(batch)
}

func TestStorageBatchHonorsSerializedByteAndCountLimits(t *testing.T) {
	makeEvents := func(count, valueBytes int) []repo.OutboxEvent {
		events := make([]repo.OutboxEvent, count)
		value, err := json.Marshal(map[string]string{"value": strings.Repeat("<", valueBytes)})
		require.NoError(t, err)
		require.LessOrEqual(t, len(value), repo.MaxCollectionStorageValueBytes)
		for i := range events {
			id := fmt.Sprintf("event-%d", i)
			delivery := repo.CollectionStorageDelivery{
				EventID: id, Kind: "upsert", Value: value,
				Policy: repo.CollectionStoragePolicy{CenterID: "center", TargetCollectionID: "target"},
			}
			events[i] = repo.OutboxEvent{EventID: id, Payload: storageJSON(delivery)}
		}
		return events
	}
	t.Setenv("FLEET_STORAGE_SAMPLE_BATCH_SIZE", "")
	require.Equal(t, 10240, loadStorageBatchLimits().Sample)
	t.Setenv("FLEET_STORAGE_SAMPLE_BATCH_SIZE", "8192")
	require.Equal(t, 8192, loadStorageBatchLimits().Sample)
	t.Setenv("FLEET_STORAGE_SAMPLE_BATCH_SIZE", "16384")
	require.Equal(t, 16384, loadStorageBatchLimits().Sample)
	t.Setenv("FLEET_STORAGE_SAMPLE_BATCH_SIZE", "16385")
	t.Setenv("FLEET_STORAGE_STREAM_BATCH_SIZE", "10240")
	require.Equal(t, defaultStorageBatchLimits.Sample, loadStorageBatchLimits().Sample)
	require.Equal(t, defaultStorageBatchLimits.Stream, loadStorageBatchLimits().Stream)

	events := makeEvents(17, 1)
	require.Len(t, nextStorageBatch(events, "center", legacyStorageBatchLimits), 16)
	require.Len(t, nextStorageBatch(events[16:], "center", legacyStorageBatchLimits), 1)
	require.Len(t, nextStorageBatch(makeEvents(513, 1), "center", defaultStorageBatchLimits), 512)

	// Previously deferred events rejoin the next eligible batch.
	for i := range events {
		events[i].LastError = repo.CollectionStorageWaitingForPriorDelivery
	}
	head := nextStorageBatch(events, "center", legacyStorageBatchLimits)
	require.Len(t, head, 16)
	for i, delivery := range head {
		require.Equal(t, events[i].EventID, delivery.EventID)
	}

	// An unconfirmed head gets an isolated retry.
	events[0].LastError = storageCommitUnconfirmed
	retry := nextStorageBatch(events, "center", legacyStorageBatchLimits)
	require.Len(t, retry, 1)
	require.Equal(t, events[0].EventID, retry[0].EventID)
	require.Len(t, nextStorageBatch(events[len(retry):], "center", legacyStorageBatchLimits), 16)

	// Each < expands to six serialized bytes. Four individual legal events
	// exceed the batch budget even though their unescaped content fits.
	events = makeEvents(4, 40000)
	batch := nextStorageBatch(events, "center", legacyStorageBatchLimits)
	require.Len(t, batch, 3)
	require.Equal(t, "event-2", batch[2].EventID)
	body := storageJSON(map[string]any{
		"resourceId": "target", "payload": map[string]any{"action": "commitBatch", "deliveries": batch},
	})
	require.LessOrEqual(t, len(body), maxStorageRequestBytes)
	require.Len(t, nextStorageBatch(events[3:], "center", legacyStorageBatchLimits), 1)
	require.Empty(t, nextStorageBatch(events, "other-center", legacyStorageBatchLimits))
	large := makeEvents(40, 40000)
	largeBatch := nextStorageBatch(large, "center", defaultStorageBatchLimits)
	require.Greater(t, len(largeBatch), 16)
	require.Less(t, len(largeBatch), len(large))
	body = storageJSON(map[string]any{"resourceId": "target", "payload": storageTargetPayload("commitBatch", largeBatch)})
	require.Greater(t, len(body), legacyStorageRequestBytes)
	require.LessOrEqual(t, len(body), maxStorageRequestBytes)
}

func TestFleetSamplePagesRespectNegotiatedLimits(t *testing.T) {
	policy := repo.CollectionStoragePolicy{CenterID: "c", CollectionID: "source", TargetCollectionID: "target"}
	events := samplePipelineEvents(35, 3, 0, policy)
	record := repo.CollectionStorageDelivery{EventID: "record", Kind: "upsert", Policy: policy, Value: storageJSON(unsmeta.IngestValue{RecordID: "point", Record: map[string]any{}})}
	events = append(events[:12], append([]repo.OutboxEvent{{EventID: record.EventID, Payload: storageJSON(record)}}, events[12:]...)...)
	for _, maxBytes := range []int{legacyStorageRequestBytes, 1800} {
		limits := legacyStorageBatchLimits
		limits.MaxRequestBytes = maxBytes
		results := map[string]error{}
		pages, records := splitStorageAppendOutbox(events, policy, limits, results)
		require.Empty(t, results)
		require.Len(t, records, 1)
		require.Empty(t, buildStorageBatch(events, "c", limits, true))
		var count int
		for _, page := range pages {
			require.LessOrEqual(t, len(page.events), limits.Sample)
			wire := storageJSON(map[string]any{"resourceId": policy.TargetCollectionID, "payload": map[string]any{"action": storageSampleAppendAction, "appendBatch": storageSampleAppendBatch{BatchID: strings.Repeat("0", 64), Hash: storageSampleAppendHash(page.samples), SourceCollectionID: policy.CollectionID, Samples: page.samples}}})
			require.LessOrEqual(t, len(wire), maxBytes)
			count += len(page.events)
		}
		require.Equal(t, 35, count)
		if maxBytes == legacyStorageRequestBytes {
			require.Len(t, pages, 3)
		} else {
			require.Greater(t, len(pages), 3)
		}
	}
}

func TestStorageTransportNegotiatesLargeBatches(t *testing.T) {
	store, center := newTestCluster(t)
	center.cfg.CollaborationEnabled = true
	center.cfg.IdentityDir = t.TempDir()
	require.NoError(t, os.Chmod(center.cfg.IdentityDir, 0700))
	identity, err := center.fleetIdentity()
	require.NoError(t, err)
	ctx := context.Background()
	schema := &unsmeta.Schema{Type: "object", Properties: map[string]unsmeta.Schema{"value": {Type: "string"}}}
	reply, err := unsmeta.New().CreateCollection(ctx, "", unsmeta.Document{Name: "Large transport fixture", RecordSchema: schema})
	require.NoError(t, err)
	target := reply["collection"].(repo.UnsMeta).ID
	nodeID, source := "edge-fixture", "source-fixture"
	require.NoError(t, store.UnsDB().Create(&repo.StorageInboundCollection{
		NodeID: nodeID, CollectionID: source, TargetCollectionID: target, SourceRevision: 1, TargetRevision: 1,
	}).Error)
	claims := FleetServiceClaims{Scope: "storage.target", Subject: nodeID, ResourceID: target}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var envelope struct {
			ResourceID string                    `json:"resourceId"`
			Payload    FleetStorageTargetRequest `json:"payload"`
		}
		if r.Header.Get("Authorization") != "Bearer fixture" ||
			json.NewDecoder(http.MaxBytesReader(w, r.Body, storageRequestBytes)).Decode(&envelope) != nil || envelope.ResourceID != target {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		result, err := center.AcceptCollectionStorage(r.Context(), claims, envelope.Payload, nil)
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "data": result})
	}))
	defer server.Close()
	conn := storageConnection{CenterID: identity.InstallationID, CenterURL: server.URL, NodeID: nodeID,
		CenterTLSFingerprint: digest(server.Certificate().RawSubjectPublicKeyInfo)}
	tokenKey := server.URL + "/" + nodeID + "/storage.target/" + target + "//0"
	edge := &Service{fleetTokens: map[string]cachedFleetToken{
		tokenKey: {Token: "fixture", ExpiresAt: time.Now().Add(time.Hour).UnixMilli()},
	}}
	policy := repo.CollectionStoragePolicy{Mode: "both", CollectionID: source, TargetCollectionID: target, Revision: 1, CenterID: conn.CenterID}
	var events []repo.OutboxEvent
	for index := range 48 {
		id := fmt.Sprintf("large-fleet-%d", index)
		event := repo.CollectionStorageDelivery{EventID: id, Policy: policy, Kind: "upsert",
			Value: storageJSON(unsmeta.IngestValue{RecordID: id, Record: map[string]any{"value": strings.Repeat("a", 40*1024)}})}
		events = append(events, repo.OutboxEvent{EventID: id, Payload: storageJSON(event)})
	}
	initial := nextStorageBatch(events, conn.CenterID, edge.storageSendLimits(conn))
	require.Len(t, initial, 16)
	result, err := edge.submitCollectionStorageBatch(ctx, conn, initial)
	require.NoError(t, err)
	require.Len(t, result, len(initial))
	large := nextStorageBatch(events[len(initial):], conn.CenterID, edge.storageSendLimits(conn))
	require.Len(t, large, 32)
	require.Greater(t, len(storageJSON(large)), 1<<20)
	result, err = edge.submitCollectionStorageBatch(ctx, conn, large)
	require.NoError(t, err)
	for _, event := range large {
		require.True(t, result[event.EventID])
	}
	var count int64
	require.NoError(t, store.UnsDB().Model(&repo.UnsRecord{}).Where("collection_id=?", target).Count(&count).Error)
	require.EqualValues(t, 48, count)
}

func TestStorageDefinitionProjectsEdgeFoldersOntoCenter(t *testing.T) {
	store, center := newTestCluster(t)
	ctx := context.Background()
	node := "fn_folder_fixture"
	require.NoError(t, store.CommonDB().Exec("INSERT INTO fleet_node(fleet_node_id,name) VALUES (?, ?)", node, "Folder fixture").Error)
	require.NoError(t, store.CommonDB().Create(&repo.FleetCollaborationNode{NodeID: node, InstallationID: "edge-folder-fixture", RegistrationStatus: "registered"}).Error)
	claims := FleetServiceClaims{Subject: node, Scope: "storage.definition", ResourceID: "node"}
	doc := unsmeta.Document{Name: "Temperature", RecordSchema: &unsmeta.Schema{Type: "object"}}
	local := unsmeta.New()
	_, err := local.Save(ctx, "", "collection", 0, doc)
	require.NoError(t, err)
	for _, source := range []string{"source-a", "source-b"} {
		doc.ParentID = "folder-" + source
		def := FleetStorageDefinition{CollectionID: source, Revision: 1, Document: doc}
		_, err := center.AcceptStorageDefinition(ctx, claims, def)
		require.NoError(t, err)
		_, err = center.AcceptStorageDefinition(ctx, claims, def)
		require.NoError(t, err)
		row, err := repo.NewUnsMetaRepo(ctx).Get(ctx, storageMetadataID(node, source), false, "collection")
		require.NoError(t, err)
		var got unsmeta.Document
		require.NoError(t, json.Unmarshal(row.Data, &got))
		require.Equal(t, node, row.OriginNodeID)
		require.Empty(t, got.ParentID)
		require.Equal(t, doc.Name, got.Name)
		require.EqualValues(t, 1, row.Revision)
		def.Document.ParentID = "different-folder"
		_, err = center.AcceptStorageDefinition(ctx, claims, def)
		require.ErrorIs(t, err, repo.ErrConflict)
	}
	doc.ParentID = ""
	_, err = local.Save(ctx, "", "collection", 0, doc)
	require.ErrorIs(t, err, repo.ErrDuplicate)
}

func TestImportedCollectionDefinitionPrecedesRecordDelivery(t *testing.T) {
	_, edge := newTestCluster(t)
	const center, node, source = "import-center", "import-node", "import-collection"
	target := storageMetadataID(node, source)
	var receiptTarget atomic.Value
	receiptTarget.Store("different-target")
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var cmd struct{ Payload FleetStorageDefinition }
		require.NoError(t, json.NewDecoder(r.Body).Decode(&cmd))
		require.Equal(t, source, cmd.Payload.CollectionID)
		calls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "data": repo.StorageCollectionMapping{
			CollectionID: source, TargetCollectionID: receiptTarget.Load().(string), SourceRevision: 1, TargetRevision: 1,
		}})
	}))
	defer server.Close()
	edge.cfg.IdentityDir = t.TempDir()
	require.NoError(t, writeFleetState(edge.cfg.IdentityDir, "connection.json", storageConnection{CenterID: center, NodeID: node, CenterURL: server.URL, CenterTLSFingerprint: digest(server.Certificate().RawSubjectPublicKeyInfo)}))
	edge.fleetTokens = map[string]cachedFleetToken{server.URL + "/" + node + "/storage.definition/node//0": {Token: "fixture", ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}}
	actual, err := edge.InitialCollectionStorageTarget(center, source)
	require.NoError(t, err)
	require.Equal(t, target, actual)
	_, err = edge.InitialCollectionStorageTarget("different-center", source)
	require.ErrorIs(t, err, repo.ErrStorageDefinitionPending)
	policy := repo.CollectionStoragePolicy{CollectionID: source, TargetCollectionID: target, CenterID: center, Mode: "both"}
	definition := repo.CollectionStorageDelivery{EventID: "initial-definition", Policy: policy, Kind: "definition", Value: storageJSON(FleetStorageDefinition{CollectionID: source, Revision: 1})}
	record := repo.CollectionStorageDelivery{EventID: "initial-row", Policy: policy, Kind: "create"}
	events := []repo.OutboxEvent{
		{EventID: definition.EventID, AggregateType: repo.CollectionStorageDefinitionAggregate, AggregateID: "target", Payload: storageJSON(definition)},
		{EventID: record.EventID, AggregateType: "collection", AggregateID: "target", Payload: storageJSON(record)},
	}
	ctx := context.Background()
	failed := edge.DeliverCollectionStorageBatch(ctx, events)
	require.ErrorIs(t, failed[definition.EventID], ErrInvalid)
	require.ErrorIs(t, failed[record.EventID], outbox.ErrYieldStorageBatch)
	receiptTarget.Store(target)
	confirmed := edge.DeliverCollectionStorageBatch(ctx, events)
	require.NoError(t, confirmed[definition.EventID])
	require.ErrorIs(t, confirmed[record.EventID], outbox.ErrYieldStorageBatch)
	require.EqualValues(t, 2, calls.Load())
}

func TestStorageLeaseDrainsConfirmedPagesInOrder(t *testing.T) {
	_, edge := newTestCluster(t)
	const node, center, source = "page-edge", "page-center", "page-source"
	target := storageMetadataID(node, source)
	edge.storageLimits = legacyStorageBatchLimits
	var pages [][]string
	bad := ""
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var envelope struct{ Payload FleetStorageTargetRequest }
		require.NoError(t, json.NewDecoder(r.Body).Decode(&envelope))
		result := map[string]any{"limits": legacyStorageBatchLimits, "supportedReceiptMode": storageMemberMode}
		if envelope.Payload.Action == "commitBatch" {
			var page []string
			var receipts []map[string]any
			for _, d := range envelope.Payload.Deliveries {
				page = append(page, d.EventID)
				m := map[string]any{"eventId": d.EventID, "status": "committed", "committed": true}
				if d.EventID == bad {
					m["status"], m["committed"], m["errorCode"], m["blockingScope"] = "rejected", false, "SCHEMA_MISMATCH", "record"
				}
				receipts = append(receipts, m)
			}
			pages = append(pages, page)
			result["receiptMode"], result["receipts"] = storageMemberMode, receipts
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "data": result})
	}))
	defer server.Close()
	conn := storageConnection{CenterID: center, CenterURL: server.URL, NodeID: node, CenterTLSFingerprint: digest(server.Certificate().RawSubjectPublicKeyInfo)}
	edge.cfg.IdentityDir = t.TempDir()
	require.NoError(t, writeFleetState(edge.cfg.IdentityDir, "connection.json", conn))
	edge.fleetTokens = map[string]cachedFleetToken{server.URL + "/" + node + "/storage.target/" + target + "//0": {Token: "fixture", ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}}
	policy := repo.CollectionStoragePolicy{Mode: "both", CollectionID: source, TargetCollectionID: target, Revision: 1, CenterID: center}
	var events []repo.OutboxEvent
	for i := range 33 {
		id := fmt.Sprintf("event-%d", i)
		d := repo.CollectionStorageDelivery{EventID: id, Policy: policy, Kind: "upsert", Value: storageJSON(unsmeta.IngestValue{RecordID: id, Time: int64(i + 1), Record: map[string]any{"value": i}})}
		events = append(events, repo.OutboxEvent{EventID: id, AggregateID: "group", Payload: storageJSON(d)})
	}
	ctx := context.Background()
	result := edge.DeliverCollectionStorageBatch(ctx, events)
	for _, event := range events {
		require.NoError(t, result[event.EventID])
	}
	require.Len(t, pages, 3)
	require.Equal(t, []string{"event-32"}, pages[2])
	pages, bad = nil, "event-16"
	result = edge.DeliverCollectionStorageBatch(ctx, events)
	require.Len(t, pages, 2)
	require.Error(t, result[bad])
	require.NoError(t, result["event-31"])
	require.ErrorIs(t, result["event-32"], outbox.ErrYieldStorageBatch)
}

func samplePipelineEvents(count, parents int, baseMillis int64, policy repo.CollectionStoragePolicy) []repo.OutboxEvent {
	events := make([]repo.OutboxEvent, count)
	until := time.Now().Add(2 * time.Minute).UnixMilli()
	for i := range events {
		id := fmt.Sprintf("pipeline-%d", i)
		d := repo.CollectionStorageDelivery{EventID: id, Kind: "sample", Policy: policy,
			Value: storageJSON(unsmeta.IngestValue{RecordID: fmt.Sprintf("parent-%d", i%parents), Time: baseMillis + int64(i+1), Sample: map[string]any{"value": i}})}
		events[i] = repo.OutboxEvent{ID: int64(i + 1), EventID: id, EventType: repo.CollectionStorageEvent, AggregateType: "collection", AggregateID: "pipeline", Payload: storageJSON(d), HeadLeaseID: 1, LockedBy: "ch/0355a614-af74-4c7c-b478-4f8933e23dd0/1/" + fmt.Sprint(count), LockedUntilTime: until}
	}
	return events
}

func TestStorageRecordPageRechecksLimitsAfterBlockedFiltering(t *testing.T) {
	store, node := newTestCluster(t)
	limits := defaultStorageBatchLimits
	const count = 600
	node.storageLimits = limits
	policy := repo.CollectionStoragePolicy{CenterID: "center", CollectionID: "source", TargetCollectionID: "target", Mode: "center", Revision: 1}
	parked := repo.CollectionStorageDelivery{EventID: "parked-parent", Kind: "upsert", Policy: policy, Value: storageJSON(unsmeta.IngestValue{RecordID: "blocked", Record: map[string]any{}})}
	require.NoError(t, store.UnsDB().Table("uns_collection_storage_outbox").Create(map[string]any{"event_id": parked.EventID, "event_type": repo.CollectionStorageEvent, "aggregate_type": "collection", "aggregate_id": "source", "payload": string(storageJSON(parked)), "status": "rejected", "blocking_scope": "record"}).Error)
	var batch []repo.CollectionStorageDelivery
	batch = append(batch, repo.CollectionStorageDelivery{EventID: "blocked-member", Kind: "upsert", Policy: policy, Value: storageJSON(unsmeta.IngestValue{RecordID: "blocked", Record: map[string]any{"value": 0}, Time: 1})})
	for i := 0; i < count; i++ {
		batch = append(batch, repo.CollectionStorageDelivery{EventID: fmt.Sprintf("safe-%d", i), Kind: "upsert", Policy: policy, Value: storageJSON(unsmeta.IngestValue{RecordID: "safe", Record: map[string]any{"value": i}, Time: int64(i + 1)})})
	}
	events := make([]repo.OutboxEvent, len(batch))
	results := make(map[string]error, len(batch))
	for i, d := range batch {
		events[i] = repo.OutboxEvent{EventID: d.EventID, EventType: repo.CollectionStorageEvent, AggregateType: "collection", AggregateID: "source", Payload: storageJSON(d), Status: "pending"}
		results[d.EventID] = outbox.ErrYieldStorageBatch
	}
	require.NoError(t, store.UnsDB().Table("uns_collection_storage_outbox").Create(&events).Error)
	var received []string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var envelope struct{ Payload FleetStorageTargetRequest }
		if err := json.NewDecoder(r.Body).Decode(&envelope); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		var receipts []map[string]any
		for _, d := range envelope.Payload.Deliveries {
			received = append(received, d.EventID)
			receipts = append(receipts, map[string]any{"eventId": d.EventID, "committed": true, "status": "committed"})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "data": map[string]any{"receiptMode": storageMemberMode, "receipts": receipts, "limits": limits}})
	}))
	defer server.Close()
	conn := storageConnection{CenterID: "center", CenterURL: server.URL, NodeID: "edge", CenterTLSFingerprint: digest(server.Certificate().RawSubjectPublicKeyInfo)}
	node.cfg.TLSCAFile = filepath.Join(t.TempDir(), "peer-ca.pem")
	require.NoError(t, os.WriteFile(node.cfg.TLSCAFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600))
	node.fleetTokens = map[string]cachedFleetToken{server.URL + "/edge/storage.target/target//0": {Token: "fixture", ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}}
	node.rememberStoragePeerLimits(conn, storagePeerCapabilities{Limits: limits, SupportedReceiptMode: storageMemberMode})
	node.deliverStorageMembers(context.Background(), conn, events, batch, true, results)
	require.Len(t, received, limits.Record)
	var blocked repo.CollectionMemberFailure
	require.ErrorAs(t, results["blocked-member"], &blocked)
	require.Equal(t, "blocked", blocked.Status)
	for i, d := range batch[1:] {
		if i < limits.Record {
			require.NoError(t, results[d.EventID])
		} else {
			require.ErrorIs(t, results[d.EventID], outbox.ErrYieldStorageBatch, "unsent member stays pending for a later lease")
		}
	}
}

func TestStorageRecordBatchSharesCommitAndReplays(t *testing.T) {
	store, node := newTestCluster(t)
	node.cfg.CollaborationEnabled = true
	node.cfg.IdentityDir = t.TempDir()
	require.NoError(t, os.Chmod(node.cfg.IdentityDir, 0700))
	identity, err := node.fleetIdentity()
	require.NoError(t, err)
	ctx := context.Background()
	pair, err := unsmeta.New().CreateCollection(ctx, "", unsmeta.Document{Name: "Record batch",
		RecordSchema: &unsmeta.Schema{Type: "object"}})
	require.NoError(t, err)
	target := pair["collection"].(repo.UnsMeta).ID
	origin := repo.StorageInboundCollection{NodeID: "record-edge", CollectionID: "record-source", TargetCollectionID: target}
	require.NoError(t, store.UnsDB().Create(&origin).Error)
	require.NoError(t, store.UnsDB().Model(&repo.UnsMeta{}).Where("id=?", target).Update("origin_node_id", origin.NodeID).Error)
	claims := FleetServiceClaims{Scope: "storage.target", Subject: origin.NodeID, ResourceID: target}
	policy := repo.CollectionStoragePolicy{CollectionID: origin.CollectionID, Mode: "both", Revision: 1, CenterID: identity.InstallationID, TargetCollectionID: target}
	deliveries := make([]repo.CollectionStorageDelivery, 40)
	for i := range deliveries {
		deliveries[i] = repo.CollectionStorageDelivery{EventID: fmt.Sprintf("record-%d", i), Policy: policy, Kind: "upsert",
			Value: storageJSON(unsmeta.IngestValue{RecordID: fmt.Sprintf("sensor-%d", i%4), Record: map[string]any{"value": i}})}
	}
	for attempt := 0; attempt < 2; attempt++ {
		reply, err := node.AcceptCollectionStorage(ctx, claims, FleetStorageTargetRequest{Action: "commitBatch", Deliveries: deliveries}, nil)
		require.NoError(t, err)
		for _, receipt := range reply.(map[string]any)["receipts"].([]map[string]any) {
			require.Equal(t, true, receipt["committed"])
		}
	}
	var transactions int64
	require.NoError(t, store.UnsDB().Raw("SELECT count(DISTINCT xmin::text) FROM uns_collection_storage_receipt").Scan(&transactions).Error)
	require.EqualValues(t, 1, transactions)
	var records []repo.UnsRecord
	require.NoError(t, store.UnsDB().Where("collection_id=?", target).Find(&records).Error)
	require.Len(t, records, 4)
	for _, row := range records {
		require.EqualValues(t, 10, row.Revision, "replay must not advance Record revisions")
	}
	deliveries[0].Value = storageJSON(unsmeta.IngestValue{RecordID: "sensor-0", Record: map[string]any{"value": 999}})
	reply, err := node.AcceptCollectionStorage(ctx, claims, FleetStorageTargetRequest{Action: "commitBatch", Deliveries: deliveries}, nil)
	require.NoError(t, err)
	require.Equal(t, "record-0", reply.(map[string]any)["failedEventId"])
	require.Equal(t, "CONFLICT", reply.(map[string]any)["errorCode"])
}

func TestStorageDeliveryRetainsFrozenCenterAndTarget(t *testing.T) {
	_, node := newTestCluster(t)
	node.cfg.IdentityDir = t.TempDir()
	newer := storageConnection{NodeID: "edge-b", CenterID: "new-center", CenterURL: "https://new.example.invalid"}
	original := storageConnection{NodeID: "edge-a", CenterID: "original-center", CenterURL: "https://original.example.invalid"}
	require.NoError(t, os.WriteFile(filepath.Join(node.cfg.IdentityDir, "connection.json"), storageJSON(newer), 0600))
	sourceID := "source-samples"
	targetID := storageMetadataID(original.NodeID, sourceID)
	_, err := node.deliveryConnection(original.CenterID, targetID, sourceID)
	require.Error(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(node.cfg.IdentityDir, "connection-archive-original.json"), storageJSON(original), 0600))
	restored, err := node.deliveryConnection(original.CenterID, targetID, sourceID)
	require.NoError(t, err)
	require.Equal(t, original, restored)
	_, err = node.deliveryConnection(original.CenterID, storageMetadataID(newer.NodeID, sourceID), sourceID)
	require.Error(t, err)
}

func TestStorageReadRequiresCurrentInboundMapping(t *testing.T) {
	store, node := newTestCluster(t)
	ctx := context.Background()
	schema := &unsmeta.Schema{Type: "object"}
	reply, err := unsmeta.New().CreateCollection(ctx, "", unsmeta.Document{
		Name: "Read fixture", RecordSchema: schema, SampleSchema: schema,
	})
	require.NoError(t, err)
	target := reply["collection"].(repo.UnsMeta).ID
	claims := FleetServiceClaims{Scope: "storage.target", Subject: "edge-fixture", ResourceID: target}
	db := store.UnsDB()
	require.NoError(t, db.Create(&repo.StorageInboundCollection{
		NodeID: claims.Subject, CollectionID: "local-samples", TargetCollectionID: target,
		SourceRevision: 1, TargetRevision: 1,
	}).Error)
	read := func(sourceID string, actor FleetServiceClaims) (any, error) {
		t.Helper()
		return node.AcceptCollectionStorage(ctx, actor, FleetStorageTargetRequest{
			Action: "read", SourceCollectionID: sourceID, Operation: "records",
			Body: json.RawMessage(`{"page":1,"size":10}`),
		}, unsv2.New(unsmeta.New(), nil))
	}
	value, err := read("local-samples", claims)
	require.NoError(t, err)
	require.EqualValues(t, 0, value.(map[string]any)["total"])

	otherNode := claims
	otherNode.Subject = "other-edge"
	_, err = read("local-samples", otherNode)
	require.ErrorIs(t, err, ErrUnauthorized)
	_, err = read("", claims)
	require.ErrorIs(t, err, ErrUnauthorized)

	// The old storage.target grant survives a mapping change. It cannot read
	// the target using an obsolete source Collection or no mapping at all.
	require.NoError(t, db.Model(&repo.StorageInboundCollection{}).
		Where("node_id=? AND collection_id=?", claims.Subject, "local-samples").
		Update("collection_id", "other-samples").Error)
	_, err = read("local-samples", claims)
	require.ErrorIs(t, err, ErrUnauthorized)
	_, err = read("other-samples", claims)
	require.NoError(t, err)
	require.NoError(t, db.Where("node_id=? AND collection_id=?", claims.Subject, "other-samples").
		Delete(&repo.StorageInboundCollection{}).Error)
	_, err = read("other-samples", claims)
	require.ErrorIs(t, err, ErrUnauthorized)
}

func TestEdgeUploadPolicyUsesTheNativeUNSContract(t *testing.T) {
	originalDeployment := runtimeenv.BuildDeployment
	runtimeenv.BuildDeployment = runtimeenv.Native
	t.Cleanup(func() {
		runtimeenv.BuildDeployment = originalDeployment
	})
	_, node := newTestCluster(t)
	service := unsv2.New(nil, nil)
	service.SetEdgeConfigHandler(node.EdgeConfig)
	ctx := contextx.WithSubject(context.Background(), contextx.Subject{
		UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{"uns.manage": {}},
	})
	get := []byte(`{"section":"uploadPolicy"}`)
	raw, err := service.Execute(ctx, "edgeConfigGet", get)
	require.NoError(t, err)
	require.EqualValues(t, 0, raw.(map[string]any)["revision"])
	defaults := raw.(map[string]any)["config"].(repo.StorageUploadConfig)
	require.Equal(t, repo.StorageUploadPeriodic, defaults.Mode)
	require.EqualValues(t, 5000, *defaults.FlushIntervalMS)

	for _, invalid := range []string{
		`{"section":"uploadPolicy","expectedRevision":0,"config":{"mode":"periodic"}}`,
		`{"section":"uploadPolicy","expectedRevision":0,"config":{"mode":"periodic","flushIntervalMs":999}}`,
		`{"section":"uploadPolicy","expectedRevision":0,"config":{"mode":"immediate","flushIntervalMs":1000}}`,
		`{"section":"uploadPolicy","expectedRevision":0,"config":{"mode":"all","collectionIds":[]}}`,
		`{"section":"collectionSync","expectedRevision":0,"config":{"mode":"immediate"}}`,
		`{"section":"uploadPolicy","expectedRevision":0,"config":{"mode":"immediate","unexpected":1}}`,
	} {
		_, err := service.Execute(ctx, "edgeConfigUpdate", []byte(invalid))
		var fault *unsv2.Fault
		require.ErrorAs(t, err, &fault, invalid)
		require.Equal(t, "INVALID_REQUEST", fault.Code)
	}
	valid := []byte(`{"section":"uploadPolicy","expectedRevision":0,"config":{"mode":"periodic","flushIntervalMs":30000}}`)
	readonly := contextx.WithSubject(context.Background(), contextx.Subject{
		UserID: 2, AuthType: "session", ResourceKeys: map[string]struct{}{"uns.read": {}},
	})
	_, err = service.Execute(readonly, "edgeConfigUpdate", valid)
	var denied *unsv2.Fault
	require.ErrorAs(t, err, &denied)
	require.Equal(t, "FORBIDDEN", denied.Code)

	raw, err = service.Execute(ctx, "edgeConfigUpdate", valid)
	require.NoError(t, err)
	response := raw.(map[string]any)
	require.EqualValues(t, 1, response["revision"])
	require.Positive(t, response["effectiveAt"].(int64))
	settings := response["config"].(repo.StorageUploadConfig)
	require.Equal(t, repo.StorageUploadPeriodic, settings.Mode)
	require.NotNil(t, settings.FlushIntervalMS)
	require.EqualValues(t, 30000, *settings.FlushIntervalMS)

	_, err = service.Execute(ctx, "edgeConfigUpdate", valid)
	var conflict *unsv2.Fault
	require.ErrorAs(t, err, &conflict)
	require.Equal(t, "VERSION_CONFLICT", conflict.Code)
	require.EqualValues(t, 1, conflict.Data.(map[string]int64)["revision"])
	scope, err := service.Execute(ctx, "edgeConfigGet", []byte(`{"section":"collectionSync"}`))
	require.NoError(t, err)
	require.EqualValues(t, 0, scope.(map[string]any)["revision"])
}

func TestStorageBatchReceiptsRespectSubmittedPrefix(t *testing.T) {
	batch := []repo.CollectionStorageDelivery{{EventID: "one"}, {EventID: "two"}}
	confirmed, err := parseStorageBatchReceipts(batch, []byte(`{"receipts":[{"eventId":"one","committed":true}]}`))
	require.NoError(t, err)
	require.True(t, confirmed["one"])
	require.False(t, confirmed["two"])
	streamBatch := []repo.ProgramCloudDelivery{{EventID: "one"}, {EventID: "two"}}
	require.False(t, completeProgramCloudOutputReceipts(streamBatch, confirmed), "Stream batches cannot confirm a partial prefix")
	require.True(t, completeProgramCloudOutputReceipts(streamBatch, map[string]bool{"one": true, "two": true}))
	require.False(t, completeProgramCloudOutputReceipts(streamBatch, map[string]bool{"one": true, "two": true, "other": true}))
	for _, invalid := range []string{
		`{"receipts":[{"eventId":"other","committed":true}]}`,
		`{"receipts":[{"eventId":"one","committed":true},{"eventId":"one","committed":false}]}`,
		`{"receipts":[{"eventId":"one","committed":false},{"eventId":"two","committed":true}]}`,
		`{"receipts":[{"eventId":"two","committed":true}]}`,
		`{"receipts":[{"eventId":"one"}]}`,
		`{"receipts":null}`,
	} {
		_, err := parseStorageBatchReceipts(batch, []byte(invalid))
		require.ErrorIs(t, err, errStorageBatchReceipt, invalid)
	}

}

func TestStorageValidationChecksExactInboundMapping(t *testing.T) {
	store, node := newTestCluster(t)
	node.cfg.CollaborationEnabled = true
	node.cfg.IdentityDir = t.TempDir()
	require.NoError(t, os.Chmod(node.cfg.IdentityDir, 0700))
	identity, err := node.fleetIdentity()
	require.NoError(t, err)
	ctx := context.Background()
	metadata := repo.UnsMeta{
		ID: "center-samples", Kind: "collection", Revision: 9,
		Data: []byte(`{"name":"fixture","recordSchema":{"type":"object"},"sampleSchema":{"type":"object"}}`),
	}
	require.NoError(t, store.UnsDB().Create(&metadata).Error)
	require.NoError(t, store.UnsDB().Create(&repo.StorageInboundCollection{
		NodeID: "edge-a", CollectionID: "local-samples", TargetCollectionID: metadata.ID, SourceRevision: 4, TargetRevision: metadata.Revision,
	}).Error)

	claims := FleetServiceClaims{Scope: "storage.target", Subject: "edge-a", ResourceID: metadata.ID}
	properties := &unsmeta.Schema{Type: "object"}
	request := FleetStorageTargetRequest{
		Action: "validate", SourceCollectionID: "local-samples", SourceRevision: 4,
		RecordSchema: properties, SampleSchema: properties,
	}
	reply, err := node.AcceptCollectionStorage(ctx, claims, request, nil)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"compatible": true, "targetRevision": metadata.Revision}, reply)

	verified := CollectionSyncValidation{
		CenterID: identity.InstallationID, CollectionID: "local-samples", TargetCollectionID: metadata.ID,
		SourceRevision: 4, TargetRevision: metadata.Revision,
	}
	mapping, err := node.CheckStorageValidation(ctx, claims.Subject, verified)
	require.NoError(t, err)
	require.Equal(t, metadata.ID, mapping.TargetCollectionID)
	verified.CenterID = "another-center"
	_, err = node.CheckStorageValidation(ctx, claims.Subject, verified)
	require.ErrorIs(t, err, ErrUnauthorized)

	for _, missing := range []FleetStorageTargetRequest{
		{Action: "validate", SourceCollectionID: "local-samples", SourceRevision: 5},
		{Action: "validate", SourceCollectionID: "other-samples", SourceRevision: 4},
	} {
		_, err := node.AcceptCollectionStorage(ctx, claims, missing, nil)
		var fault *unsv2.Fault
		require.ErrorAs(t, err, &fault)
		require.Equal(t, "COLLECTION_MAPPING_STALE", fault.Code)
	}
	claims.Subject = "other-edge"
	_, err = node.AcceptCollectionStorage(ctx, claims, request, nil)
	var fault *unsv2.Fault
	require.ErrorAs(t, err, &fault)
	require.Equal(t, "COLLECTION_MAPPING_STALE", fault.Code)
}

func TestStorageMemberAcknowledgementsFenceRejectedParents(t *testing.T) {
	event := func(id, kind, record string) repo.CollectionStorageDelivery {
		return repo.CollectionStorageDelivery{EventID: id, Kind: kind, Value: storageJSON(unsmeta.IngestValue{RecordID: record})}
	}
	batch := []repo.CollectionStorageDelivery{
		event("bad", "create", "r1"), event("child", "upsert", "r1"), event("other", "upsert", "r2"),
	}
	ack := func(id, status, code, scope string) map[string]any {
		return map[string]any{"eventId": id, "committed": status == "committed", "status": status, "errorCode": code, "blockingScope": scope}
	}
	reply := func(items ...map[string]any) []byte {
		return storageJSON(map[string]any{"receiptMode": storageMemberMode, "receipts": items})
	}
	bad := ack("bad", "rejected", "SCHEMA_MISMATCH", "record")
	child := ack("child", "deferred", "DEPENDENCY_REJECTED", "")
	other := ack("other", "committed", "", "")
	members, err := parseStorageMembers(batch, reply(other, child, bad))
	require.NoError(t, err)
	require.Equal(t, "committed", members["other"].Status)
	for _, body := range [][]byte{
		reply(bad, other), reply(bad, child, child),
		reply(bad, ack("child", "committed", "", ""), other),
		reply(bad, child, ack("other", "deferred", "DEPENDENCY_REJECTED", "")),
		reply(ack("bad", "rejected", "FORBIDDEN", "record"), child, other),
		reply(ack("bad", "rejected", "SCHEMA_MISMATCH", "collection"), child, other),
	} {
		_, err = parseStorageMembers(batch, body)
		require.ErrorIs(t, err, errStorageBatchReceipt)
	}
}

func storageWindowFeedback(at time.Time, window int, items int64) storageWindowSample {
	return storageWindowSample{At: at, StartedAt: at.Add(-time.Second), Window: window,
		LoadedFor: time.Second, AckedItems: items, AckedBytes: items * 100,
		MeanReceiptDelay: 100 * time.Millisecond, Backlogged: true, Saturated: true, TransportOK: true}
}

// Seed through the same acknowledged observations as production, without a
// privileged initial window or a configuration switch.
func seedStorageWindow(t *testing.T, c *storageWindowController, key string, target int) (time.Time, int64) {
	t.Helper()
	at, rate := time.Unix(1700000000, 0), int64(1000)
	for current := c.Limit(key, at); current < target; current = c.Limit(key, at) {
		at = at.Add(2 * time.Second)
		require.Equal(t, current+1, c.Observe(key, storageWindowFeedback(at, current, rate)))
		rate = rate * 6 / 5
		at = at.Add(2 * time.Second)
		require.Equal(t, current+1, c.Observe(key, storageWindowFeedback(at, current+1, rate)), "the probe must first prove its durable gain")
	}
	return at, rate
}

func TestStorageWindowBootstrapRequiresLoadedSaturation(t *testing.T) {
	var c storageWindowController
	at := time.Unix(1700000000, 0)
	require.Equal(t, collectionStorageWindowBatchSize, c.Limit("center", at))
	for _, kind := range []string{"no-items", "short", "unsaturated", "no-backlog"} {
		at = at.Add(2 * time.Second)
		s := storageWindowFeedback(at, collectionStorageWindowBatchSize, 1000)
		switch kind {
		case "no-items":
			s.AckedItems, s.AckedBytes = 0, 0
		case "short":
			s.LoadedFor = storageWindowMinLoaded - time.Nanosecond
		case "unsaturated":
			s.Saturated = false
		case "no-backlog":
			s.Backlogged = false
		}
		require.Equal(t, collectionStorageWindowBatchSize, c.Observe("center", s), kind)
	}
	at = at.Add(2 * time.Second)
	require.Equal(t, 3, c.Observe("center", storageWindowFeedback(at, 2, 1000)), "one sufficiently loaded saturated lease can bootstrap")
	at = at.Add(2 * time.Second)
	require.Equal(t, 2, c.Observe("center", storageWindowFeedback(at, 3, 800)), "a slower probe must not become the established window")
	at = at.Add(2 * time.Second)
	require.Equal(t, 2, c.Observe("center", storageWindowFeedback(at, 2, 1000)), "backoff suppresses immediate growth")
}

func TestStorageWindowProbeUsesDurableRateAndHistory(t *testing.T) {
	var c storageWindowController
	at := time.Unix(1700000000, 0)
	require.Equal(t, 3, c.Observe("center", storageWindowFeedback(at, 2, 1000)))
	at = at.Add(2 * time.Second)
	s := storageWindowFeedback(at, 3, 1200)
	s.Backlogged = false
	require.Equal(t, 3, c.Observe("center", s))
	require.Nil(t, c.centers["center"].probe, "saturation can verify a probe even without work for one more slot")
	at = at.Add(2 * time.Second)
	s = storageWindowFeedback(at, 3, 1200)
	s.Backlogged = false
	require.Equal(t, 3, c.Observe("center", s), "no extra backlog means no new probe")
	at = at.Add(2 * time.Second)
	require.Equal(t, 4, c.Observe("center", storageWindowFeedback(at, 3, 1200)))
	// A short/partially occupied lease cannot negate that pending probe.
	at = at.Add(2 * time.Second)
	s = storageWindowFeedback(at, 4, 100)
	s.Saturated = false
	require.Equal(t, 4, c.Observe("center", s))
	require.NotNil(t, c.centers["center"].probe)
	var capped storageWindowController
	at, rate := seedStorageWindow(t, &capped, "center", storageWindowMax)
	for range 4 {
		at = at.Add(2 * time.Second)
		require.Equal(t, storageWindowMax, capped.Observe("center", storageWindowFeedback(at, storageWindowMax, rate*2)))
	}
}

func TestStorageWindowIncomparableAndSmallProbeSamples(t *testing.T) {
	var c storageWindowController
	at := time.Unix(1700000000, 0)
	require.Equal(t, 3, c.Observe("center", storageWindowFeedback(at, 2, 1000)))
	at = at.Add(2 * time.Second)
	s := storageWindowFeedback(at, 3, 4000)
	s.AckedBytes *= 100
	require.Equal(t, 3, c.Observe("center", s), "larger byte density is not evidence of a useful extra slot")
	require.Nil(t, c.centers["center"].probe)
	at = at.Add(2 * time.Second)
	s = storageWindowFeedback(at, 3, 1)
	s.AckedBytes = 10000
	require.Equal(t, 3, c.Observe("center", s), "a different lease population must not produce a blind throughput backoff")
	var small storageWindowController
	at = at.Add(2 * time.Second)
	s = storageWindowFeedback(at, 2, 1000)
	s.LoadedFor = storageWindowMinLoaded
	require.Equal(t, 3, small.Observe("center", s))
	at = at.Add(2 * time.Second)
	s = storageWindowFeedback(at, 3, 1000)
	s.LoadedFor = storageWindowMinLoaded
	require.Equal(t, 3, small.Observe("center", s), "one short probe sample cannot oscillate the window")
	require.NotNil(t, small.centers["center"].probe)
	at = at.Add(2 * time.Second)
	require.Equal(t, 3, small.Observe("center", storageWindowSample{At: at, Window: 3, TransportOK: true}), "an HTTP response alone does not prove any durable gain")
}

func TestStorageWindowCongestionAndResponsiveBusinessRejection(t *testing.T) {
	var c storageWindowController
	at, _ := seedStorageWindow(t, &c, "center", 4)
	signal := func(cause storageWindowCongestion, ok bool) int {
		at = at.Add(time.Second)
		return c.Observe("center", storageWindowSample{At: at, Congestion: cause, TransportOK: ok})
	}
	require.Equal(t, 4, signal(storageWindowTimeout, false))
	require.Equal(t, 4, signal(storageWindowNormal, true), "an authenticated success or business rejection breaks consecutive timeouts")
	require.Equal(t, 4, signal(storageWindowTimeout, false))
	require.Equal(t, 2, signal(storageWindowTimeout, false))
	require.Equal(t, 2, signal(storageWindowNormal, true), "a definitive business error is not congestion")
	require.Equal(t, 1, signal(storageWindowBusy, false))
	for range 3 {
		at = at.Add(2 * time.Second)
		require.Equal(t, 1, c.Observe("center", storageWindowFeedback(at, 1, 1000)))
	}
	// An older hard signal must not change the current generation.
	require.Equal(t, 1, c.Observe("center", storageWindowSample{At: at.Add(-time.Minute), Congestion: storageWindowBusy}))
}

func TestStorageWindowEstablishedSustainedDelayBackoff(t *testing.T) {
	var c storageWindowController
	at, rate := seedStorageWindow(t, &c, "center", 4)
	for i := range 2 {
		at = at.Add(2 * time.Second)
		s := storageWindowFeedback(at, 4, rate)
		s.Backlogged, s.MeanReceiptDelay = false, 250*time.Millisecond
		want := 4
		if i == 1 {
			want = 2
		}
		require.Equal(t, want, c.Observe("center", s))
		if i == 0 {
			require.Equal(t, float64(100*time.Millisecond), c.centers["center"].baseline.delay)
		}
	}
	var noisy storageWindowController
	at, rate = seedStorageWindow(t, &noisy, "center", storageWindowMax)
	for _, delay := range []time.Duration{250 * time.Millisecond, 100 * time.Millisecond, 250 * time.Millisecond} {
		at = at.Add(2 * time.Second)
		s := storageWindowFeedback(at, storageWindowMax, rate)
		s.MeanReceiptDelay = delay
		require.Equal(t, storageWindowMax, noisy.Observe("center", s), "isolated latency noise must not halve the established window")
	}
	var productive storageWindowController
	at, rate = seedStorageWindow(t, &productive, "center", storageWindowMax)
	for range 2 {
		at = at.Add(2 * time.Second)
		s := storageWindowFeedback(at, storageWindowMax, rate*2)
		s.MeanReceiptDelay = 250 * time.Millisecond
		require.Equal(t, storageWindowMax, productive.Observe("center", s), "durable rate, not raw receipt latency, is the primary objective")
	}
}

func TestStorageWindowStaleSamplesAndBoundedCenterState(t *testing.T) {
	var c storageWindowController
	at, rate := seedStorageWindow(t, &c, "center", 3)
	staleStart := at.Add(-time.Hour)
	for _, stale := range []string{"window", "generation", "timestamp"} {
		at = at.Add(2 * time.Second)
		s := storageWindowFeedback(at, 3, rate)
		switch stale {
		case "window":
			s.Window = 2
		case "generation":
			s.StartedAt = staleStart
		case "timestamp":
			s.At = staleStart
		}
		require.Equal(t, 3, c.Observe("center", s), stale)
	}
	var other storageWindowController
	require.Equal(t, collectionStorageWindowBatchSize, other.Limit("center", at), "Service instances do not share learned capacity")
	require.Equal(t, collectionStorageWindowBatchSize, c.Limit("another-endpoint-or-pin", at))
	for i := range storageWindowCenters + 3 {
		at = at.Add(time.Second)
		require.Equal(t, collectionStorageWindowBatchSize, c.Limit(fmt.Sprintf("endpoint-%d", i), at))
	}
	require.Len(t, c.centers, storageWindowCenters)
	require.Equal(t, 1, c.Limit("", at))
}

func TestStorageWindowMergeUsesNegotiatedCloudBounds(t *testing.T) {
	policy := repo.CollectionStoragePolicy{CollectionID: "source", TargetCollectionID: "target", CenterID: "cloud", Mode: "both", Revision: 1}
	windows := make([]repo.CollectionStorageWindow, 4)
	for i := range windows {
		intent := unsmeta.CollectionStorageWindow{Policy: policy, Generation: fmt.Sprintf("generation-%d", i),
			Samples: []unsmeta.CollectionStorageWindowSample{{RecordID: "point", Time: int64(i + 1)}}}
		windows[i] = repo.CollectionStorageWindow{ID: int64(i + 1), CollectionID: "source", QueuedEvents: 1,
			QueuedBytes: 4096 + repo.CollectionStorageWindowSampleAllowance, Payload: storageJSON(intent)}
	}
	windows[0], windows[2] = windows[2], windows[0]
	work := planCollectionStorageWindows(context.Background(), windows, len(windows), 2, 12*1024)
	require.Len(t, work, 2)
	for i, group := range work {
		require.Len(t, group.windows, 2)
		require.Len(t, group.intent.Samples, 2)
		require.Equal(t, fmt.Sprintf("generation-%d", i*2), group.intent.Samples[0].Generation)
		require.Equal(t, fmt.Sprintf("generation-%d", i*2+1), group.intent.Samples[1].Generation)
	}
	work = planCollectionStorageWindows(context.Background(), windows, len(windows), 4, 6*1024)
	require.Len(t, work, 4, "negotiated bytes can stop a merge before its count limit")
}

func TestStorageCloudTransportPoolReusesAndRechecksTrust(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()
	s := &Service{closed: make(chan struct{})}
	defer s.closeStoragePagePool()
	conn := storageConnection{CenterType: "cloud", CenterURL: server.URL,
		CenterTLSFingerprint: digest(server.Certificate().RawSubjectPublicKeyInfo)}
	first, err := s.reuseStoragePageTransport(context.Background(), conn)
	require.NoError(t, err)
	second, err := s.reuseStoragePageTransport(context.Background(), conn)
	require.NoError(t, err)
	a, b := first.Value(storageTransportKey{}).(storagePageTransport), second.Value(storageTransportKey{}).(storagePageTransport)
	require.Same(t, a.transport, b.transport)
	require.True(t, s.storagePageTrustCurrent(first))
	require.True(t, a.transport.ForceAttemptHTTP2)
	conn.CenterTLSFingerprint = strings.Repeat("a", 64)
	third, err := s.reuseStoragePageTransport(context.Background(), conn)
	require.NoError(t, err)
	require.NotSame(t, a.transport, third.Value(storageTransportKey{}).(storagePageTransport).transport)
	require.False(t, s.storagePageTrustCurrent(first), "pin rotation invalidates older page leases")
	s.cfg.TLSCAFile = filepath.Join(t.TempDir(), "missing-ca.pem")
	_, err = s.reuseStoragePageTransport(context.Background(), conn)
	require.Error(t, err)
	require.Nil(t, s.storagePagePool, "an unreadable CA fails closed and evicts the pool")
}

func TestStorageConcurrentTokenRefresh(t *testing.T) {
	var exchanges atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if exchanges.Add(1) == 1 {
			close(started)
		}
		<-release
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "data": map[string]any{"token": "new", "expiresAt": time.Now().Add(time.Minute).UnixMilli()}})
	}))
	defer server.Close()
	s := &Service{closed: make(chan struct{})}
	conn := configureSampleTestPeer(t, s, server, "center", "edge", "target")
	ctx := context.WithValue(t.Context(), fleetTLSTargetKey{}, fleetTLSTarget{origin: server.URL, pin: conn.CenterTLSFingerprint})
	key := server.URL + "/edge/storage.target/target//0"
	s.fleetTokens[key] = cachedFleetToken{Token: "expiring", ExpiresAt: time.Now().Add(time.Second).UnixMilli()}
	type response struct {
		token, key string
		err        error
	}
	results := make(chan response, storageWindowMax)
	for range storageWindowMax {
		go func() {
			token, cache, err := s.fleetPeerToken(ctx, server.URL, "edge", "storage.target", "target", "", 0)
			results <- response{token, cache, err}
		}()
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("no token exchange")
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, _, err := s.fleetPeerToken(canceled, server.URL, "edge", "storage.target", "target", "", 0)
	close(release)
	require.ErrorIs(t, err, context.Canceled)
	for range storageWindowMax {
		got := <-results
		require.NoError(t, got.err)
		require.Equal(t, "new", got.token)
		require.Equal(t, key, got.key)
	}
	require.EqualValues(t, 1, exchanges.Load())
	_, _, err = s.fleetPeerToken(ctx, server.URL, "edge", "storage.target", "target", "", 1)
	require.NoError(t, err)
	require.EqualValues(t, 2, exchanges.Load(), "a new registration cannot use the previous grant")
	_, _, err = s.exchangeFleetPeerToken(ctx, server.URL, "edge", "storage.target", "target", "", 1, false)
	require.NoError(t, err)
	require.EqualValues(t, 3, exchanges.Load(), "verification requires a fresh proof")
}

func TestStorageCloudColdLimitsAndNumericProbe(t *testing.T) {
	var ready atomic.Bool
	var probes atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/node/v1/fleet/execution/tokens/exchange" {
			_ = json.NewEncoder(w).Encode(map[string]any{"code": http.StatusOK, "data": map[string]any{"token": "fixture", "expiresAt": time.Now().Add(time.Hour).UnixMilli()}})
			return
		}
		probes.Add(1)
		if !ready.Load() {
			http.Error(w, "temporary", http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "data": storagePeerCapabilities{
			Limits: storageBatchLimits{Record: 64, Sample: 128, Stream: 32, MaxRequestBytes: 2 << 20},
		}})
	}))
	defer server.Close()
	s := &Service{closed: make(chan struct{})}
	target := storageMetadataID("edge", "source")
	conn := configureSampleTestPeer(t, s, server, "center", "edge", target)
	conn.CenterType = "cloud"
	cold := s.storageCollectionLimits(context.Background(), conn, target)
	require.Equal(t, 16, cold.Sample)
	require.Equal(t, 8<<20, cold.MaxRequestBytes)
	require.Equal(t, legacyStorageRequestBytes, s.storageSendLimits(conn).MaxRequestBytes, "Record/Stream fallback is unchanged")
	ready.Store(true)
	require.Equal(t, cold, s.storageCollectionLimits(context.Background(), conn, target))
	require.EqualValues(t, 1, probes.Load(), "temporary probe failures use the existing retry cooldown")
	s.mu.Lock()
	peer := s.storagePeers[conn]
	peer.memberExpires = time.Time{}
	s.storagePeers[conn] = peer
	s.mu.Unlock()
	warm := s.storageCollectionLimits(context.Background(), conn, target)
	require.Equal(t, 128, warm.Sample)
	require.Equal(t, 2<<20, warm.MaxRequestBytes)
	require.EqualValues(t, 2, probes.Load())
	reply, err := s.AcceptCollectionStorage(context.Background(), FleetServiceClaims{Scope: "storage.target"}, FleetStorageTargetRequest{Action: "capabilities"}, nil)
	require.NoError(t, err)
	require.NotContains(t, string(storageJSON(reply)), "sampleAppend", "Sample sending needs no protocol advertisement")
}
