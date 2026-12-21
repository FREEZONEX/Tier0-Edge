package sourcestreamworker_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"testing"
	"time"

	"backend/internal/config"
	"backend/internal/contextx"
	"backend/internal/domain/dataingest"
	"backend/internal/domain/sourcestream"
	"backend/internal/domain/unsmeta"
	"backend/internal/infra/sourceprotocol"
	"backend/internal/infra/sourcestreamworker"
	"backend/internal/repo"
	"backend/internal/testkit"

	"github.com/stretchr/testify/require"
)

func TestTCPSourceStreamCollection(t *testing.T) {
	natsURL := os.Getenv("TEST_SOURCE_NATS_URL")
	if natsURL == "" || os.Getenv("TEST_STREAM_EXECUTOR_BINARY") == "" {
		t.Skip("requires isolated NATS, PostgreSQL and a prebuilt Stream executor")
	}
	store, dsn := testkit.NewTestDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = contextx.WithSubject(ctx, contextx.Subject{UserID: 1, ResourceKeys: map[string]struct{}{
		"uns.read": {}, "uns.write": {}, "uns.source": {}, "uns.stream.manage": {}, "uns.stream.execute": {},
	}})
	executor := capacityExecutor(t, ctx)
	sink, err := dataingest.New(ctx, config.DataIngestConf{Enabled: true}, dsn)
	require.NoError(t, err)
	t.Cleanup(sink.Close)
	runtime := sourceprotocol.New()
	runtime.Register(sourcestream.TCP, &sourceprotocol.TCPDriver{})
	service := sourcestream.New(runtime, executor, base64.StdEncoding.EncodeToString(make([]byte, 32)))
	t.Cleanup(service.Close)
	service.SetProgramUNS(nil, sink)
	require.NoError(t, service.StartProgramExecutions(ctx))
	worker, err := sourcestreamworker.Start(ctx, natsURL, service, sink)
	require.NoError(t, err)
	t.Cleanup(worker.Close)
	service.SetAsyncReady(worker.Ready)
	service.SetWatchState(worker.WatchState)
	require.Eventually(t, worker.Ready, 10*time.Second, 50*time.Millisecond)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	connections := make(chan net.Conn, 1)
	go func() {
		probe, err := listener.Accept()
		if err != nil {
			return
		}
		_ = probe.Close()
		conn, err := listener.Accept()
		if err == nil {
			connections <- conn
		}
	}()
	source, err := service.CreateSource(ctx, sourcestream.SourceDefinition{Name: "TCP integration", Protocol: sourcestream.TCP,
		Role: sourcestream.ClientRole, Endpoint: "tcp://" + listener.Addr().String(), RuntimeLocation: "local",
		TCP: &sourcestream.TCPOptions{Framing: "delimiter", DelimiterHex: "0a", MaxFrameBytes: 1024}}, 0)
	require.NoError(t, err)
	sourceID := source["id"].(int64)
	source, err = testkit.SetLegacySourceState(ctx, service, sourceID, source["revision"].(int64), "enabled")
	require.NoError(t, err)
	configRevision := source["configRevision"].(int64)
	_, err = service.Probe(ctx, sourceID, nil, 5000)
	require.NoError(t, err)
	pair, err := unsmeta.New().CreateCollection(ctx, "", unsmeta.Document{Name: "TCP integration",
		RecordSchema: &unsmeta.Schema{Type: "object"}, SampleSchema: &unsmeta.Schema{Type: "object"}})
	require.NoError(t, err)
	collectionID := pair["collection"].(repo.UnsMeta).ID
	resource := sourcestream.TCPFramesResource
	code := fmt.Sprintf(`module.exports=api=>{const source=api.sources.use("sensor");const target=api.uns.use({collectionId:%q,access:"write"});api.stream.onMessage({id:"collect",source,resourceRefs:[%q]},async ctx=>{await target.write({recordId:"sensor",record:{name:"sensor"},sample:{value:atob(ctx.input.payload)}});});};`, collectionID, resource)
	definition := sourcestream.StreamDefinition{Name: "TCP integration", Model: sourcestream.ProgramAccess, Script: sourcestream.ScriptDefinition{Code: code, TimeoutMs: 5000},
		ProgramSources: []sourcestream.ProgramSourceBinding{{Alias: "sensor", SourceID: fmt.Sprint(sourceID), ConfigRevision: configRevision, Resources: []string{resource}}}}
	stream, err := service.SaveStream(ctx, 0, 0, definition)
	require.NoError(t, err)
	_, err = service.Deploy(ctx, stream["id"].(int64), stream["revision"].(int64), configRevision, 0)
	require.NoError(t, err)
	var conn net.Conn
	select {
	case conn = <-connections:
		defer conn.Close()
	case <-time.After(20 * time.Second):
		t.Fatal("TCP Source did not connect")
	}
	_, err = conn.Write([]byte("hel"))
	require.NoError(t, err)
	_, err = conn.Write([]byte("lo\nworld\n"))
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		var count int64
		return store.UnsDB().Model(&repo.UnsSample{}).Where("collection_id=? AND record_id=?", collectionID, "sensor").Count(&count).Error == nil && count == 2
	}, 30*time.Second, 100*time.Millisecond)
	var samples []repo.UnsSample
	require.NoError(t, store.UnsDB().Where("collection_id=? AND record_id=?", collectionID, "sensor").Order("time").Find(&samples).Error)
	require.Len(t, samples, 2)
	values := make([]string, 0, len(samples))
	for _, sample := range samples {
		var data struct {
			Value string `json:"value"`
		}
		require.NoError(t, json.Unmarshal(sample.Data, &data))
		values = append(values, data.Value)
	}
	require.ElementsMatch(t, []string{"hello", "world"}, values)
}

func TestTCPServerSourceStreamCollection(t *testing.T) {
	natsURL := os.Getenv("TEST_SOURCE_NATS_URL")
	if natsURL == "" || os.Getenv("TEST_STREAM_EXECUTOR_BINARY") == "" {
		t.Skip("requires isolated NATS, PostgreSQL and a prebuilt Stream executor")
	}
	store, dsn := testkit.NewTestDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = contextx.WithSubject(ctx, contextx.Subject{UserID: 1, ResourceKeys: map[string]struct{}{
		"uns.read": {}, "uns.write": {}, "uns.source": {}, "uns.stream.manage": {}, "uns.stream.execute": {},
	}})
	executor := capacityExecutor(t, ctx)
	sink, err := dataingest.New(ctx, config.DataIngestConf{Enabled: true}, dsn)
	require.NoError(t, err)
	t.Cleanup(sink.Close)
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := probe.Addr().(*net.TCPAddr).Port
	require.NoError(t, probe.Close())
	runtime := sourceprotocol.New()
	driver := &sourceprotocol.TCPDriver{PortStart: port, PortEnd: port}
	runtime.RegisterServer(sourcestream.TCP, driver)
	service := sourcestream.New(runtime, executor, base64.StdEncoding.EncodeToString(make([]byte, 32)))
	t.Cleanup(service.Close)
	service.SetProgramUNS(nil, sink)
	require.NoError(t, service.StartProgramExecutions(ctx))
	worker, err := sourcestreamworker.Start(ctx, natsURL, service, sink)
	require.NoError(t, err)
	t.Cleanup(worker.Close)
	service.SetAsyncReady(worker.Ready)
	service.SetWatchState(worker.WatchState)
	require.Eventually(t, worker.Ready, 10*time.Second, 50*time.Millisecond)
	source, err := service.CreateSource(ctx, sourcestream.SourceDefinition{Name: "TCP server integration", Protocol: sourcestream.TCP,
		Role: sourcestream.ServerRole, Endpoint: fmt.Sprintf("tcp://managed:%d", port), RuntimeLocation: "local",
		TCP: &sourcestream.TCPOptions{Framing: "fixed", FixedSize: 3, MaxFrameBytes: 1024}}, 0)
	require.NoError(t, err)
	sourceID := source["id"].(int64)
	source, err = testkit.SetLegacySourceState(ctx, service, sourceID, source["revision"].(int64), "enabled")
	require.NoError(t, err)
	configRevision := source["configRevision"].(int64)
	_, err = service.Probe(ctx, sourceID, nil, 5000)
	require.NoError(t, err)
	pair, err := unsmeta.New().CreateCollection(ctx, "", unsmeta.Document{Name: "TCP server integration",
		RecordSchema: &unsmeta.Schema{Type: "object"}, SampleSchema: &unsmeta.Schema{Type: "object"}})
	require.NoError(t, err)
	collectionID := pair["collection"].(repo.UnsMeta).ID
	resource := sourcestream.TCPFramesResource
	code := fmt.Sprintf(`module.exports=api=>{const source=api.sources.use("sensor");const target=api.uns.use({collectionId:%q,access:"write"});api.stream.onMessage({id:"collect",source,resourceRefs:[%q]},async ctx=>{await target.write({recordId:"sensor",record:{name:"sensor"},sample:{value:atob(ctx.input.payload)}});});};`, collectionID, resource)
	definition := sourcestream.StreamDefinition{Name: "TCP server integration", Model: sourcestream.ProgramAccess, Script: sourcestream.ScriptDefinition{Code: code, TimeoutMs: 5000},
		ProgramSources: []sourcestream.ProgramSourceBinding{{Alias: "sensor", SourceID: fmt.Sprint(sourceID), ConfigRevision: configRevision, Resources: []string{resource}}}}
	stream, err := service.SaveStream(ctx, 0, 0, definition)
	require.NoError(t, err)
	_, err = service.Deploy(ctx, stream["id"].(int64), stream["revision"].(int64), configRevision, 0)
	require.NoError(t, err)
	var conn net.Conn
	require.Eventually(t, func() bool {
		conn, err = net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 100*time.Millisecond)
		return err == nil
	}, 20*time.Second, 50*time.Millisecond)
	defer conn.Close()
	_, err = service.Probe(ctx, sourceID, nil, 5000)
	require.NoError(t, err)
	_, err = conn.Write([]byte("ab"))
	require.NoError(t, err)
	_, err = conn.Write([]byte("cdef"))
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		var count int64
		return store.UnsDB().Model(&repo.UnsSample{}).Where("collection_id=? AND record_id=?", collectionID, "sensor").Count(&count).Error == nil && count == 2
	}, 30*time.Second, 100*time.Millisecond)
	var samples []repo.UnsSample
	require.NoError(t, store.UnsDB().Where("collection_id=? AND record_id=?", collectionID, "sensor").Find(&samples).Error)
	values := make([]string, 0, len(samples))
	for _, sample := range samples {
		var data struct {
			Value string `json:"value"`
		}
		require.NoError(t, json.Unmarshal(sample.Data, &data))
		values = append(values, data.Value)
	}
	require.ElementsMatch(t, []string{"abc", "def"}, values)
	current, err := service.Stream(ctx, stream["id"].(int64))
	require.NoError(t, err)
	_, err = service.Disable(ctx, stream["id"].(int64), current["revision"].(int64), false)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		probe, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 100*time.Millisecond)
		if err == nil {
			_ = probe.Close()
		}
		return err != nil
	}, 15*time.Second, 100*time.Millisecond)
}
