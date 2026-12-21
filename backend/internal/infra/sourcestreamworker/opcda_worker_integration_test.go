package sourcestreamworker_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"backend/internal/config"
	"backend/internal/contextx"
	"backend/internal/domain/dataingest"
	"backend/internal/domain/sourcestream"
	"backend/internal/domain/unsmeta"
	"backend/internal/infra/sourceprotocol"
	"backend/internal/infra/sourceruntime"
	"backend/internal/infra/sourcestreamworker"
	"backend/internal/repo"
	"backend/internal/testkit"

	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"
)

// This opt-in test requires dedicated PostgreSQL and JetStream instances, a
// localhost 135 -> 51350 forwarder, and the isolated opc-classic simulator.
func TestOPCDAWorkerPersistsAfterSimulatorRestart(t *testing.T) {
	natsURL, fixture := os.Getenv("TEST_SOURCE_NATS_URL"), os.Getenv("OPCDA_STREAM_FIXTURE")
	dotnet, simulator := os.Getenv("OPCDA_SIMULATOR_DOTNET"), os.Getenv("OPCDA_SIMULATOR_DLL")
	if natsURL == "" || fixture == "" || dotnet == "" || simulator == "" || os.Getenv("TEST_STREAM_EXECUTOR_BINARY") == "" {
		t.Skip("requires isolated PostgreSQL, JetStream, OPC DA simulator and Stream executor")
	}
	var simulatorProcess *exec.Cmd
	stopSimulator := func() {
		if simulatorProcess != nil {
			_ = simulatorProcess.Process.Kill()
			_ = simulatorProcess.Wait()
			simulatorProcess = nil
		}
	}
	t.Cleanup(stopSimulator)
	startSimulator := func(badQuality bool) {
		t.Helper()
		simulatorProcess = exec.Command(dotnet, simulator, "--go-interop")
		if badQuality {
			simulatorProcess.Env = append(os.Environ(), "OPCDA_TEST_BAD_QUALITY=1")
		}
		require.NoError(t, simulatorProcess.Start())
		require.Eventually(t, func() bool {
			conn, err := net.DialTimeout("tcp", "127.0.0.1:51350", 100*time.Millisecond)
			if err != nil {
				return false
			}
			_ = conn.Close()
			return true
		}, 10*time.Second, 50*time.Millisecond)
	}
	startSimulator(false)
	raw, err := os.ReadFile(fixture)
	require.NoError(t, err)
	var program struct {
		Script string `json:"script"`
	}
	require.NoError(t, json.Unmarshal(raw, &program))
	require.NotEmpty(t, program.Script)
	store, dsn := testkit.NewTestDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ctx = contextx.WithSubject(ctx, contextx.Subject{UserID: 1, ResourceKeys: map[string]struct{}{
		"uns.source": {}, "uns.read": {}, "uns.write": {}, "uns.stream.manage": {}, "uns.stream.execute": {},
	}})
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0700))
	socket := filepath.Join(dir, "runtime.sock")
	listener, err := net.Listen("unix", socket)
	require.NoError(t, err)
	mux, err := sourceruntime.New(sourceruntime.Protocol{Name: "opcda", Handler: sourceprotocol.NewFieldbusRuntime(sourceprotocol.NewOPCDAHandler())})
	require.NoError(t, err)
	server := &http.Server{Handler: mux}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close(); mux.Close() })
	protocol := sourceprotocol.New()
	protocol.Register(sourcestream.OPCDA, sourceprotocol.NewRemoteFieldbus(socket, sourcestream.OPCDA))
	t.Cleanup(protocol.Close)
	executor := capacityExecutor(t, ctx)
	sink, err := dataingest.New(ctx, config.DataIngestConf{Enabled: true}, dsn)
	require.NoError(t, err)
	t.Cleanup(sink.Close)
	service := sourcestream.New(protocol, executor, base64.StdEncoding.EncodeToString(make([]byte, 32)))
	t.Cleanup(service.Close)
	service.SetProgramUNS(nil, sink)
	require.NoError(t, service.StartProgramExecutions(ctx))
	worker, err := sourcestreamworker.Start(ctx, natsURL, service, sink)
	require.NoError(t, err)
	t.Cleanup(worker.Close)
	service.SetAsyncReady(worker.Ready)
	service.SetWatchState(worker.WatchState)
	require.Eventually(t, worker.Ready, 10*time.Second, 50*time.Millisecond)
	const point = "opcda:Random.Int4"
	view, err := service.CreateSource(ctx, sourcestream.SourceDefinition{
		Name: "OPC DA worker simulator", Protocol: sourcestream.OPCDA, Endpoint: "opcda://127.0.0.1", RuntimeLocation: "local",
		OPCDA: &sourcestream.OPCDAOptions{CLSID: "D9A0B0C1-5E21-49C7-9C0E-2D7B6A1F0001", ItemIDs: []string{"Random.Int4"}, PollIntervalMs: 1000},
	}, 0)
	require.NoError(t, err)
	sourceID := view["id"].(int64)
	view, err = service.SaveCredential(ctx, sourceID, view["revision"].(int64), sourcestream.Credential{Kind: "basic", Username: `TEST\testuser`, Secret: "TestPass123!"}, "")
	require.NoError(t, err)
	view, err = testkit.SetLegacySourceState(ctx, service, sourceID, view["revision"].(int64), "enabled")
	require.NoError(t, err)
	_, err = service.Discover(ctx, sourceID, view["revision"].(int64), "")
	require.NoError(t, err)
	check, err := service.CheckSource(ctx, sourceID, "connection", 10000)
	require.NoError(t, err)
	require.Equal(t, "healthy", check.Health, "%+v", check)
	source, err := repo.NewSourceStreamRepo(store).Source(ctx, sourceID)
	require.NoError(t, err)
	meta, err := unsmeta.New().CreateCollection(ctx, "", unsmeta.Document{Name: "DA worker samples", RecordSchema: &unsmeta.Schema{Type: "object"}, SampleSchema: &unsmeta.Schema{Type: "object"}})
	require.NoError(t, err)
	collection := meta["collection"].(repo.UnsMeta)
	notificationConn, err := nats.Connect(natsURL)
	require.NoError(t, err)
	t.Cleanup(notificationConn.Close)
	notifications := make(chan *nats.Msg, 64)
	_, err = notificationConn.ChanSubscribe(repo.MetadataEventSubject("", collection.ID), notifications)
	require.NoError(t, err)
	require.NoError(t, notificationConn.Flush())
	code := strings.ReplaceAll(program.Script, "opcda-fixture-collection", collection.ID)
	stream, err := service.SaveStream(ctx, 0, 0, sourcestream.StreamDefinition{
		Name: "DA worker collector", Model: sourcestream.ProgramAccess, Script: sourcestream.ScriptDefinition{Code: code, TimeoutMs: 5000},
		ProgramSources: []sourcestream.ProgramSourceBinding{{Alias: "tags", SourceID: strconv.FormatInt(sourceID, 10), ConfigRevision: source.ConfigRevision, Resources: []string{point}, Acquisition: map[string]json.RawMessage{"pollIntervalMs": json.RawMessage(`1000`)}}},
	})
	require.NoError(t, err)
	_, err = service.Deploy(ctx, stream["id"].(int64), stream["revision"].(int64), source.ConfigRevision, 0)
	require.NoError(t, err)
	latest := func() (repo.UnsSample, bool) {
		var sample repo.UnsSample
		err := store.UnsDB().Where("collection_id=?", collection.ID).Order("time DESC").Take(&sample).Error
		return sample, err == nil
	}
	var first repo.UnsSample
	require.Eventually(t, func() bool { var ok bool; first, ok = latest(); return ok }, 60*time.Second, 250*time.Millisecond, "worker did not persist initial sample")
	checkSample := func(sample repo.UnsSample, expectedQuality string, expectedWord int) {
		t.Helper()
		var data map[string]any
		require.NoError(t, json.Unmarshal(sample.Data, &data))
		require.NotNil(t, data["value"])
		require.EqualValues(t, expectedWord, data["qualityWord"])
		require.Equal(t, expectedQuality, sample.Quality)
		require.False(t, sample.Time.IsZero())
		t.Logf("sample value=%v quality=%s qualityWord=%v sourceTime=%s", data["value"], sample.Quality, data["qualityWord"], sample.Time.UTC().Format(time.RFC3339Nano))
	}
	checkSample(first, "Good", 192)
	select {
	case message := <-notifications:
		var event struct {
			CollectionID string `json:"collectionId"`
		}
		require.NoError(t, json.Unmarshal(message.Data, &event))
		require.Equal(t, collection.ID, event.CollectionID)
		t.Log("received collection change notification through JetStream")
	case <-time.After(10 * time.Second):
		t.Fatal("collection change notification not received")
	}
	plans, err := service.Plans(ctx)
	require.NoError(t, err)
	require.Len(t, plans, 1)
	query := plans[0].ProgramWatchQuery()
	stopSimulator()
	require.Eventually(t, func() bool { return worker.WatchState(query) != "ready" }, 30*time.Second, 100*time.Millisecond, "worker did not observe simulator disconnect")
	restartAt := time.Now()
	badQuality := os.Getenv("OPCDA_SIMULATOR_BAD_QUALITY") == "1"
	startSimulator(badQuality)
	var recovered repo.UnsSample
	require.Eventually(t, func() bool {
		var ok bool
		recovered, ok = latest()
		return ok && recovered.Time.After(first.Time) && recovered.Time.After(restartAt)
	}, 90*time.Second, 250*time.Millisecond, "worker did not persist a new source timestamp after restart")
	if badQuality {
		checkSample(recovered, "Bad", 0)
	} else {
		checkSample(recovered, "Good", 192)
	}
}
