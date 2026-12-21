package sourceprotocol

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"backend/internal/config"
	"backend/internal/contextx"
	"backend/internal/domain/dataingest"
	"backend/internal/domain/sourcestream"
	"backend/internal/domain/unsmeta"
	"backend/internal/infra/localipc"
	"backend/internal/infra/sourceruntime"
	"backend/internal/repo"
	"backend/internal/testkit"
	"backend/internal/testkit/scripttest"

	"github.com/gosnmp/gosnmp"
	"github.com/stretchr/testify/require"
)

const snmpCounterOID = ".1.3.6.1.4.1.53864.1.0"
const snmpCounterValue = "18446744073709551615"

func TestSNMPValuePreservesCounter64(t *testing.T) {
	value, ok := snmpValue(gosnmp.SnmpPDU{Type: gosnmp.Counter64, Value: ^uint64(0)})
	require.True(t, ok)
	require.Equal(t, snmpCounterValue, value)
	_, ok = snmpValue(gosnmp.SnmpPDU{Type: gosnmp.NoSuchInstance})
	require.False(t, ok)
}

func startSNMPTestAgent(t *testing.T, binary string) (string, func()) {
	t.Helper()
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	address := conn.LocalAddr().String()
	require.NoError(t, conn.Close())
	dir := t.TempDir()
	persistent := filepath.Join(dir, "snmpd.conf")
	configFile := filepath.Join(dir, "agent.conf")
	fixture := filepath.Join(dir, "counter.sh")
	require.NoError(t, os.WriteFile(fixture, []byte(`#!/bin/sh
while IFS= read -r cmd; do
    case "$cmd" in
        PING) printf 'PONG\n' ;;
        get|getnext)
            IFS= read -r oid || exit
            if [ "$oid" = '.1.3.6.1.4.1.53864.1.0' ] && [ "$cmd" = 'get' ]; then
                printf '%s\ncounter64\n18446744073709551615\n' "$oid"
            else
                printf 'NONE\n'
            fi
            ;;
    esac
done
`), 0700))
	require.NoError(t, os.WriteFile(persistent, []byte("createUser fixture SHA-256 fixture-auth AES fixture-private\ncreateUser rotated SHA fixture-rotated AES fixture-changed\n"), 0600))
	configText := fmt.Sprintf("agentaddress udp:%s\nrouser fixture priv\nrouser rotated priv\npass_persist .1.3.6.1.4.1.53864 %s\n", address, fixture)
	require.NoError(t, os.WriteFile(configFile, []byte(configText), 0600))
	log, err := os.Create(filepath.Join(dir, "agent.log"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = log.Close() })
	agent := exec.Command(binary, "-f", "-Lo", "-C", "-c", configFile+","+persistent, "-p", filepath.Join(dir, "agent.pid"))
	agent.Env = append(os.Environ(), "SNMP_PERSISTENT_DIR="+dir, "MIBS=")
	agent.Stdout, agent.Stderr = log, log
	require.NoError(t, agent.Start())
	stop := func() {
		if agent.ProcessState == nil {
			_ = agent.Process.Signal(os.Interrupt)
			_ = agent.Wait()
		}
	}
	t.Cleanup(stop)
	return "udp://" + address, stop
}

func TestSNMPv3SourceStreamIntegration(t *testing.T) {
	binary := os.Getenv("TEST_SNMPD")
	if binary == "" {
		t.Skip("set TEST_SNMPD to an executable Net-SNMP snmpd")
	}
	endpoint, stopAgent := startSNMPTestAgent(t, binary)
	store, dsn := testkit.NewTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Second)
	t.Cleanup(cancel)
	ctx = contextx.WithSubject(ctx, contextx.Subject{UserID: 24, AuthType: "session", ResourceKeys: map[string]struct{}{
		"uns.source": {}, "uns.source.manage": {}, "uns.source.credentials": {}, "uns.read": {}, "uns.write": {}, "uns.stream.manage": {}, "uns.stream.execute": {},
	}})
	handler := NewSNMPHandler().(*snmpHandler)
	mux, err := sourceruntime.New(sourceruntime.Protocol{Name: "snmp", Handler: NewFieldbusRuntime(handler)})
	require.NoError(t, err)
	t.Cleanup(mux.Close)
	socket := filepath.Join(t.TempDir(), "ipc", "runtime.sock")
	listener, err := localipc.Listen(socket)
	require.NoError(t, err)
	server := &http.Server{Handler: mux}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	driver := NewRemoteFieldbus(socket, sourcestream.SNMP)
	runtime := New()
	runtime.Register(sourcestream.SNMP, driver)
	service := sourcestream.New(runtime, scripttest.New(t), base64.StdEncoding.EncodeToString(make([]byte, 32)))
	t.Cleanup(service.Close)
	sink, err := dataingest.New(ctx, config.DataIngestConf{Enabled: true}, dsn)
	require.NoError(t, err)
	t.Cleanup(sink.Close)
	service.SetProgramUNS(nil, sink)
	require.NoError(t, service.StartProgramExecutions(ctx))
	service.SetAsyncReady(func() bool { return true })
	const point = "snmp:counter"
	const missing = "snmp:missing"
	definition := sourcestream.SourceDefinition{
		Name: "SNMP fixture", Protocol: sourcestream.SNMP, Endpoint: endpoint, RuntimeLocation: "local",
		SNMP: &sourcestream.SNMPOptions{AuthProtocol: "sha256", PollIntervalMs: 100, Points: []sourcestream.SNMPPoint{
			{ID: "counter", OID: snmpCounterOID}, {ID: "missing", OID: ".1.3.6.1.4.1.53864.99.0"},
		}},
	}
	credential := sourcestream.Credential{Kind: "custom", Values: map[string]string{
		"username": "fixture", "authPassphrase": "fixture-auth", "privPassphrase": "fixture-private",
	}}
	require.Eventually(t, func() bool { return driver.Probe(ctx, 1, definition, credential) == nil }, 8*time.Second, 100*time.Millisecond)
	created, err := service.CreateSource(ctx, definition, 0)
	require.NoError(t, err)
	id := created["id"].(int64)
	_, err = service.SaveCredential(ctx, id, created["revision"].(int64), credential, "")
	require.NoError(t, err)
	registry := repo.NewSourceStreamRepo(store)
	row, err := registry.Source(ctx, id)
	require.NoError(t, err)
	require.NotContains(t, row.Document, "fixture-auth")
	require.NotContains(t, row.Document, "fixture-private")
	_, err = service.Probe(ctx, id, nil, 5000)
	require.NoError(t, err)
	catalog, err := service.EdgeResourceCatalog(ctx, id, row.ConfigRevision)
	require.NoError(t, err)
	require.Len(t, catalog.(map[string]any)["resources"], 2)
	preview, err := service.EdgeResourceRead(ctx, id, row.ConfigRevision, point, sourcestream.EdgeResourceReadParams{}, 5000)
	require.NoError(t, err)
	require.Equal(t, snmpCounterValue, preview.(map[string]any)["items"].([]any)[0].(map[string]any)["value"])
	_, err = service.EdgeResourceRead(ctx, id, row.ConfigRevision, missing, sourcestream.EdgeResourceReadParams{}, 5000)
	require.Error(t, err)
	require.Equal(t, "SNMPNoSuchObject", sourcestream.NativeErrorInfo(err).Code)
	check, err := service.CheckSource(ctx, id, "data", 5000)
	require.NoError(t, err)
	require.Equal(t, "SOURCE_NODE_READ_FAILED", check.ErrorCode)
	_, err = service.EdgeResourceRead(context.Background(), id, row.ConfigRevision, point, sourcestream.EdgeResourceReadParams{}, 5000)
	require.ErrorIs(t, err, sourcestream.ErrForbidden)
	_, err = driver.Invoke(ctx, id, definition, credential, point, map[string]any{"operation": "write", "value": 1})
	require.Error(t, err)
	_, err = driver.Invoke(ctx, id, definition, credential, "snmp:undeclared", map[string]any{"operation": "read"})
	require.Error(t, err)

	meta, err := unsmeta.New().CreateCollection(ctx, "", unsmeta.Document{
		Name: "SNMP fixture output", RecordSchema: &unsmeta.Schema{Type: "object"},
		SampleSchema: &unsmeta.Schema{Type: "object", Properties: map[string]unsmeta.Schema{"counter": {Type: "string"}}},
	})
	require.NoError(t, err)
	collection := meta["collection"].(repo.UnsMeta)
	code := fmt.Sprintf(`module.exports=api=>{
 const source=api.sources.use({id:%q,resources:[%q,%q]});
 const output=api.uns.use({collectionId:%q,access:'write'});
 api.stream.onSource({id:'poll',source,resourceRefs:[%q,%q]},async ctx=>{
   await output.write({recordId:'counter',record:{},sample:{counter:ctx.input},quality:'good'});
 });
};`, strconv.FormatInt(id, 10), point, missing, collection.ID, point, missing)
	draft, err := service.SaveStream(ctx, 0, 0, sourcestream.StreamDefinition{
		Name: "SNMP counter collection", Model: sourcestream.ProgramAccess, Script: sourcestream.ScriptDefinition{Code: code, TimeoutMs: 1000},
	})
	require.NoError(t, err)
	streamID := draft["id"].(int64)
	_, err = service.Deploy(ctx, streamID, draft["revision"].(int64), 0, 0)
	require.NoError(t, err)
	watchCtx, stopWatch := context.WithCancel(ctx)
	defer stopWatch()
	inputs := make(chan sourcestream.SourceInput, 1)
	watchDone := make(chan error, 1)
	watchReady := make(chan struct{}, 1)
	service.SetWatchState(func(sourcestream.WatchQuery) string {
		if len(watchReady) > 0 {
			return "ready"
		}
		return "starting"
	})
	go func() {
		observed := sourcestream.WithWatchObserver(watchCtx, func(ready bool) {
			if ready {
				select {
				case watchReady <- struct{}{}:
				default:
				}
			}
		})
		watchDone <- service.WatchInputs(observed, id, row.ConfigRevision, []string{point, missing}, 0, func(input sourcestream.SourceInput) error {
			select {
			case inputs <- input:
			case <-watchCtx.Done():
				return watchCtx.Err()
			}
			return nil
		})
	}()
	require.Eventually(t, func() bool { return len(watchReady) > 0 }, 5*time.Second, 20*time.Millisecond)
	require.NoError(t, service.ActivateReadyProgramV2(ctx))
	matcher := service.NewSourceInputMatcher()
	for n := 0; n < 2; n++ {
		select {
		case input := <-inputs:
			require.Equal(t, point, input.ResourceRef)
			require.Equal(t, snmpCounterValue, input.Data)
			plans, err := matcher.Match(ctx, id, row.ConfigRevision, point)
			require.NoError(t, err)
			require.Len(t, plans, 1)
			require.NoError(t, service.ProcessRaw(ctx, sourcestream.RawInput{MessageID: fmt.Sprintf("snmp-fixture-%d", n), SourceID: id, Trigger: sourcestream.SourceTrigger, Input: input, Plans: plans}, sink))
		case err := <-watchDone:
			t.Fatalf("SNMP watch exited: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	stopWatch()
	<-watchDone
	var count int64
	require.NoError(t, store.UnsDB().Model(&repo.UnsSample{}).
		Where("collection_id = ? AND record_id = ? AND stream_id = ? AND data->>'counter' = ?", collection.ID, "counter", strconv.FormatInt(streamID, 10), snmpCounterValue).
		Count(&count).Error)
	require.EqualValues(t, 2, count)

	rotated := sourcestream.Credential{Kind: "custom", Values: map[string]string{
		"username": "rotated", "authPassphrase": "fixture-rotated", "privPassphrase": "fixture-changed",
	}}
	wrong := sourcestream.Credential{Kind: "custom", Values: map[string]string{
		"username": "nonexistent", "authPassphrase": "fixture-auth", "privPassphrase": "fixture-private",
	}}
	require.ErrorIs(t, driver.Probe(ctx, id, definition, wrong), sourcestream.ErrCredential)
	driver.ReleaseSource(id)
	handler.mu.Lock()
	_, retained := handler.sessions[id]
	handler.mu.Unlock()
	require.False(t, retained)
	definition.SNMP.AuthProtocol = "sha1"
	require.NoError(t, driver.Probe(ctx, id, definition, rotated))
	refreshed, err := registry.Source(ctx, id)
	require.NoError(t, err)
	updated := definition
	var saved sourcestream.SourceDefinition
	require.NoError(t, json.Unmarshal([]byte(refreshed.Document), &saved))
	updated.CredentialRef = saved.CredentialRef
	impact, err := service.InspectSourceImpact(ctx, id, refreshed.Revision, "update", updated, 0, 0, "")
	require.NoError(t, err)
	updateCtx, err := service.BindSourceImpact(ctx, id, refreshed.Revision, "update", updated)
	require.NoError(t, err)
	updatedSource, err := service.UpdateSource(updateCtx, id, refreshed.Revision, updated, impact["impactRevision"].(string))
	require.NoError(t, err)
	revision := updatedSource["revision"].(int64)
	impact, err = service.InspectSourceImpact(ctx, id, revision, "credentials", nil, 0, 0, "")
	require.NoError(t, err)
	rotateCtx, err := service.BindSourceImpact(ctx, id, revision, "credentials", nil)
	require.NoError(t, err)
	_, err = service.SaveCredential(rotateCtx, id, revision, rotated, impact["impactRevision"].(string))
	require.NoError(t, err)
	_, err = service.Probe(ctx, id, nil, 5000)
	require.NoError(t, err)

	silent, err := net.ListenPacket("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer silent.Close()
	offline := definition
	offline.Endpoint = "udp://" + silent.LocalAddr().String()
	deadline, stopProbe := context.WithTimeout(ctx, 150*time.Millisecond)
	defer stopProbe()
	start := time.Now()
	require.ErrorIs(t, driver.Probe(deadline, id, offline, rotated), sourcestream.ErrUnavailable)
	require.Less(t, time.Since(start), time.Second)
	require.NoError(t, driver.Probe(ctx, id, definition, rotated))
	stopAgent()
}
