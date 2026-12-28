package sourcestreamworker_test

// 专属离线 KVM 压测：真实 MQTT/JetStream/PG/隔离执行器，逐 Stream 对账并验证 RAW 重投。
// 普通测试默认跳过；预编译 test binary 和 executor 后运行，测量期间不启动 Go 编译器。
import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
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
	"backend/internal/infra/sourcestreamworker"
	"backend/internal/infra/streamexecutor"
	"backend/internal/repo"
	"backend/internal/streamexec"
	"backend/internal/testkit"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type capacityPoint struct {
	Seconds    float64 `json:"seconds"`
	Sent       int64   `json:"sentSamples"`
	Stored     int64   `json:"storedSamples"`
	Pending    uint64  `json:"rawPending"`
	AckPending int     `json:"rawAckPending"`
}

func capacityInt(t *testing.T, key string, fallback, low, high int) int {
	t.Helper()
	if os.Getenv(key) == "" {
		return fallback
	}
	n, err := strconv.Atoi(os.Getenv(key))
	require.NoError(t, err, key)
	require.GreaterOrEqual(t, n, low, key)
	require.LessOrEqual(t, n, high, key)
	return n
}

func capacityExecutor(t *testing.T, ctx context.Context) streamexecutor.Executor {
	t.Helper()
	binary := os.Getenv("CAPACITY_EXECUTOR")
	if binary == "" {
		binary = os.Getenv("TEST_STREAM_EXECUTOR_BINARY")
	}
	require.True(t, filepath.IsAbs(binary), "CAPACITY_EXECUTOR must be a prebuilt absolute path")
	slots := capacityInt(t, "CAPACITY_EXECUTOR_SLOTS", 4, 1, 8)
	if os.Getenv("CAPACITY_EXECUTOR_MODE") == "local" {
		executor := streamexecutor.NewLocal(binary, slots)
		require.NoError(t, executor.Ready(ctx))
		return executor
	}
	dir, err := os.MkdirTemp("", "t0-cap-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	var sockets []string
	for i := 0; i < slots; i++ {
		socket := filepath.Join(dir, fmt.Sprintf("%d.sock", i))
		process := exec.CommandContext(ctx, binary, "-socket", socket)
		process.Stderr = os.Stderr
		require.NoError(t, process.Start())
		t.Cleanup(func() { _ = process.Process.Kill(); _ = process.Wait() })
		sockets = append(sockets, socket)
	}
	client := streamexecutor.New(strings.Join(sockets, ","))
	require.Eventually(t, func() bool { return client.Ready(ctx) == nil }, 60*time.Second, 100*time.Millisecond)
	return client
}

func TestProgramV2MQTTCapacity(t *testing.T) {
	if os.Getenv("ENTERPRISE_CAPACITY") != "1" {
		t.Skip("explicit dedicated KVM capacity run only")
	}
	rate := capacityInt(t, "CAPACITY_RATE", 8, 1, 4096)
	streams := capacityInt(t, "CAPACITY_STREAMS", 8, 1, 8)
	warmup := capacityInt(t, "CAPACITY_WARMUP", 10, 0, 30)
	seconds := capacityInt(t, "CAPACITY_SECONDS", 120, 5, 1800)
	drain := capacityInt(t, "CAPACITY_DRAIN", 90, 5, 90)
	mode := os.Getenv("CAPACITY_MODE")
	commonContract := os.Getenv("CAPACITY_COMMON_CONTRACT") == "1"
	if mode == "" {
		mode = "fixed"
	}
	require.Contains(t, []string{"fixed", "update", "checkpoint", "sample"}, mode)
	if mode == "sample" {
		require.True(t, commonContract, "use the Cloud Sample-only workload")
	}
	output := os.Getenv("CAPACITY_OUTPUT")
	require.True(t, filepath.IsAbs(output))
	store, dsn := testkit.NewTestDB(t)
	var durability []struct{ Name, Setting string }
	require.NoError(t, store.UnsDB().Raw(`SELECT name,setting FROM pg_settings
	 WHERE name IN ('fsync','full_page_writes','synchronous_commit') ORDER BY name`).Scan(&durability).Error)
	require.Len(t, durability, 3)
	for _, setting := range durability {
		require.Equal(t, "on", setting.Setting, "the capacity contract requires PostgreSQL %s=on", setting.Name)
	}
	var sqlCalls, sqlNanos atomic.Int64
	type sqlCost struct {
		SQL    string  `json:"sql"`
		Calls  int64   `json:"calls"`
		WallMs float64 `json:"wallMs"`
	}
	var profileLock sync.Mutex
	profile := map[string]*sqlCost{}
	profileSQL := os.Getenv("CAPACITY_SQL_PROFILE") == "1"
	before := func(db *gorm.DB) { db.InstanceSet("capacity-start", time.Now()) }
	after := func(db *gorm.DB) {
		if start, ok := db.InstanceGet("capacity-start"); ok {
			elapsed := time.Since(start.(time.Time))
			sqlCalls.Add(1)
			sqlNanos.Add(elapsed.Nanoseconds())
			if profileSQL {
				query := db.Statement.SQL.String()
				profileLock.Lock()
				cost := profile[query]
				if cost == nil {
					cost = &sqlCost{SQL: query}
					profile[query] = cost
				}
				cost.Calls++
				cost.WallMs += float64(elapsed.Nanoseconds()) / 1e6
				profileLock.Unlock()
			}
		}
	}
	for _, db := range []*gorm.DB{store.UnsDB()} {
		require.NoError(t, db.Callback().Query().Before("gorm:query").Register("capacity:before", before))
		require.NoError(t, db.Callback().Query().After("gorm:query").Register("capacity:after", after))
		require.NoError(t, db.Callback().Create().Before("gorm:create").Register("capacity:before", before))
		require.NoError(t, db.Callback().Create().After("gorm:create").Register("capacity:after", after))
		require.NoError(t, db.Callback().Update().Before("gorm:update").Register("capacity:before", before))
		require.NoError(t, db.Callback().Update().After("gorm:update").Register("capacity:after", after))
		require.NoError(t, db.Callback().Row().Before("gorm:row").Register("capacity:before", before))
		require.NoError(t, db.Callback().Row().After("gorm:row").Register("capacity:after", after))
		require.NoError(t, db.Callback().Raw().Before("gorm:raw").Register("capacity:before", before))
		require.NoError(t, db.Callback().Raw().After("gorm:raw").Register("capacity:after", after))
	}
	var phaseMu sync.Mutex
	phases := map[string][]float64{}
	phaseItems := map[string]map[int]int{}
	var phaseAfter atomic.Int64
	phaseAfter.Store(1<<63 - 1)
	observedCtx := streamexec.WithPhaseObserver(context.Background(), func(stage string, elapsed time.Duration, items int) {
		if time.Now().UnixNano() < phaseAfter.Load() {
			return
		}
		phaseMu.Lock()
		phases[stage] = append(phases[stage], float64(elapsed)/float64(time.Millisecond))
		if phaseItems[stage] == nil {
			phaseItems[stage] = map[int]int{}
		}
		phaseItems[stage][items]++
		phaseMu.Unlock()
	})
	ctx, cancel := context.WithCancel(observedCtx)
	defer cancel()
	ctx = contextx.WithSubject(ctx, contextx.Subject{UserID: 1, ResourceKeys: map[string]struct{}{
		"uns.read": {}, "uns.write": {}, "uns.source": {}, "uns.stream.manage": {}, "uns.stream.execute": {},
	}})
	executor := capacityExecutor(t, ctx)
	sink, err := dataingest.New(ctx, config.DataIngestConf{Enabled: true}, dsn)
	require.NoError(t, err)
	t.Cleanup(sink.Close)
	runtime := sourceprotocol.New()
	service := sourcestream.New(runtime, capacityObservedExecutor(t, executor, output), base64.StdEncoding.EncodeToString(make([]byte, 32)))
	t.Cleanup(service.Close)
	service.SetProgramUNS(nil, sink)
	require.NoError(t, service.StartProgramExecutions(ctx))
	worker, err := sourcestreamworker.Start(ctx, os.Getenv("TEST_SOURCE_NATS_URL"), service, sink)
	require.NoError(t, err)
	t.Cleanup(worker.Close)
	service.SetAsyncReady(worker.Ready)
	service.SetWatchState(worker.WatchState)
	connection, err := nats.Connect(os.Getenv("TEST_SOURCE_NATS_URL"))
	require.NoError(t, err)
	t.Cleanup(connection.Close)
	js, err := connection.JetStream()
	require.NoError(t, err)
	info, err := js.StreamInfo("TIER0_SOURCE_RAW")
	require.NoError(t, err)
	require.Zero(t, info.State.Msgs, "fresh dedicated NATS only; never purge shared queues")
	broker := os.Getenv("TEST_SOURCE_MQTT_URL")
	prefix := "tier0-capacity/" + uuid.NewString()
	resource := "mqtt:" + prefix
	source, err := service.CreateSource(ctx, sourcestream.SourceDefinition{Name: "capacity", Protocol: sourcestream.MQTT,
		Endpoint: strings.Replace(broker, "tcp://", "mqtt://", 1), RuntimeLocation: "local",
		MQTT: &sourcestream.MQTTConnection{ClientID: uuid.NewString(), QoS: 1, TopicFilters: []string{prefix}}}, 0)
	require.NoError(t, err)
	sourceID := source["id"].(int64)
	_, err = testkit.SetLegacySourceState(ctx, service, sourceID, source["revision"].(int64), "enabled")
	require.NoError(t, err)
	_, err = service.Probe(ctx, sourceID, nil, 5000)
	require.NoError(t, err)
	_, err = service.Discover(ctx, sourceID, 2, "")
	require.NoError(t, err)
	schema := &unsmeta.Schema{Type: "object"}
	if commonContract {
		schema.Properties = map[string]unsmeta.Schema{"value": {Type: "number"}, "seq": {Type: "number"}}
		schema.Required = []string{"value", "seq"}
	}
	var collections []string
	var streamIDs []int64
	for i := 0; i < streams; i++ {
		collectionID := ""
		if commonContract && i > 0 {
			collectionID = collections[0]
		} else {
			pair, err := unsmeta.New().CreateCollection(ctx, "", unsmeta.Document{Name: fmt.Sprintf("capacity-%d", i), RecordSchema: schema, SampleSchema: schema})
			require.NoError(t, err)
			collectionID = pair["collection"].(repo.UnsMeta).ID
		}
		collections = append(collections, collectionID)
		record := `{value:1}`
		sampleValue := "ctx.input.value"
		checkpoint := ""
		if mode == "update" {
			record = `{value:ctx.input.seq}`
		}
		if commonContract {
			record = `{value:1,seq:0}`
			sampleValue = "ctx.input.value*2+1"
			if mode == "update" {
				record = `{value:ctx.input.value*2+1,seq:ctx.input.seq}`
			}
		}
		if mode == "checkpoint" {
			checkpoint = `const prev=await api.stream.checkpoint.get(); await api.stream.checkpoint.set({count:prev===null?1:prev.count+1,seq:ctx.input.seq});`
		}
		recordID, timeout := "sensor", 3000
		if commonContract {
			recordID, timeout = fmt.Sprintf("device-%d", i), 5000
		}
		recordOutput := "record:" + record + ","
		sampleClock := "sentAt:ctx.input.sentAt,"
		if mode == "sample" {
			recordOutput, sampleClock = "", ""
			require.NoError(t, store.UnsDB().Create(&repo.UnsRecord{
				CollectionID: collectionID, ID: recordID, Revision: 1,
				Data: json.RawMessage(`{"seq":0,"value":1}`), CreatedAt: 1, UpdatedAt: 1,
			}).Error)
		}
		code := fmt.Sprintf(`module.exports=api=>{const source=api.sources.use({id:"%d",resources:[%q]});const target=api.uns.use({collectionId:%q,access:"write"});api.stream.onMessage({id:"telemetry",source,resourceRefs:[%q],qos:1},async ctx=>{await target.write({recordId:%q,%ssample:{seq:ctx.input.seq,%svalue:%s}});%s});};`, sourceID, resource, collectionID, resource, recordID, recordOutput, sampleClock, sampleValue, checkpoint)
		view, err := service.SaveStream(ctx, 0, 0, sourcestream.StreamDefinition{Name: fmt.Sprintf("capacity-%d", i), Model: sourcestream.ProgramAccess, Script: sourcestream.ScriptDefinition{Code: code, TimeoutMs: timeout}})
		require.NoError(t, err)
		id := view["id"].(int64)
		streamIDs = append(streamIDs, id)
		current, err := service.Source(ctx, sourceID)
		require.NoError(t, err)
		_, err = service.Deploy(ctx, id, view["revision"].(int64), current["configRevision"].(int64), 0)
		require.NoError(t, err)
	}
	require.Eventually(t, func() bool {
		plans, err := service.Plans(ctx)
		return err == nil && len(plans) == streams && worker.WatchState(sourcestream.WatchQuery{SourceID: sourceID, ConfigRevision: 1, ResourceRefs: []string{resource}, QoS: 1}) == "ready"
	}, 20*time.Second, 100*time.Millisecond)
	sqlCalls.Store(0)
	sqlNanos.Store(0)
	pool, err := store.UnsDB().DB()
	require.NoError(t, err)
	poolBefore := pool.Stats()
	profileLock.Lock()
	clear(profile)
	profileLock.Unlock()
	var latencyMu sync.Mutex
	publisherTimes := make(map[int64]int64)
	latencies := map[string]float64{}
	commitLatencies := map[string]float64{}
	type capacityEvent struct {
		MetadataTopicID string `json:"metadataTopicId"`
		StreamID        int64  `json:"streamId"`
		Data            struct {
			Sample struct {
				Seq    int64 `json:"seq"`
				SentAt int64 `json:"sentAt"`
			} `json:"sample"`
		} `json:"data"`
	}
	if os.Getenv("CAPACITY_COMMIT_CLOCK") == "1" {
		// Existing transport replacement is atomic. Capture the successful SQL
		// commit before forwarding each real notification to this dedicated NATS.
		require.NoError(t, repo.ConfigureResourceEventBatchPublisher(store.UnsDB(), func(ctx context.Context, messages []repo.ResourceEventNotification) []error {
			committedAt := time.Now().UnixMilli()
			for _, message := range messages {
				var event capacityEvent
				if json.Unmarshal(message.Data, &event) == nil && event.MetadataTopicID == "" {
					latencyMu.Lock()
					sentAt := event.Data.Sample.SentAt
					if mode == "sample" {
						sentAt = publisherTimes[event.Data.Sample.Seq]
					}
					if sentAt > 0 {
						commitLatencies[fmt.Sprintf("%d:%d", event.StreamID, event.Data.Sample.Seq)] = float64(committedAt - sentAt)
					}
					latencyMu.Unlock()
				}
			}
			return worker.PublishResourceNotifications(ctx, messages)
		}))
	}
	sub, err := connection.Subscribe("tier0.events.topic.*", func(msg *nats.Msg) {
		var event capacityEvent
		if json.Unmarshal(msg.Data, &event) != nil || event.MetadataTopicID != "" {
			return
		}
		latencyMu.Lock()
		sentAt := event.Data.Sample.SentAt
		if mode == "sample" {
			sentAt = publisherTimes[event.Data.Sample.Seq]
		}
		if sentAt > 0 {
			latencies[fmt.Sprintf("%d:%d", event.StreamID, event.Data.Sample.Seq)] = float64(time.Now().UnixMilli() - sentAt)
		}
		latencyMu.Unlock()
	})
	require.NoError(t, err)
	defer sub.Unsubscribe()
	require.NoError(t, connection.Flush())
	publisher := mqtt.NewClient(mqtt.NewClientOptions().AddBroker(broker).SetClientID(uuid.NewString()).SetAutoReconnect(false).SetConnectTimeout(3 * time.Second))
	token := publisher.Connect()
	require.True(t, token.WaitTimeout(5*time.Second))
	require.NoError(t, token.Error())
	defer publisher.Disconnect(100)
	var sent atomic.Int64
	started := time.Now()
	phaseAfter.Store(started.Add(time.Duration(warmup) * time.Second).UnixNano())
	points := []capacityPoint{}
	monitorDone := make(chan struct{})
	stopMonitor := make(chan struct{})
	go func() {
		defer close(monitorDone)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-stopMonitor:
				return
			case now := <-ticker.C:
				var count int64
				if store.UnsDB().Model(&repo.UnsSample{}).Where("collection_id IN ?", collections).Count(&count).Error != nil {
					continue
				}
				consumer, err := js.ConsumerInfo("TIER0_SOURCE_RAW", "tier0-source-raw-v1")
				if err == nil {
					points = append(points, capacityPoint{now.Sub(started).Seconds(), sent.Load() * int64(streams), count, consumer.NumPending, consumer.NumAckPending})
				}
			}
		}
	}()
	t.Cleanup(func() {
		select {
		case <-stopMonitor:
		default:
			close(stopMonitor)
		}
		<-monitorDone
	})
	count := rate * (seconds + warmup) / streams
	t.Logf("capacity measurement starting mode=%s streams=%d samples/s=%d messages=%d", mode, streams, rate, count)
	for seq := 1; seq <= count; seq++ {
		due := started.Add(time.Duration(float64(seq-1) * float64(time.Second) * float64(streams) / float64(rate)))
		if wait := time.Until(due); wait > 0 {
			time.Sleep(wait)
		}
		value := seq * 2
		if commonContract {
			value = seq
		}
		body := map[string]any{"seq": seq, "sentAt": time.Now().UnixMilli(), "value": value, "padding": strings.Repeat("x", 930)}
		if commonContract {
			pad := "padding"
			body[pad] = ""
			if mode == "sample" {
				pad = "pad"
				body = map[string]any{"key": fmt.Sprintf("device-%d", (seq-1)%64), "seq": seq, "value": seq, pad: ""}
			}
			small, err := json.Marshal(body)
			require.NoError(t, err)
			body[pad] = strings.Repeat("x", 1024-len(small))
		}
		payload, err := json.Marshal(body)
		require.NoError(t, err)
		if commonContract {
			require.Len(t, payload, 1024)
		}
		if mode == "sample" {
			latencyMu.Lock()
			publisherTimes[int64(seq)] = time.Now().UnixMilli()
			latencyMu.Unlock()
		}
		token := publisher.Publish(prefix, 1, false, payload)
		require.True(t, token.WaitTimeout(5*time.Second))
		require.NoError(t, token.Error())
		sent.Add(1)
	}
	if wait := time.Until(started.Add(time.Duration(warmup+seconds) * time.Second)); wait > 0 {
		time.Sleep(wait)
	}
	loadEnd := time.Now()
	expected := int64(count * streams)
	deadline := loadEnd.Add(time.Duration(drain) * time.Second)
	var stored int64
	for time.Now().Before(deadline) {
		require.NoError(t, store.UnsDB().Model(&repo.UnsSample{}).Where("collection_id IN ?", collections).Count(&stored).Error)
		consumer, err := js.ConsumerInfo("TIER0_SOURCE_RAW", "tier0-source-raw-v1")
		if stored == expected && err == nil && consumer.NumPending == 0 && consumer.NumAckPending == 0 {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	close(stopMonitor)
	<-monitorDone
	offset := 0
	if commonContract {
		offset = 1
	}
	// Overload may still be draining. One statement gives all three counts the
	// same PostgreSQL snapshot instead of mistaking new commits for duplicates.
	var reconciliation struct {
		Stored  int64
		Unique  int64 `gorm:"column:unique_samples"`
		Invalid int64 `gorm:"column:invalid_samples"`
	}
	require.NoError(t, store.UnsDB().Raw(`SELECT count(*) AS stored,
		count(DISTINCT (stream_id,data->>'seq')) AS unique_samples,
		count(*) FILTER (WHERE data->>'seq' IS NULL OR (data->>'seq')::bigint NOT BETWEEN 1 AND ?
			OR (data->>'value')::bigint <> (data->>'seq')::bigint*2+?) AS invalid_samples
		FROM public.uns_sample WHERE collection_id IN ?`, count, offset, collections).Scan(&reconciliation).Error)
	stored, unique, invalid := reconciliation.Stored, reconciliation.Unique, reconciliation.Invalid
	dlq, err := js.StreamInfo("TIER0_SOURCE_DLQ")
	require.NoError(t, err)
	latencyMu.Lock()
	values := make([]float64, 0, len(latencies))
	commitValues := make([]float64, 0, len(commitLatencies))
	warmMessages := rate * warmup / streams
	for key, latency := range latencies {
		parts := strings.Split(key, ":")
		seq, _ := strconv.Atoi(parts[1])
		if seq > warmMessages {
			values = append(values, latency)
		}
	}
	for key, latency := range commitLatencies {
		parts := strings.Split(key, ":")
		seq, _ := strconv.Atoi(parts[1])
		if seq > warmMessages {
			commitValues = append(commitValues, latency)
		}
	}
	latencyMu.Unlock()
	sort.Float64s(values)
	sort.Float64s(commitValues)
	percentile := func(p float64) any {
		if len(values) == 0 {
			return nil
		}
		return values[int(float64(len(values)-1)*p)]
	}
	var first, last *capacityPoint
	var n, x, y, xy, xx float64
	for i := range points {
		point := &points[i]
		if point.Seconds < float64(warmup+seconds/2) || point.Seconds > float64(warmup+seconds) {
			continue
		}
		if first == nil {
			first = point
		}
		last = point
		backlog := float64(point.Sent - point.Stored)
		n++
		x += point.Seconds
		y += backlog
		xy += point.Seconds * backlog
		xx += point.Seconds * point.Seconds
	}
	var tail, slope float64
	if first != nil && last != nil && last.Seconds > first.Seconds {
		tail = float64(last.Stored-first.Stored) / (last.Seconds - first.Seconds)
	}
	if n*xx-x*x > 0 {
		slope = (n*xy - x*y) / (n*xx - x*x)
	}
	result := map[string]any{"sourceSHA": os.Getenv("CAPACITY_SOURCE_SHA"), "mode": mode, "commonContract": commonContract, "streams": streams, "targetSamplesPerSecond": rate,
		"postgresDurability": durability,
		"databasePool": map[string]any{"maxOpenConnections": pool.Stats().MaxOpenConnections,
			"waitCount": pool.Stats().WaitCount - poolBefore.WaitCount, "waitMs": float64(pool.Stats().WaitDuration-poolBefore.WaitDuration) / float64(time.Millisecond)},
		"executorSlots": executor.ExecutionSlots(), "warmupSeconds": warmup, "measurementSeconds": seconds, "expected": expected, "stored": stored, "unique": unique, "invalid": invalid, "dlq": dlq.State.Msgs,
		"tailSamplesPerSecond": tail, "backlogSlopePerSecond": slope, "capacityPass": stored == expected && unique == expected && invalid == 0 && dlq.State.Msgs == 0 && tail >= float64(rate)*.99 && slope <= float64(rate)*.01,
		"latencyBoundary": "publisher timestamp to post-commit NATS notification observation; final PostgreSQL reconciliation is authoritative", "latencyObserved": len(values), "p95Ms": percentile(.95), "p99Ms": percentile(.99),
		"gormSQLCalls": sqlCalls.Load(), "gormSQLWallMs": float64(sqlNanos.Load()) / 1e6, "points": points, "loadElapsedSeconds": loadEnd.Sub(started).Seconds(), "drainSeconds": time.Since(loadEnd).Seconds()}
	phaseAfter.Store(1<<63 - 1)
	phaseMu.Lock()
	phaseSummary := map[string]any{}
	for stage, values := range phases {
		values = append([]float64(nil), values...)
		sort.Float64s(values)
		total := float64(0)
		for _, value := range values {
			total += value
		}
		items := make(map[int]int, len(phaseItems[stage]))
		for size, count := range phaseItems[stage] {
			items[size] = count
		}
		phaseSummary[stage] = map[string]any{"count": len(values), "meanMs": total / float64(len(values)), "p95Ms": values[int(float64(len(values)-1)*.95)], "p99Ms": values[int(float64(len(values)-1)*.99)], "maxMs": values[len(values)-1], "batchSizes": items}
	}
	phaseMu.Unlock()
	result["phases"] = phaseSummary
	if len(commitValues) > 0 {
		result["commitLatencyBoundary"] = "publisher timestamp to post-SQL-commit notification transport entry, before NATS publication"
		result["commitLatencyObserved"] = len(commitValues)
		result["commitLatencyMissing"] = int(expected) - warmMessages*streams - len(commitValues)
		result["commitP95Ms"] = commitValues[int(float64(len(commitValues)-1)*.95)]
		result["commitP99Ms"] = commitValues[int(float64(len(commitValues)-1)*.99)]
	}
	if profileSQL {
		profileLock.Lock()
		costs := make([]sqlCost, 0, len(profile))
		for _, cost := range profile {
			costs = append(costs, *cost)
		}
		profileLock.Unlock()
		sort.Slice(costs, func(i, j int) bool { return costs[i].WallMs > costs[j].WallMs })
		result["sqlProfile"] = costs
	}
	if stored != expected || dlq.State.Msgs != 0 {
		var failed []repo.StreamRun
		require.NoError(t, store.UnsDB().Where("stream_id IN ? AND status NOT IN ('succeeded','processing')", streamIDs).Order("created_at,id").Limit(32).Find(&failed).Error)
		result["failedRuns"] = failed
		details := make([]map[string]any, 0, len(failed))
		for _, run := range failed {
			var summary any
			_ = json.Unmarshal([]byte(run.Summary), &summary)
			details = append(details, map[string]any{"id": run.ID, "status": run.Status, "summary": summary})
		}
		result["failedRunDetails"] = details
		var owners []map[string]any
		require.NoError(t, store.UnsDB().Table("public.uns_stream_execution_owner").Find(&owners).Error)
		result["executionOwners"] = owners
		dead := []map[string]any{}
		for seq := dlq.State.FirstSeq; dlq.State.Msgs > 0 && seq > 0 && seq <= dlq.State.LastSeq && len(dead) < 16; seq++ {
			message, err := js.GetMsg("TIER0_SOURCE_DLQ", seq)
			require.NoError(t, err)
			dead = append(dead, map[string]any{"sequence": seq, "headers": message.Header})
		}
		result["dlqReasons"] = dead
	}
	encoded, err := json.MarshalIndent(result, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(output, encoded, 0600))
	t.Logf("capacity stored=%d/%d tail=%.2f/s backlog slope=%.2f/s p95=%v p99=%v", stored, expected, tail, slope, percentile(.95), percentile(.99))
	require.Equal(t, expected, stored)
	require.Equal(t, expected, unique)
	require.Zero(t, invalid)
	require.Zero(t, dlq.State.Msgs)
	if os.Getenv("CAPACITY_COMMIT_CLOCK") == "1" {
		require.Len(t, commitValues, int(expected)-warmMessages*streams, "latency cohort must include every committed measurement output")
	}
	// NATS MsgId differs so JetStream delivers the exact frozen RAW again. The
	// product task/commit receipts must suppress both samples and cursor advances.
	lastRaw, err := js.GetLastMsg("TIER0_SOURCE_RAW", fmt.Sprintf("tier0.raw.source.%d", sourceID))
	require.NoError(t, err)
	ack, err := js.Publish(lastRaw.Subject, lastRaw.Data, nats.MsgId("capacity-replay-"+uuid.NewString()))
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		consumer, err := js.ConsumerInfo("TIER0_SOURCE_RAW", "tier0-source-raw-v1")
		return err == nil && consumer.AckFloor.Stream >= ack.Sequence && consumer.NumAckPending == 0
	}, 10*time.Second, 50*time.Millisecond)
	require.NoError(t, store.UnsDB().Model(&repo.UnsSample{}).Where("collection_id IN ?", collections).Count(&stored).Error)
	require.Equal(t, expected, stored, "RAW replay must not append a second sample")
	for i, collection := range collections {
		var actual int64
		require.NoError(t, store.UnsDB().Model(&repo.UnsSample{}).Where("collection_id=? AND stream_id=?", collection, strconv.FormatInt(streamIDs[i], 10)).Count(&actual).Error)
		require.EqualValues(t, count, actual)
		recordID := "sensor"
		if commonContract {
			recordID = fmt.Sprintf("device-%d", i)
		}
		record, err := repo.NewUnsMetaRepo(ctx).Record(ctx, collection, recordID)
		require.NoError(t, err)
		want := int64(1)
		if mode == "update" {
			want = int64(count)
		}
		require.Equal(t, want, record.Revision)
		if mode == "sample" {
			require.JSONEq(t, `{"seq":0,"value":1}`, string(record.Data))
			require.EqualValues(t, 1, record.UpdatedAt)
		}
		if commonContract && mode == "update" {
			require.JSONEq(t, fmt.Sprintf(`{"value":%d,"seq":%d}`, count*2+1, count), string(record.Data))
		}
	}
	if mode == "checkpoint" {
		for _, id := range streamIDs {
			cursor, err := repo.NewSourceStreamRepo(ctx).ProgramCheckpoint(ctx, id, "telemetry")
			require.NoError(t, err)
			require.EqualValues(t, count, cursor.Revision)
			require.JSONEq(t, fmt.Sprintf(`{"count":%d,"seq":%d}`, count, count), string(cursor.Value))
		}
	}
	var succeeded int64
	require.NoError(t, store.UnsDB().Model(&repo.StreamTask{}).Where("stream_id IN ? AND status='succeeded'", streamIDs).Count(&succeeded).Error)
	require.Zero(t, succeeded, "pure Source computations must not create per-input durable tasks")
	var runs, tasks, effects, sourceReceipts int64
	require.NoError(t, store.UnsDB().Model(&repo.StreamRun{}).Where("stream_id IN ?", streamIDs).Count(&runs).Error)
	require.NoError(t, store.UnsDB().Model(&repo.StreamTask{}).Where("stream_id IN ?", streamIDs).Count(&tasks).Error)
	require.NoError(t, store.UnsDB().Model(&repo.StreamProgramEffect{}).Count(&effects).Error)
	require.NoError(t, store.UnsDB().Table("public.uns_stream_commit_receipt").Where("data->>'type'='programSourceCommit'").Count(&sourceReceipts).Error)
	require.Zero(t, runs)
	require.Zero(t, tasks)
	require.Zero(t, effects)
	require.Equal(t, expected, sourceReceipts, "every accepted input has one atomic receipt, including after replay")
	result["replayPassed"] = true
	result["succeededTasks"] = succeeded
	result["sourceReceipts"] = sourceReceipts
	result["durableRuns"] = runs
	result["durableTasks"] = tasks
	result["durableEffects"] = effects
	encoded, err = json.MarshalIndent(result, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(output, encoded, 0600))
}
