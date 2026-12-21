package sourcestreamworker

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"backend/internal/config"
	"backend/internal/contextx"
	"backend/internal/domain/dataingest"
	"backend/internal/domain/sourcestream"
	"backend/internal/domain/unsmeta"
	"backend/internal/infra/sourceprotocol"
	"backend/internal/infra/streamexecutor"
	"backend/internal/repo"
	"backend/internal/streamexec"
	"backend/internal/testkit"
	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type durableTestExecutor struct{}

func (durableTestExecutor) Check(ctx context.Context, script sourcestream.ScriptDefinition) error {
	_, err := streamexec.Execute(ctx, streamexec.Request{Code: script.Code, TimeoutMs: script.TimeoutMs, CheckOnly: true})
	return err
}

func (durableTestExecutor) Transform(context.Context, sourcestream.ScriptDefinition, any, map[string]any) (sourcestream.ScriptResult, error) {
	return sourcestream.ScriptResult{}, sourcestream.ErrUnavailable
}

func (durableTestExecutor) ExecuteProgram(ctx context.Context, request streamexec.ProgramRequest, host streamexec.ProgramHost) (streamexec.ProgramResult, error) {
	return streamexec.ExecuteProgram(ctx, request, host)
}

func TestPartitionedPausedStreamAllowsIndependentRealSample(t *testing.T) {
	store, dsn := testkit.NewTestDB(t)
	ctx := contextx.WithSubject(t.Context(), contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{"uns.read": {}, "uns.write": {}, "uns.source": {}, "uns.stream.manage": {}, "uns.stream.execute": {}}})
	conn, js := programTestNATS(t)
	require.NoError(t, ensurePartitionedCollectorStream(ctx, js, 100, 4<<20))
	sub, err := openPartitionedCollectorConsumer(ctx, js, 0)
	require.NoError(t, err)
	sink, err := dataingest.New(ctx, config.DataIngestConf{Enabled: true}, dsn)
	require.NoError(t, err)
	defer sink.Close()
	require.NoError(t, repo.ConfigureResourceEventPublisher(store.UnsDB(), func(context.Context, string, string, []byte) error { return nil }))
	service := sourcestream.New(nil, durableTestExecutor{}, "")
	defer service.Close()
	service.SetProgramUNS(nil, sink)
	service.SetAsyncReady(func() bool { return true })
	service.SetWatchState(func(sourcestream.WatchQuery) string { return "ready" })
	require.NoError(t, service.StartProgramExecutions(ctx))
	point := "opcua:ns=2;s=temp"
	sourceDef := sourcestream.SourceDefinition{Name: "isolated input", Protocol: sourcestream.OPCUA, Endpoint: "opc.tcp://127.0.0.1:4840", RuntimeLocation: "local", OPCUA: &sourcestream.OPCUAOptions{SecurityMode: "None", SecurityPolicy: "None", SamplingIntervalMs: 100, NodeIDs: []string{"ns=2;s=temp"}}}
	document, err := json.Marshal(sourceDef)
	require.NoError(t, err)
	resources, err := json.Marshal([]sourcestream.NativeResource{{ID: point, Models: []sourcestream.AccessModel{sourcestream.Publish, sourcestream.Subscribe, sourcestream.RequestReply}, Metadata: map[string]any{"nodeClass": 2}}})
	require.NoError(t, err)
	source := programFixtureSource(t, store, repo.Source{ID: 8101, Name: sourceDef.Name, Protocol: "opcua", Document: string(document), Resources: string(resources)})
	pair, err := unsmeta.New().CreateCollection(ctx, "", unsmeta.Document{Name: "isolated samples", RecordSchema: &unsmeta.Schema{Type: "object"}, SampleSchema: &unsmeta.Schema{Type: "object"}})
	require.NoError(t, err)
	collection := pair["collection"].(repo.UnsMeta).ID
	points := []string{strings.Repeat("00", 32), "40" + strings.Repeat("00", 31)}
	for _, id := range points {
		require.NoError(t, store.UnsDB().Create(&repo.UnsRecord{CollectionID: collection, ID: id, Data: []byte(`{}`), Revision: 1, CreatedAt: 1, UpdatedAt: 1}).Error)
	}
	code := fmt.Sprintf(`module.exports=api=>{const source=api.sources.use('sensor');const target=api.uns.use({collectionId:%q,access:'write'});api.stream.onMessage({id:'collect',source,resourceRefs:[%q]},async ctx=>{const p=ctx.input;await target.write({recordId:p.recordId,sample:{value:p.value},time:p.time});});};`, collection, point)
	ids := make([]int64, 2)
	for i := range ids {
		def := sourcestream.StreamDefinition{Name: fmt.Sprintf("isolated stream %d", i), Model: sourcestream.ProgramAccess, Script: sourcestream.ScriptDefinition{Code: code, TimeoutMs: 1000}, ProgramSources: []sourcestream.ProgramSourceBinding{{Alias: "sensor", SourceID: "8101", ConfigRevision: source.ConfigRevision, Resources: []string{point}, Acquisition: map[string]json.RawMessage{"pointIdentity": json.RawMessage(`true`), "namespaceUris": json.RawMessage(`{"2":"urn:test"}`)}}}}
		view, err := service.SaveStream(ctx, 0, 0, def)
		require.NoError(t, err)
		ids[i] = view["id"].(int64)
		_, err = service.Deploy(ctx, ids[i], view["revision"].(int64), 0, 0)
		require.NoError(t, err)
		require.NoError(t, service.ActivateReadyProgramV2(ctx))
	}
	plans, err := service.Plans(ctx)
	require.NoError(t, err)
	byStream := make(map[int64]sourcestream.ExecutionPlan)
	for _, plan := range plans {
		byStream[plan.StreamID] = plan
	}
	now := time.Now().UnixMilli()
	for i, id := range ids {
		plan := byStream[id]
		require.True(t, sourcestream.CanPartitionCollectorPlan(plan))
		raw := sourcestream.RawInput{MessageID: repo.StreamDurableRawMessageID(bytes.Repeat([]byte{byte(i + 1)}, 16)), SourceID: source.ID, Plans: []sourcestream.ExecutionRef{plan.ExecutionRef}, Input: sourcestream.SourceInput{ResourceRef: point, ReceivedAt: now, Data: map[string]any{"recordId": points[i], "value": i, "time": now}}}
		batch, err := packDurableCollectorBatch([]sourcestream.RawInput{raw}, map[sourcestream.ExecutionRef]int{plan.ExecutionRef: 1}, 1<<20)
		require.NoError(t, err)
		require.NoError(t, publishPartitionedCollectorUntilAccepted(ctx, js, source.ID, partitionedCollectorPublication{partition: 0, batch: batch}))
	}
	r := repo.NewSourceStreamRepo(store)
	first, err := r.Stream(ctx, ids[0])
	require.NoError(t, err)
	_, err = service.Disable(ctx, first.ID, first.Revision, false)
	require.NoError(t, err)
	modern, err := jetstream.New(conn)
	require.NoError(t, err)
	stream, err := modern.Stream(ctx, partitionedCollectorStream)
	require.NoError(t, err)
	worker := &Worker{connection: conn, ingressJS: js, service: service, sink: sink}
	process := collectorAdmission(ctx, worker.processCollectorBatch)
	cache := make(map[string][32]byte)
	fetch := func() *nats.Msg {
		messages, err := sub.Fetch(1, nats.MaxWait(3*time.Second))
		require.NoError(t, err)
		return messages[0]
	}
	err = consumePartitionedCollectorMessageWithLookahead(ctx, fetch(), 0, stream, cache, process, nil)
	require.ErrorIs(t, err, sourcestream.ErrDurableStreamPaused)
	var rows []repo.UnsSample
	require.NoError(t, store.UnsDB().Where("collection_id=?", collection).Find(&rows).Error)
	require.Len(t, rows, 1)
	require.Equal(t, points[1], rows[0].RecordID)
	disabled, err := r.Stream(ctx, first.ID)
	require.NoError(t, err)
	_, err = service.Deploy(ctx, first.ID, disabled.Revision, 0, first.ActiveVersion)
	require.NoError(t, err)
	require.NoError(t, service.ActivateReadyProgramV2(ctx))
	for range 2 {
		require.NoError(t, consumePartitionedCollectorMessageWithLookahead(ctx, fetch(), 0, stream, cache, process, nil))
	}
	require.NoError(t, store.UnsDB().Where("collection_id=?", collection).Find(&rows).Error)
	require.Len(t, rows, 2)
	info, err := js.StreamInfo(partitionedCollectorStream)
	require.NoError(t, err)
	require.Zero(t, info.State.Msgs)
}

func TestWorkerCommitsIndependentPartitionsAndRestarts(t *testing.T) {
	store, dsn := testkit.NewTestDB(t)
	ctx := contextx.WithSubject(t.Context(), contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{"uns.read": {}, "uns.write": {}, "uns.source": {}, "uns.stream.manage": {}, "uns.stream.execute": {}}})
	var grouped atomic.Int64
	ctx = streamexec.WithPhaseObserver(ctx, func(stage string, _ time.Duration, _ int) {
		if stage == "collector-cross-partition-group" {
			grouped.Add(1)
		}
	})
	conn, js := programTestNATS(t)
	require.NoError(t, js.DeleteStream("TEST_RAW"))
	policy, err := loadMessagePolicy()
	require.NoError(t, err)
	require.NoError(t, ensurePartitionedCollectorStream(ctx, js, policy.maxMsgs, policy.maxBytes))
	sink, err := dataingest.New(ctx, config.DataIngestConf{Enabled: true}, dsn)
	require.NoError(t, err)
	defer sink.Close()
	require.NoError(t, repo.ConfigureResourceEventPublisher(store.UnsDB(), func(context.Context, string, string, []byte) error { return nil }))
	service := sourcestream.New(sourceprotocol.New(), durableTestExecutor{}, "")
	defer service.Close()
	service.SetProgramUNS(nil, sink)
	service.SetAsyncReady(func() bool { return true })
	service.SetWatchState(func(sourcestream.WatchQuery) string { return "ready" })
	require.NoError(t, service.StartProgramExecutions(ctx))
	point := "opcua:ns=2;s=temp"
	sourceDef := sourcestream.SourceDefinition{Name: "worker input", Protocol: sourcestream.OPCUA, Endpoint: "opc.tcp://127.0.0.1:1", RuntimeLocation: "local", OPCUA: &sourcestream.OPCUAOptions{SecurityMode: "None", SecurityPolicy: "None", SamplingIntervalMs: 100, NodeIDs: []string{"ns=2;s=temp"}}}
	document, err := json.Marshal(sourceDef)
	require.NoError(t, err)
	resources, err := json.Marshal([]sourcestream.NativeResource{{ID: point, Models: []sourcestream.AccessModel{sourcestream.Publish, sourcestream.Subscribe, sourcestream.RequestReply}, Metadata: map[string]any{"nodeClass": 2}}})
	require.NoError(t, err)
	source := programFixtureSource(t, store, repo.Source{ID: 8101, Name: sourceDef.Name, Protocol: "opcua", Document: string(document), Resources: string(resources)})
	pair, err := unsmeta.New().CreateCollection(ctx, "", unsmeta.Document{Name: "worker samples", RecordSchema: &unsmeta.Schema{Type: "object"}, SampleSchema: &unsmeta.Schema{Type: "object"}})
	require.NoError(t, err)
	collection := pair["collection"].(repo.UnsMeta).ID
	code := fmt.Sprintf(`module.exports=api=>{const source=api.sources.use('sensor');const target=api.uns.use({collectionId:%q,access:'write'});api.stream.onMessage({id:'collect',source,resourceRefs:[%q]},async ctx=>{const p=ctx.input;await target.write({recordId:p.recordId,sample:{value:p.value},time:p.time});});};`, collection, point)
	def := sourcestream.StreamDefinition{Name: "worker stream", Model: sourcestream.ProgramAccess, Script: sourcestream.ScriptDefinition{Code: code, TimeoutMs: 1000}, ProgramSources: []sourcestream.ProgramSourceBinding{{Alias: "sensor", SourceID: "8101", ConfigRevision: source.ConfigRevision, Resources: []string{point}, Acquisition: map[string]json.RawMessage{"pointIdentity": json.RawMessage(`true`), "namespaceUris": json.RawMessage(`{"2":"urn:test"}`)}}}}
	view, err := service.SaveStream(ctx, 0, 0, def)
	require.NoError(t, err)
	_, err = service.Deploy(ctx, view["id"].(int64), view["revision"].(int64), 0, 0)
	require.NoError(t, err)
	require.NoError(t, service.ActivateReadyProgramV2(ctx))
	plans, err := service.Plans(ctx)
	require.NoError(t, err)
	require.Len(t, plans, 1)
	require.True(t, sourcestream.CanPartitionCollectorPlan(plans[0]))
	now := time.Now().UnixMilli()
	for i := range durableCollectorPartitions {
		id := fmt.Sprintf("%02x%062x", i, i)
		require.NoError(t, store.UnsDB().Create(&repo.UnsRecord{CollectionID: collection, ID: id, Data: []byte(`{}`), Revision: 1, CreatedAt: 1, UpdatedAt: 1}).Error)
		raw := sourcestream.RawInput{MessageID: repo.StreamDurableRawMessageID(bytes.Repeat([]byte{byte(i + 1)}, 16)), SourceID: source.ID, Plans: []sourcestream.ExecutionRef{plans[0].ExecutionRef}, Input: sourcestream.SourceInput{ResourceRef: point, ReceivedAt: now, Data: map[string]any{"recordId": id, "value": i, "time": now}}}
		batch, err := packDurableCollectorBatch([]sourcestream.RawInput{raw}, map[sourcestream.ExecutionRef]int{plans[0].ExecutionRef: 1}, 1<<20)
		require.NoError(t, err)
		require.NoError(t, publishPartitionedCollectorUntilAccepted(ctx, js, source.ID, partitionedCollectorPublication{partition: i, batch: batch}))
	}
	worker, err := Start(ctx, conn.ConnectedUrl(), service, sink)
	require.NoError(t, err)
	defer func() { worker.Close() }()
	require.Eventually(t, func() bool {
		var count int64
		if err := store.UnsDB().Model(&repo.UnsSample{}).Where("collection_id=?", collection).Count(&count).Error; err != nil || count != durableCollectorPartitions {
			return false
		}
		info, err := js.StreamInfo(partitionedCollectorStream)
		return err == nil && info.State.Msgs == 0
	}, 40*time.Second, 100*time.Millisecond)
	require.Positive(t, grouped.Load(), "the real Worker must commit a cross-partition group")
	worker.Close()
	worker, err = Start(ctx, conn.ConnectedUrl(), service, sink)
	require.NoError(t, err)
	var count int64
	require.NoError(t, store.UnsDB().Model(&repo.UnsSample{}).Where("collection_id=?", collection).Count(&count).Error)
	require.EqualValues(t, durableCollectorPartitions, count)
	info, err := js.StreamInfo(partitionedCollectorStream)
	require.NoError(t, err)
	require.Zero(t, info.State.Msgs)
}

func TestMappedOPCUADurableBatchWritesRealSamples(t *testing.T) {
	testMappedOPCUADurableBatch(t, false, false, false)
}

func TestMappedOPCUADurableBatchPublishesRealMQTT(t *testing.T) {
	testMappedOPCUADurableBatch(t, true, false, false)
}

func TestMappedOPCUADurableBatchSurvivesMQTTDisconnect(t *testing.T) {
	testMappedOPCUADurableBatch(t, true, true, false)
}

func TestMappedOPCUAPartitionedBatchPublishesRealMQTT(t *testing.T) {
	testMappedOPCUADurableBatch(t, true, false, true)
}

func TestMappedOPCUAPartitionedBatchSurvivesMQTTDisconnect(t *testing.T) {
	testMappedOPCUADurableBatch(t, true, true, true)
}

func TestMappedOPCUADeclaredMQTTWithRecordAndSample(t *testing.T) {
	t.Setenv("TEST_DEFERRED_DECLARED", "1")
	t.Setenv("TEST_DEFERRED_RECORD", "1")
	testMappedOPCUADurableBatch(t, true, false, true)
}

func TestMappedOPCUAPartitionedSustainedMQTT(t *testing.T) {
	if os.Getenv("TEST_DEFERRED_ROUNDS") == "" {
		t.Skip("requires explicit sustained test configuration")
	}
	testMappedOPCUADurableBatch(t, true, false, true)
}

func TestMappedOPCUAPartitionedSustainedMQTTDisconnect(t *testing.T) {
	if os.Getenv("TEST_DEFERRED_ROUNDS") == "" {
		t.Skip("requires explicit sustained test configuration")
	}
	testMappedOPCUADurableBatch(t, true, true, true)
}

func testMappedOPCUADurableBatch(t *testing.T, withMQTT, disconnected, partitioned bool) {
	testStarted := time.Now()
	broker, binary := os.Getenv("TEST_SOURCE_MQTT_URL"), os.Getenv("TEST_STREAM_EXECUTOR_BINARY")
	if withMQTT && (broker == "" || binary == "") {
		t.Skip("requires a dedicated MQTT broker and current Stream executor binary")
	}
	countInputs := 2
	if withMQTT && os.Getenv("TEST_DEFERRED_TEST_COUNT") != "" {
		var err error
		countInputs, err = strconv.Atoi(os.Getenv("TEST_DEFERRED_TEST_COUNT"))
		require.NoError(t, err)
		require.GreaterOrEqual(t, countInputs, 2)
		limit := 2048
		if partitioned {
			limit = 10000
			if disconnected {
				limit = 20000
			}
		}
		require.LessOrEqual(t, countInputs, limit)
	}
	rounds := 1
	if configured := os.Getenv("TEST_DEFERRED_ROUNDS"); configured != "" {
		var err error
		rounds, err = strconv.Atoi(configured)
		require.NoError(t, err)
		require.True(t, withMQTT && partitioned)
		require.GreaterOrEqual(t, rounds, 2)
		require.LessOrEqual(t, rounds, 10)
	}
	store, dsn := testkit.NewTestDB(t)
	if configured := os.Getenv("TEST_DEFERRED_DB_CONNS"); configured != "" {
		limit, err := strconv.Atoi(configured)
		require.NoError(t, err)
		require.GreaterOrEqual(t, limit, 1)
		require.LessOrEqual(t, limit, 64)
		pool, err := store.UnsDB().DB()
		require.NoError(t, err)
		original := pool.Stats().MaxOpenConnections
		t.Logf("database connection limit: %d -> %d", original, limit)
		pool.SetMaxOpenConns(limit)
		t.Cleanup(func() { pool.SetMaxOpenConns(original) })
	}
	ctx := contextx.WithSubject(t.Context(), contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{"uns.read": {}, "uns.write": {}, "uns.source": {}, "uns.stream.manage": {}, "uns.stream.execute": {}}})
	var phasesMu sync.Mutex
	phases := map[string]time.Duration{}
	phaseCounts := map[string]int{}
	ctx = streamexec.WithPhaseObserver(ctx, func(stage string, elapsed time.Duration, items int) {
		phasesMu.Lock()
		phases[stage] += elapsed
		phaseCounts[stage] += items
		phasesMu.Unlock()
	})
	conn, js := programTestNATS(t)
	require.NoError(t, js.DeleteStream("TEST_RAW"))
	_, err := js.AddStream(&nats.StreamConfig{Name: "TIER0_SOURCE_RAW", Subjects: []string{"tier0.raw.source.*"}, Storage: nats.FileStorage})
	require.NoError(t, err)
	_, err = js.AddConsumer("TIER0_SOURCE_RAW", &nats.ConsumerConfig{Durable: "tier0-source-raw-v1", AckPolicy: nats.AckExplicitPolicy})
	require.NoError(t, err)
	require.NoError(t, ensureDurableCollectorStream(ctx, js, 100, 1<<20))
	require.NoError(t, ensurePartitionedCollectorStream(ctx, js, 10000, 32<<20))
	sub, err := openDurableCollectorConsumer(ctx, js)
	require.NoError(t, err)
	var partitions []*nats.Subscription
	if partitioned {
		for i := range durableCollectorPartitions {
			partition, err := openPartitionedCollectorConsumer(ctx, js, i)
			require.NoError(t, err)
			partitions = append(partitions, partition)
		}
	}
	sink, err := dataingest.New(ctx, config.DataIngestConf{Enabled: true}, dsn)
	require.NoError(t, err)
	defer sink.Close()
	require.NoError(t, repo.ConfigureResourceEventPublisher(store.UnsDB(), func(context.Context, string, string, []byte) error { return nil }))
	var service *sourcestream.Service
	if withMQTT {
		slots := 1
		if partitioned {
			slots = 8
			if configured := os.Getenv("TEST_DEFERRED_SLOTS"); configured != "" {
				var err error
				slots, err = strconv.Atoi(configured)
				require.NoError(t, err)
				require.GreaterOrEqual(t, slots, 1)
				require.LessOrEqual(t, slots, 64)
			}
		}
		service = sourcestream.New(sourceprotocol.New(), streamexecutor.NewLocal(binary, slots), "")
	} else {
		service = sourcestream.New(nil, durableTestExecutor{}, "")
	}
	defer service.Close()
	service.SetProgramUNS(nil, sink)
	service.SetAsyncReady(func() bool { return true })
	service.SetWatchState(func(sourcestream.WatchQuery) string { return "ready" })
	require.NoError(t, service.StartProgramExecutions(ctx))
	point := "opcua:ns=2;s=temp"
	refs := []string{point}
	nodes := []string{"ns=2;s=temp"}
	if configured := os.Getenv("TEST_DEFERRED_RESOURCES"); configured != "" {
		resourceCount, err := strconv.Atoi(configured)
		require.NoError(t, err)
		require.GreaterOrEqual(t, resourceCount, 1)
		require.LessOrEqual(t, resourceCount, 10000)
		for i := 1; i < resourceCount; i++ {
			node := fmt.Sprintf("ns=2;s=p%d", i)
			nodes = append(nodes, node)
			refs = append(refs, "opcua:"+node)
		}
	}
	sourceDef := sourcestream.SourceDefinition{Name: "durable input", Protocol: sourcestream.OPCUA, Endpoint: "opc.tcp://127.0.0.1:4840", RuntimeLocation: "local", OPCUA: &sourcestream.OPCUAOptions{SecurityMode: "None", SecurityPolicy: "None", SamplingIntervalMs: 100, NodeIDs: nodes}}
	document, err := json.Marshal(sourceDef)
	require.NoError(t, err)
	resourceList := make([]sourcestream.NativeResource, len(refs))
	for i, ref := range refs {
		resourceList[i] = sourcestream.NativeResource{ID: ref, Models: []sourcestream.AccessModel{sourcestream.Publish, sourcestream.Subscribe, sourcestream.RequestReply}, Metadata: map[string]any{"nodeClass": 2}}
	}
	resources, err := json.Marshal(resourceList)
	require.NoError(t, err)
	source := programFixtureSource(t, store, repo.Source{ID: 8101, Name: sourceDef.Name, Protocol: "opcua", Document: string(document), Resources: string(resources)})
	collectionDef := unsmeta.Document{Name: "durable samples", RecordSchema: &unsmeta.Schema{Type: "object"}, SampleSchema: &unsmeta.Schema{Type: "object"}}
	if os.Getenv("TEST_DEFERRED_RECORD") == "1" {
		collectionDef.SampleSchemaMode = unsmeta.RecordSampleSchemaMode
	}
	pair, err := unsmeta.New().CreateCollection(ctx, "", collectionDef)
	require.NoError(t, err)
	collection := pair["collection"].(repo.UnsMeta).ID
	mirror := os.Getenv("TEST_DEFERRED_MIRROR") == "1"
	require.NoError(t, store.UnsDB().Create(&repo.UnsRecord{CollectionID: collection, ID: "point", Data: []byte(`{}`), Revision: 1, CreatedAt: 1, UpdatedAt: 1}).Error)
	pointID := func(i int) string { return fmt.Sprintf("%02x%062x", i%durableCollectorPartitions, i) }
	if partitioned {
		records := make([]repo.UnsRecord, countInputs)
		for i := range records {
			records[i] = repo.UnsRecord{CollectionID: collection, ID: pointID(i), Data: []byte(`{}`), Revision: 1, CreatedAt: 1, UpdatedAt: 1}
		}
		require.NoError(t, store.UnsDB().CreateInBatches(records, 500).Error)
	}
	if mirror {
		db := store.UnsDB()
		require.NoError(t, repo.SaveGlobalStorage(db, repo.GlobalStoragePolicy{ID: "edge", Mode: "both", CenterID: "test-center", Revision: 1}))
		require.NoError(t, repo.SaveStorageSyncScope(db, repo.StorageSyncScope{ID: "edge", Mode: "selected", CollectionIDs: []string{collection}, Revision: 1}))
	}
	code := fmt.Sprintf(`module.exports=api=>{const source=api.sources.use('sensor');const target=api.uns.use({collectionId:%q,access:'write'});api.stream.onMessage({id:'collect',source,resourceRefs:[%q]},async ctx=>{await target.write({recordId:'point',sample:{value:ctx.input.value},time:ctx.input.time});});};`, collection, point)
	def := sourcestream.StreamDefinition{Name: "durable sample stream", Model: sourcestream.ProgramAccess, Script: sourcestream.ScriptDefinition{Code: code, TimeoutMs: 1000}, ProgramSources: []sourcestream.ProgramSourceBinding{{Alias: "sensor", SourceID: "8101", ConfigRevision: source.ConfigRevision, Resources: refs}}}
	var received chan []byte
	var receivedAll chan time.Time
	var receivedCount atomic.Int64
	var stalledConnections chan net.Conn
	if withMQTT {
		topic := "tier0-durable-test/" + uuid.NewString()
		if !disconnected {
			observer := mqtt.NewClient(mqtt.NewClientOptions().AddBroker(broker).SetClientID("durable-observer-" + uuid.NewString()))
			token := observer.Connect()
			require.True(t, token.WaitTimeout(5*time.Second))
			require.NoError(t, token.Error())
			defer observer.Disconnect(100)
			received = make(chan []byte, countInputs*rounds+1)
			receivedAll = make(chan time.Time, 1)
			token = observer.Subscribe(topic, 0, func(_ mqtt.Client, message mqtt.Message) {
				arrived := time.Now()
				if receivedCount.Add(1) == int64(countInputs*rounds) {
					receivedAll <- arrived
				}
				received <- append([]byte(nil), message.Payload()...)
			})
			require.True(t, token.WaitTimeout(5*time.Second))
			require.NoError(t, token.Error())
		}
		endpoint := strings.Replace(broker, "tcp://", "mqtt://", 1)
		if disconnected {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			stalledConnections = make(chan net.Conn, 1)
			acceptDone := make(chan struct{})
			defer func() {
				_ = listener.Close()
				<-acceptDone
				select {
				case connection := <-stalledConnections:
					_ = connection.Close()
				default:
				}
			}()
			go func() {
				defer close(acceptDone)
				connection, err := listener.Accept()
				if err == nil {
					stalledConnections <- connection
				}
			}()
			endpoint = "mqtt://" + listener.Addr().String()
		}
		outputDef := sourcestream.SourceDefinition{Name: "durable mqtt output", Protocol: sourcestream.MQTT, Endpoint: endpoint, RuntimeLocation: "local", MQTT: &sourcestream.MQTTOptions{ClientID: "durable-output-" + uuid.NewString(), AsyncPublish: true, PublishTopics: []string{topic}}}
		outputDocument, err := json.Marshal(outputDef)
		require.NoError(t, err)
		outputResources, err := json.Marshal([]sourcestream.NativeResource{{ID: "mqtt:" + topic, Models: []sourcestream.AccessModel{sourcestream.Subscribe}}})
		require.NoError(t, err)
		if os.Getenv("TEST_DEFERRED_DECLARED") == "1" {
			outputResources = []byte(`[]`)
		}
		output := programFixtureSource(t, store, repo.Source{ID: 8102, Name: outputDef.Name, Protocol: "mqtt", Document: string(outputDocument), Resources: string(outputResources)})
		def.Script.Code = fmt.Sprintf(`module.exports=api=>{const source=api.sources.use('sensor');const mqtt=api.sources.use('mqttout');const target=api.uns.use({collectionId:%q,access:'write'});api.stream.onMessage({id:'collect',source,resourceRefs:[%q]},async ctx=>{const p=ctx.input;await target.write({recordId:'point',sample:{value:p.value},time:p.time});await mqtt.publish(%q,{value:p.value});});};`, collection, point, "mqtt:"+topic)
		def.ProgramSources = append(def.ProgramSources, sourcestream.ProgramSourceBinding{Alias: "mqttout", SourceID: "8102", ConfigRevision: output.ConfigRevision, Resources: []string{"mqtt:" + topic}})
	}
	if len(refs) > 1 {
		def.Script.Code = strings.Replace(def.Script.Code, fmt.Sprintf(",resourceRefs:[%q]", point), "", 1)
	}
	if partitioned {
		def.Script.Code = strings.Replace(def.Script.Code, "recordId:'point'", "recordId:p.recordId", 1)
		def.ProgramSources[0].Acquisition = map[string]json.RawMessage{"pointIdentity": json.RawMessage(`true`), "namespaceUris": json.RawMessage(`{"2":"urn:test"}`)}
	}
	if os.Getenv("TEST_DEFERRED_RECORD") == "1" {
		require.True(t, withMQTT && partitioned)
		def.Script.Code = strings.Replace(def.Script.Code, "sample:{value:p.value}", "mode:'upsert',record:{name:p.recordId,sampleSchema:p.sampleSchema},sample:{value:p.value}", 1)
	}
	view, err := service.SaveStream(ctx, 0, 0, def)
	require.NoError(t, err)
	_, err = service.Deploy(ctx, view["id"].(int64), view["revision"].(int64), 0, 0)
	require.NoError(t, err)
	require.NoError(t, service.ActivateReadyProgramV2(ctx))
	plans, err := service.WatchPlans(ctx)
	require.NoError(t, err)
	require.Len(t, plans, 1)
	if len(refs) > 1 {
		require.NotNil(t, plans[0].Entry)
		require.Len(t, plans[0].Entry.ResourceRefs, len(refs))
	}
	require.Positive(t, sourcestream.BatchCollectorInputBudget(plans[0]))
	supported, err := sourcestream.CollectorBatchStorageSupported(ctx, plans[0])
	require.NoError(t, err)
	require.True(t, supported)
	if partitioned {
		require.True(t, sourcestream.CanPartitionCollectorPlan(plans[0]))
	}
	worker := &Worker{connection: conn, ingressJS: js, durableSamples: sub, partitionedSamples: partitions, service: service, sink: sink, policy: messagePolicy{maxAge: time.Hour}}
	processCollector := collectorAdmission(ctx, worker.processCollectorBatch)
	if rounds > 1 {
		pool, err := store.UnsDB().DB()
		require.NoError(t, err)
		initialPool := pool.Stats()
		reportPhases := func() {
			currentPool := pool.Stats()
			t.Logf("database_pool max_open=%d open=%d in_use=%d wait_count=%d wait_duration=%s", currentPool.MaxOpenConnections, currentPool.OpenConnections, currentPool.InUse, currentPool.WaitCount-initialPool.WaitCount, currentPool.WaitDuration-initialPool.WaitDuration)
			phasesMu.Lock()
			defer phasesMu.Unlock()
			for _, stage := range []string{"collector-batch-plan", "collector-plan-version", "collector-plan-version-read", "collector-plan-stream-read", "collector-plan-deployment-read", "collector-plan-version-resolve", "collector-plan-version-manifest", "collector-plan-resources", "collector-plan-sources", "collector-plan-authority", "collector-batch-execute", "executor-exchange", "collector-batch-transaction", "collector-batch-guard", "collector-batch-prepare-storage", "collector-batch-insert-samples", "collector-fleet-binding", "collector-fleet-sample-copy", "collector-sample-copy-success", "collector-sample-copy-fallback", "collector-fleet-backfill-insert", "collector-batch-wait-start", "collector-batch-wait-commit", "collector-batch-enqueue-events", "collector-batch-freeze-events", "collector-batch-wait-publish", "collector-batch-publish", "notification-confirm", "deferred-mqtt-group", "deferred-mqtt-prepare", "deferred-mqtt-dispatch", "deferred-auth-candidate"} {
				t.Logf("phase=%s items=%d total=%s", stage, phaseCounts[stage], phases[stage])
			}
		}
		testSustainedPartitionedCollector(t, ctx, worker, plans, source, partitions, store.UnsDB(), collection, refs, countInputs, rounds, mirror, received, receivedAll, reportPhases)
		if disconnected {
			select {
			case connection := <-stalledConnections:
				require.NoError(t, connection.Close())
			case <-time.After(10 * time.Second):
				t.Fatal("MQTT connection was not attempted")
			}
		}
		return
	}
	now := time.Now().UnixMilli()
	inputs := make([]sourcestream.SourceInput, countInputs)
	for i := range inputs {
		data := map[string]any{"value": i + 1, "time": now + int64(i)}
		if os.Getenv("TEST_DEFERRED_RECORD") == "1" {
			data["sampleSchema"] = map[string]any{"type": "object", "properties": map[string]any{"value": map[string]any{"type": "number"}}}
		}
		if partitioned {
			data["recordId"] = pointID(i)
			data["time"] = now
		}
		inputs[i] = sourcestream.SourceInput{ResourceRef: refs[i%len(refs)], ReceivedAt: now + int64(i), Data: data}
	}
	t.Logf("fixture setup elapsed=%s", time.Since(testStarted))
	ingressStarted := time.Now()
	accepted, err := worker.publishMappedInputs(ctx, service.NewSourceInputMatcher(), source.ID, source.ConfigRevision, plans, inputs, func(int64) {})
	t.Logf("ingress enqueue elapsed=%s", time.Since(ingressStarted))
	require.NoError(t, err)
	require.Equal(t, len(inputs), accepted)
	var messages []*nats.Msg
	started := time.Now()
	if partitioned {
		partitionCount := min(countInputs, durableCollectorPartitions)
		messages = make([]*nats.Msg, partitionCount)
		done := make(chan error, partitionCount)
		for i := range partitionCount {
			go func(i int) {
				remaining := (countInputs + durableCollectorPartitions - 1 - i) / durableCollectorPartitions
				for remaining > 0 {
					batch, err := partitions[i].Fetch(1, nats.MaxWait(2*time.Second))
					if err != nil {
						done <- err
						return
					}
					if messages[i] == nil {
						messages[i] = batch[0]
					}
					envelope, err := decodePartitionedCollectorBatch(batch[0], i)
					if err == nil {
						err = consumePartitionedCollectorMessage(ctx, batch[0], i, processCollector)
					}
					if err != nil {
						done <- err
						return
					}
					remaining -= len(envelope.Members)
				}
				if remaining != 0 {
					done <- fmt.Errorf("partition %d consumed too many members", i)
					return
				}
				done <- nil
			}(i)
		}
		for range partitionCount {
			require.NoError(t, <-done)
		}
	} else {
		messages, err = sub.Fetch(1, nats.MaxWait(2*time.Second))
		require.NoError(t, err)
		require.NoError(t, consumeDurableCollectorMessage(ctx, messages[0], processCollector))
	}
	commitElapsed := time.Since(started)
	var count int64
	require.NoError(t, store.UnsDB().Model(&repo.UnsSample{}).Where("collection_id=?", collection).Count(&count).Error)
	require.EqualValues(t, countInputs, count)
	if mirror {
		var matched int64
		err := store.UnsDB().Raw(`SELECT count(*) FROM public.uns_sample s
			JOIN public.uns_collection_storage_sample_backfill b
			ON b.collection_id=s.collection_id AND b.record_id=s.record_id AND b.sample_time=s.time
			WHERE s.collection_id=? AND s.edge_retention_generation::text=b.xmin::text`, collection).Scan(&matched).Error
		require.NoError(t, err)
		require.EqualValues(t, countInputs, matched, "each Sample and Fleet intent must commit in the same transaction")
	}
	if partitioned {
		var points int64
		require.NoError(t, store.UnsDB().Model(&repo.UnsSample{}).Where("collection_id=?", collection).Distinct("record_id").Count(&points).Error)
		require.EqualValues(t, countInputs, points)
	}
	t.Logf("%d sample inputs committed in %s", countInputs, commitElapsed)
	phasesMu.Lock()
	for _, stage := range []string{"collector-batch-fingerprint", "collector-batch-precheck", "collector-batch-plan", "collector-batch-execute", "collector-batch-prepare-writes", "collector-batch-transaction", "collector-batch-wait-start", "collector-batch-guard", "collector-batch-reserve", "collector-batch-prepare-storage", "collector-batch-lock-records", "collector-batch-check-parents", "collector-batch-insert-samples", "collector-batch-fleet-intent", "collector-fleet-binding", "collector-fleet-mark-samples", "collector-batch-enqueue-events", "collector-batch-freeze-events", "collector-batch-wait-commit", "collector-batch-publish", "deferred-mqtt-group"} {
		t.Logf("phase=%s items=%d total=%s", stage, phaseCounts[stage], phases[stage])
	}
	phasesMu.Unlock()
	if disconnected {
		select {
		case connection := <-stalledConnections:
			defer connection.Close()
		case <-time.After(10 * time.Second):
			t.Fatal("MQTT connection was not attempted")
		}
	}
	if withMQTT && !disconnected {
		values := map[float64]bool{}
		for range countInputs {
			select {
			case payload := <-received:
				var message map[string]any
				require.NoError(t, json.Unmarshal(payload, &message))
				value, ok := message["value"].(float64)
				require.True(t, ok)
				values[value] = true
			case <-time.After(10 * time.Second):
				t.Fatal("MQTT message not received")
			}
		}
		require.Len(t, values, countInputs)
		for i := 1; i <= countInputs; i++ {
			require.True(t, values[float64(i)])
		}
		arrived := <-receivedAll
		t.Logf("%d sample inputs committed in %s; all MQTT messages received in %s", countInputs, commitElapsed, arrived.Sub(started))
		phasesMu.Lock()
		for _, stage := range []string{"collector-batch-execute", "collector-batch-transaction", "deferred-mqtt-authorize", "deferred-mqtt-group", "deferred-auth-stream", "deferred-auth-version", "deferred-auth-bindings", "deferred-auth-sources", "deferred-auth-candidate", "deferred-auth-connection", "deferred-mqtt-enqueue"} {
			t.Logf("phase=%s items=%d total=%s", stage, phaseCounts[stage], phases[stage])
		}
		phasesMu.Unlock()
		batch, err := decodeDurableCollectorBatch(messages[0])
		replayCtx := ctx
		if partitioned {
			batch, err = decodePartitionedCollectorBatch(messages[0], 0)
			replayCtx = sourcestream.WithPartitionedCollector(ctx)
		}
		require.NoError(t, err)
		require.NoError(t, worker.processCollectorBatch(replayCtx, batch))
		select {
		case <-received:
			t.Fatal("batch replay published MQTT again")
		case <-time.After(250 * time.Millisecond):
		}
	}
	stream := durableCollectorStream
	if partitioned {
		stream = partitionedCollectorStream
	}
	info, err := js.StreamInfo(stream)
	require.NoError(t, err)
	require.Zero(t, info.State.Msgs)
}

func testSustainedPartitionedCollector(t *testing.T, parent context.Context, worker *Worker, plans []sourcestream.ExecutionPlan, source repo.Source, partitions []*nats.Subscription, db *gorm.DB, collection string, refs []string, count, rounds int, mirror bool, received <-chan []byte, receivedAll <-chan time.Time, reportPhases func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(parent)
	gate := newCollectorAdmission(ctx)
	if configured := os.Getenv("TEST_DEFERRED_ADMISSION_LIMIT"); configured != "" {
		limit, err := strconv.Atoi(configured)
		require.NoError(t, err)
		require.GreaterOrEqual(t, limit, 1)
		require.LessOrEqual(t, limit, durableCollectorPartitions)
		gate = make(chan struct{}, limit)
	}
	processCollector := collectorAdmissionWithGate(gate, worker.processCollectorBatch)
	var lookahead collectorStoredReader
	var groupCount, groupSuccess atomic.Int64
	var lostAckInjected atomic.Bool
	lostAck := fmt.Errorf("simulated acknowledgement loss after group commit")
	var processGroup func(context.Context, []collectorEnvelope) error
	if os.Getenv("TEST_DEFERRED_GROUP") == "1" {
		modern, err := jetstream.New(worker.connection)
		require.NoError(t, err)
		lookahead, err = modern.Stream(ctx, partitionedCollectorStream)
		require.NoError(t, err)
		processGroup = func(ctx context.Context, batches []collectorEnvelope) error {
			groupCount.Add(1)
			err := runCollectorAdmission(ctx, gate, func() error { return worker.processCollectorGroup(ctx, batches) })
			if err == nil {
				groupSuccess.Add(1)
				if os.Getenv("TEST_DEFERRED_LOST_ACK") == "1" && lostAckInjected.CompareAndSwap(false, true) {
					return lostAck
				}
			}
			return err
		}
	}
	var cross *crossPartitionCollector
	var crossDone chan struct{}
	if os.Getenv("TEST_DEFERRED_CROSS_PARTITION") == "1" {
		require.NotNil(t, processGroup)
		cross = newCrossPartitionCollector(ctx, cap(gate), processCollector, processGroup)
		crossDone = make(chan struct{})
		go func() { cross.run(ctx); close(crossDone) }()
	}
	delay := time.Duration(0)
	if configured := os.Getenv("TEST_DEFERRED_START_DELAY_MS"); configured != "" {
		ms, err := strconv.Atoi(configured)
		require.NoError(t, err)
		require.GreaterOrEqual(t, ms, 0)
		require.LessOrEqual(t, ms, 10000)
		delay = time.Duration(ms) * time.Millisecond
	}
	var workers sync.WaitGroup
	defer func() {
		cancel()
		workers.Wait()
		if crossDone != nil {
			<-crossDone
		}
	}()
	var committed atomic.Int64
	workerErrors := make(chan error, len(partitions))
	for partition, sub := range partitions {
		workers.Add(1)
		go func(partition int, sub *nats.Subscription) {
			defer workers.Done()
			if delay > 0 {
				timer := time.NewTimer(delay)
				select {
				case <-timer.C:
				case <-ctx.Done():
					timer.Stop()
					return
				}
			}
			remaining := rounds * ((count + durableCollectorPartitions - 1 - partition) / durableCollectorPartitions)
			knownCommitted := make(map[string][32]byte)
			partitionProcess := processCollector
			if cross != nil {
				partitionProcess = func(ctx context.Context, batch collectorEnvelope) error {
					return cross.submit(ctx, partition, batch)
				}
			}
			for remaining > 0 && ctx.Err() == nil {
				messages, err := sub.Fetch(1, nats.MaxWait(time.Second))
				if err == nats.ErrTimeout {
					continue
				}
				if err != nil {
					workerErrors <- err
					return
				}
				batch, err := decodePartitionedCollectorBatch(messages[0], partition)
				if err == nil {
					err = consumePartitionedCollectorMessageWithLookahead(ctx, messages[0], partition, lookahead, knownCommitted, partitionProcess, processGroup)
				}
				if errors.Is(err, lostAck) {
					continue
				}
				if err != nil {
					workerErrors <- err
					return
				}
				remaining -= len(batch.Members)
				committed.Add(int64(len(batch.Members)))
			}
			if remaining != 0 && ctx.Err() == nil {
				workerErrors <- fmt.Errorf("partition %d has unexpected count %d", partition, remaining)
			}
		}(partition, sub)
	}
	matcher := worker.service.NewSourceInputMatcher()
	started := time.Now()
	stamp := started.UnixMilli()
	type inputWindow struct {
		inputs []sourcestream.SourceInput
	}
	windows := make(chan inputWindow, rounds)
	senderDone := make(chan error, 1)
	senderStopped := make(chan struct{})
	var accepted atomic.Int64
	go func() {
		defer close(senderStopped)
		finished := fmt.Errorf("test source finished")
		watch := func(watchCtx context.Context, emit func(sourcestream.SourceInput) error) error {
			for {
				select {
				case <-watchCtx.Done():
					return watchCtx.Err()
				case window, ok := <-windows:
					if !ok {
						return finished
					}
					for _, input := range window.inputs {
						if err := emit(input); err != nil {
							return err
						}
					}
				}
			}
		}
		persist := func(inputs []sourcestream.SourceInput) (int, error) {
			n, err := worker.publishMappedInputs(ctx, matcher, source.ID, source.ConfigRevision, plans, inputs, func(int64) {})
			if err != nil {
				return n, err
			}
			if n != len(inputs) {
				return n, fmt.Errorf("accepted %d of %d", n, len(inputs))
			}
			accepted.Add(int64(n))
			info, err := worker.ingressJS.StreamInfo(partitionedCollectorStream)
			if err != nil {
				return n, err
			}
			t.Logf("ingress_window=%d elapsed=%s oldest_delay=%s accepted=%d committed=%d raw_batches=%d mqtt_observed=%d", len(inputs), time.Since(started), time.Since(time.UnixMilli(inputs[0].ReceivedAt)), accepted.Load(), committed.Load(), info.State.Msgs, len(received))
			return n, nil
		}
		err := watchMappedWindows(ctx, watch, persist, collectorIngressWindow(plans))
		if err == finished {
			err = nil
		}
		senderDone <- err
	}()
	defer func() { cancel(); <-senderStopped }()
	chunks := 1
	if configured := os.Getenv("TEST_DEFERRED_CHUNKS"); configured != "" {
		var err error
		chunks, err = strconv.Atoi(configured)
		require.NoError(t, err)
		require.GreaterOrEqual(t, chunks, 1)
		require.LessOrEqual(t, chunks, min(100, count))
	}
	for round := range rounds {
		target := started.Add(time.Duration(round) * time.Second)
		if wait := time.Until(target); wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				t.Fatal(ctx.Err())
			}
		}
		generated := time.Now()
		inputs := make([]sourcestream.SourceInput, count)
		for i := range inputs {
			identity := fmt.Sprintf("%02x%062x", i%durableCollectorPartitions, i)
			at := stamp + int64(round)*1000
			data := map[string]any{"recordId": identity, "value": round*count + i + 1, "time": at}
			if os.Getenv("TEST_DEFERRED_RECORD") == "1" {
				data["sampleSchema"] = map[string]any{"type": "object", "properties": map[string]any{"value": map[string]any{"type": "number"}}}
			}
			inputs[i] = sourcestream.SourceInput{ResourceRef: refs[i%len(refs)], ReceivedAt: at, Data: data}
		}
		for chunk := range chunks {
			chunkTarget := target.Add(time.Duration(chunk) * time.Second / time.Duration(chunks))
			if wait := time.Until(chunkTarget); wait > 0 {
				timer := time.NewTimer(wait)
				select {
				case <-timer.C:
				case <-ctx.Done():
					timer.Stop()
					t.Fatal(ctx.Err())
				}
			}
			start, end := chunk*count/chunks, (chunk+1)*count/chunks
			windows <- inputWindow{inputs: inputs[start:end]}
		}
		t.Logf("generated_round=%d schedule_delay=%s generated=%d accepted=%d pending_source_windows=%d committed=%d mqtt_observed=%d", round+1, generated.Sub(target), (round+1)*count, accepted.Load(), len(windows), committed.Load(), len(received))
		select {
		case err := <-workerErrors:
			require.NoError(t, err)
		default:
		}
	}
	close(windows)
	require.NoError(t, <-senderDone)
	deadline := time.NewTimer(45 * time.Second)
	defer deadline.Stop()
	done := make(chan struct{})
	go func() { workers.Wait(); close(done) }()
	select {
	case <-done:
	case err := <-workerErrors:
		require.NoError(t, err)
	case <-deadline.C:
		t.Fatal("partition consumers did not drain")
	}
	select {
	case err := <-workerErrors:
		require.NoError(t, err)
	default:
	}
	require.EqualValues(t, count*rounds, committed.Load())
	if lookahead != nil {
		t.Logf("group attempts=%d successes=%d", groupCount.Load(), groupSuccess.Load())
		if os.Getenv("TEST_DEFERRED_REQUIRE_GROUP") == "1" {
			require.Positive(t, groupSuccess.Load(), "the test must commit grouped processing")
		}
		if os.Getenv("TEST_DEFERRED_LOST_ACK") == "1" {
			require.True(t, lostAckInjected.Load(), "the test must exercise acknowledgement loss after commit")
		}
	}
	consumedAt := time.Now()
	arrived := consumedAt
	if receivedAll != nil {
		select {
		case arrived = <-receivedAll:
		case <-time.After(20 * time.Second):
			t.Fatal("MQTT messages did not drain")
		}
	}
	reportPhases()
	if received != nil {
		seen := make(map[int]bool, count*rounds)
		lastRound := make(map[int]int, count)
		for range count * rounds {
			var payload map[string]any
			require.NoError(t, json.Unmarshal(<-received, &payload))
			value, ok := payload["value"].(float64)
			require.True(t, ok)
			id := int(value)
			require.GreaterOrEqual(t, id, 1)
			require.LessOrEqual(t, id, count*rounds)
			pointID, round := (id-1)%count, (id-1)/count+1
			require.Equal(t, lastRound[pointID]+1, round, "MQTT updates for each point must stay ordered")
			lastRound[pointID] = round
			seen[id] = true
		}
		require.Len(t, seen, count*rounds)
	}
	var stored int64
	require.NoError(t, db.Model(&repo.UnsSample{}).Where("collection_id=?", collection).Count(&stored).Error)
	require.EqualValues(t, count*rounds, stored)
	var reconciliation struct {
		Expected, Missing int64
	}
	err := db.Raw(`WITH expected AS (
		SELECT r.id, TIMESTAMPTZ 'epoch'+(?::bigint+g.round*1000)*interval '1 millisecond' AS stamp
		FROM public.uns_record r CROSS JOIN generate_series(0, ?::integer-1) AS g(round)
		WHERE r.collection_id=? AND length(r.id)=64 AND r.deleted_at IS NULL
	)
	SELECT count(*) AS expected,count(*) FILTER (WHERE s.record_id IS NULL) AS missing
	FROM expected e LEFT JOIN public.uns_sample s ON s.collection_id=? AND s.record_id=e.id AND s.time=e.stamp`, stamp, rounds, collection, collection).Scan(&reconciliation).Error
	require.NoError(t, err)
	require.EqualValues(t, count*rounds, reconciliation.Expected)
	require.Zero(t, reconciliation.Missing, "each point and second must have a Sample")
	if mirror {
		if os.Getenv("TEST_DEFERRED_EXPECT_BACKFILL_BATCH") == "1" {
			var batches int64
			require.NoError(t, db.Table("public.uns_collection_storage_sample_backfill_batch").Where("collection_id=?", collection).Count(&batches).Error)
			require.Positive(t, batches, "the test must exercise the batch recovery path")
		}
		require.NoError(t, db.Raw(`SELECT (SELECT count(*) FROM public.uns_collection_storage_sample_backfill WHERE collection_id=?) +
			(SELECT COALESCE(sum(jsonb_array_length(identities)),0) FROM public.uns_collection_storage_sample_backfill_batch WHERE collection_id=?)`, collection, collection).Scan(&stored).Error)
		require.EqualValues(t, count*rounds, stored)
		var missing int64
		err := db.Raw(`SELECT count(*) FROM public.uns_sample s
			WHERE s.collection_id=? AND NOT EXISTS (SELECT 1 FROM public.uns_collection_storage_sample_backfill b
			 WHERE b.collection_id=s.collection_id AND b.record_id=s.record_id AND b.sample_time=s.time
			 AND b.generation=s.edge_retention_generation AND b.binding_id=s.edge_storage_binding_id)
			AND NOT EXISTS (SELECT 1 FROM public.uns_collection_storage_sample_backfill_batch b
			 WHERE b.collection_id=s.collection_id AND b.generation=s.edge_retention_generation AND b.binding_id=s.edge_storage_binding_id
			 AND b.identities @> jsonb_build_array(jsonb_build_object('recordId',s.record_id,'time',(extract(epoch FROM s.time)*1000)::bigint)))`, collection).Scan(&missing).Error
		require.NoError(t, err)
		require.Zero(t, missing, "every stored Sample must retain its matching Fleet intent")
		if os.Getenv("TEST_DEFERRED_DRAIN_BACKFILL") == "1" {
			drainCollectorBackfill(t, ctx, db, collection, count*rounds)
		}
	}
	info, err := worker.ingressJS.StreamInfo(partitionedCollectorStream)
	require.NoError(t, err)
	require.Zero(t, info.State.Msgs)
	var receipts struct {
		Batches, Inputs, RowBytes, TotalBytes int64
	}
	require.NoError(t, db.Raw(`SELECT count(*) AS batches,COALESCE(sum(input_count),0) AS inputs,
		COALESCE(sum(pg_column_size(r)),0) AS row_bytes,
		pg_total_relation_size('public.uns_stream_batch_receipt') AS total_bytes
		FROM public.uns_stream_batch_receipt r WHERE batch_id LIKE 'raw2.%'`).Scan(&receipts).Error)
	require.EqualValues(t, count*rounds, receipts.Inputs)
	t.Logf("durable_receipts batches=%d inputs=%d row_bytes=%d total_relation_bytes=%d", receipts.Batches, receipts.Inputs, receipts.RowBytes, receipts.TotalBytes)
	if os.Getenv("TEST_DEFERRED_COMPACT") == "1" {
		var batch struct {
			BatchID, EntryID    string
			StreamID, VersionID int64
			Fingerprint         []byte
		}
		require.NoError(t, db.Raw(`SELECT batch_id,entry_id,stream_id,version_id,fingerprint FROM public.uns_stream_batch_receipt WHERE batch_id LIKE 'raw2.%' LIMIT 1`).Scan(&batch).Error)
		require.NotEmpty(t, batch.BatchID)
		_, err := repo.NewSourceStreamRepo(db).PruneStreamDiagnostics(ctx, time.Now().Add(48*time.Hour), 1000, 0)
		require.NoError(t, err)
		var compacted struct{ Batches, Inputs, RowBytes, TotalBytes int64 }
		require.NoError(t, db.Raw(`SELECT count(*) AS batches,COALESCE(sum(input_count),0) AS inputs,
			COALESCE(sum(pg_column_size(r)),0) AS row_bytes,pg_total_relation_size('public.uns_stream_batch_receipt') AS total_bytes
			FROM public.uns_stream_batch_receipt r WHERE batch_id LIKE 'raw2.%'`).Scan(&compacted).Error)
		require.Equal(t, receipts.Batches, compacted.Batches)
		require.Zero(t, compacted.Inputs)
		key := repo.ProgramSourceBatchKey{StreamID: batch.StreamID, VersionID: batch.VersionID, EntryID: batch.EntryID, BatchID: batch.BatchID}
		committed, err := repo.ProgramSourceBatchCommitted(ctx, key, hex.EncodeToString(batch.Fingerprint))
		require.NoError(t, err)
		require.True(t, committed)
		t.Logf("compacted_receipts batches=%d inputs=%d row_bytes=%d total_relation_bytes=%d", compacted.Batches, compacted.Inputs, compacted.RowBytes, compacted.TotalBytes)
	}
	if receivedAll != nil {
		t.Logf("%d points x %d rounds consumed in %s; MQTT observed in %s; verification completed in %s", count, rounds, consumedAt.Sub(started), arrived.Sub(started), time.Since(consumedAt))
	} else {
		t.Logf("%d points x %d rounds consumed in %s while MQTT was unavailable; verification completed in %s", count, rounds, consumedAt.Sub(started), time.Since(consumedAt))
	}
}

func drainCollectorBackfill(t *testing.T, ctx context.Context, db *gorm.DB, collection string, expected int) {
	t.Helper()
	var revision int64
	require.NoError(t, db.Raw(`SELECT revision FROM public.uns_meta WHERE id=?`, collection).Scan(&revision).Error)
	require.NoError(t, db.Create(&repo.StorageCollectionMapping{CollectionID: collection, CenterID: "test-center", TargetCollectionID: "drain-target", SourceRevision: revision, TargetRevision: 1}).Error)
	start := time.Now()
	staged, idle := 0, 0
	for {
		binding, err := repo.NextCollectionSampleBackfillBinding(ctx)
		require.NoError(t, err)
		if binding.ID == "" {
			break
		}
		count := 0
		if binding.HasMarkers {
			count, err = unsmeta.StageCollectionStorageBackfillWindow(ctx, binding.ID, repo.MaxCollectionSampleBackfillRows, 8*1024*1024)
			require.NoError(t, err)
		}
		if count == 0 && binding.HasBatches {
			count, err = unsmeta.StageCollectionStorageBackfillBatchWindow(ctx, binding.ID, repo.MaxCollectionSampleBackfillRows, 8*1024*1024)
			require.NoError(t, err)
		}
		staged += count
		if count == 0 {
			idle++
		} else {
			idle = 0
		}
		require.Less(t, idle, 128, "backfill must make progress after mapping is available")
	}
	stageElapsed := time.Since(start)
	require.Equal(t, expected, staged)
	var pages, matched int64
	require.NoError(t, db.Raw(`SELECT COALESCE(sum(p.sample_count),0) FROM public.uns_collection_storage_window_page p
		JOIN public.uns_collection_storage_window w ON w.id=p.window_id WHERE w.collection_id=?`, collection).Scan(&pages).Error)
	require.NoError(t, db.Raw(`SELECT count(*) FROM public.uns_collection_storage_window w
		JOIN public.uns_collection_storage_window_page p ON p.window_id=w.id
		CROSS JOIN LATERAL jsonb_to_recordset(p.payload) AS v("recordId" text,"time" bigint,sample jsonb)
		JOIN public.uns_sample s ON s.collection_id=w.collection_id AND s.record_id=v."recordId"
		AND s.time=TIMESTAMPTZ 'epoch'+v."time"*interval '1 millisecond' AND s.data=v.sample
		WHERE w.collection_id=?`, collection).Scan(&matched).Error)
	require.EqualValues(t, expected, pages)
	require.EqualValues(t, expected, matched)
	t.Logf("Fleet backfill staged=%d stage_duration=%s validation_duration=%s", staged, stageElapsed, time.Since(start)-stageElapsed)
}
