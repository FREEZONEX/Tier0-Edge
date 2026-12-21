package sourceprotocol

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"backend/internal/config"
	"backend/internal/contextx"
	"backend/internal/domain/collectionalarm"
	"backend/internal/domain/dataingest"
	"backend/internal/domain/sourcestream"
	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
	"backend/internal/testkit"
	"backend/internal/testkit/scripttest"

	"github.com/stretchr/testify/require"
)

func TestRealOPCUARolloutGenerationAndSharedSourceLifecycle(t *testing.T) {
	store, dsn := testkit.NewTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 75*time.Second)
	t.Cleanup(cancel)
	ctx = contextx.WithSubject(ctx, contextx.Subject{
		UserID: 24, AuthType: "session",
		ResourceKeys: map[string]struct{}{"uns.source": {}, "uns.read": {}, "uns.write": {}, "uns.stream.manage": {}, "uns.stream.execute": {}},
	})
	const point, entry, record = "opcua:ns=1;s=RotationTemperature", "poll", "same-plc-record"
	const node, center, target, destination = "fixture-edge", "fixture-center", "fixture-target", "center-temperature"
	const actor = "24/0/"
	dir, endpoint, device, _ := startRotationDevice(t, ctx)
	readFixture := func(name string) string {
		t.Helper()
		value, err := os.ReadFile(filepath.Join(dir, name))
		require.NoError(t, err)
		return string(value)
	}
	protocol := New()
	protocol.Register(sourcestream.OPCUA, NewOPCUA(filepath.Join(dir, "runtime.sock")))
	t.Cleanup(protocol.Close)
	key := make([]byte, 32)
	_, err := rand.Read(key)
	require.NoError(t, err)
	service := sourcestream.New(protocol, scripttest.New(t), base64.StdEncoding.EncodeToString(key))
	t.Cleanup(service.Close)
	sink, err := dataingest.New(ctx, config.DataIngestConf{Enabled: true}, dsn)
	require.NoError(t, err)
	t.Cleanup(sink.Close)
	service.SetProgramUNS(nil, sink)
	require.NoError(t, service.StartProgramExecutions(ctx))
	service.SetAsyncReady(func() bool { return true })
	var ready atomic.Bool
	service.SetWatchState(func(query sourcestream.WatchQuery) string {
		if ready.Load() && len(query.ResourceRefs) == 1 && query.ResourceRefs[0] == point {
			return "ready"
		}
		return "starting"
	})
	created, err := service.CreateSource(ctx, sourcestream.SourceDefinition{
		Name: "Shared lifecycle OPC UA", Protocol: sourcestream.OPCUA, Endpoint: endpoint, RuntimeLocation: "local",
		OPCUA: &sourcestream.OPCUAOptions{SecurityMode: "SignAndEncrypt", SecurityPolicy: "Basic256Sha256",
			ServerCertificate: readFixture("device.pem"), NodeIDs: []string{strings.TrimPrefix(point, "opcua:")}, SamplingIntervalMs: 100},
	}, 0)
	require.NoError(t, err)
	sourceID := created["id"].(int64)
	_, err = service.SaveCredential(ctx, sourceID, created["revision"].(int64), sourcestream.Credential{Kind: "custom", Values: map[string]string{
		"clientCertificatePem": readFixture("old.pem"), "clientPrivateKeyPem": readFixture("old.key"),
	}}, "")
	require.NoError(t, err)
	registry := repo.NewSourceStreamRepo(store)
	source, err := registry.Source(ctx, sourceID)
	require.NoError(t, err)
	discovered, err := service.Discover(ctx, sourceID, source.Revision, "")
	require.NoError(t, err)
	require.Len(t, discovered["list"], 1)
	watchCtx, stop := context.WithCancel(ctx)
	watchDone := make(chan struct{})
	inputs := make(chan sourcestream.SourceInput, 32)
	var watchErr error
	startWatch := func() {
		t.Helper()
		go func() {
			defer close(watchDone)
			watchErr = service.WatchInputs(sourcestream.WithWatchObserver(watchCtx, ready.Store), sourceID, source.ConfigRevision, []string{point}, 0,
				func(input sourcestream.SourceInput) error {
					select {
					case inputs <- input:
						return nil
					case <-watchCtx.Done():
						return watchCtx.Err()
					}
				})
		}()
		t.Cleanup(func() {
			stop()
			select {
			case <-watchDone:
			case <-time.After(5 * time.Second):
				t.Error("fixture watch did not exit")
			}
		})
		require.Eventually(t, ready.Load, 10*time.Second, 20*time.Millisecond)
		require.Eventually(t, func() bool {
			fresh, err := registry.Source(ctx, sourceID)
			return err == nil && fresh.Health == "healthy"
		}, 5*time.Second, 20*time.Millisecond)
	}

	collections := unsmeta.New()
	meta, err := collections.CreateCollection(ctx, "", unsmeta.Document{
		Name: "Shared lifecycle output", RecordSchema: &unsmeta.Schema{Type: "object"},
		SampleSchema: &unsmeta.Schema{Type: "object", Properties: map[string]unsmeta.Schema{"temperature": {Type: "number"}}},
	})
	require.NoError(t, err)
	collection := meta["collection"].(repo.UnsMeta)
	db := store.UnsDB()
	alarms, err := collectionalarm.OpenWithEventDirectory(filepath.Join(t.TempDir(), "alarms"), "")
	require.NoError(t, err)
	require.NoError(t, alarms.SetTarget(center))
	require.NoError(t, service.ConfigureCollectionAlarms(db, alarms))
	alarms.Start(ctx)
	var notifications atomic.Int64
	require.NoError(t, repo.ConfigureResourceEventPublisher(db, func(context.Context, string, string, []byte) error {
		notifications.Add(1)
		return nil
	}))
	require.NoError(t, repo.SaveGlobalStorage(db, repo.GlobalStoragePolicy{
		ID: "edge", Revision: 1, Mode: "both", CenterID: center,
	}))
	require.NoError(t, repo.SaveStorageSyncScope(db, repo.StorageSyncScope{
		ID: "edge", Revision: 1, Mode: "selected", CollectionIDs: []string{collection.ID},
	}))
	require.NoError(t, db.Create(&repo.StorageCollectionMapping{
		CollectionID: collection.ID, CenterID: center, TargetCollectionID: destination,
		SourceRevision: collection.Revision, TargetRevision: 1,
	}).Error)
	createDraft := func(name, filter, reading string) repo.Stream {
		t.Helper()
		code := fmt.Sprintf(`module.exports=api=>{
 const plc=api.sources.use({id:%q,resources:[%q]});
 const result=api.uns.use({collectionId:%q,access:'write'});
 api.stream.onSource({id:%q,source:plc,resourceRefs:[%q]},async ctx=>{
   const reading=ctx.input.value;
   %s
   await result.write({recordId:%q,record:{},sample:{temperature:%s},quality:'good'});
 });
};`, strconv.FormatInt(sourceID, 10), point, collection.ID, entry, point, filter, record, reading)
		view, err := service.SaveStream(ctx, 0, 0, sourcestream.StreamDefinition{
			Name: name, Model: sourcestream.ProgramAccess, Script: sourcestream.ScriptDefinition{Code: code, TimeoutMs: 1000},
		})
		require.NoError(t, err)
		stream, err := registry.Stream(ctx, view["id"].(int64))
		require.NoError(t, err)
		require.Zero(t, stream.ActiveVersion)
		return stream
	}
	first := createDraft("Monitored application Stream", "if (reading===52) return;", "reading")
	other := createDraft("Other Stream on the same Source", "", "reading+1000")
	withRelease := func(letter, generation string) context.Context {
		return repo.WithStreamRolloutBinding(repo.WithStreamReleaseIntent(ctx, strings.Repeat(letter, 64), strings.Repeat("d", 64)),
			repo.StreamRolloutBinding{CenterID: center, Actor: actor, TargetID: target, Generation: generation,
				SourceID: sourceID, EntryID: entry, ResourceRef: point, CollectionID: collection.ID,
				TargetCollectionID: destination, RecordID: record, SampleField: "temperature"})
	}
	stage := func(intent context.Context, stream repo.Stream, version int64) repo.Stream {
		t.Helper()
		_, err := service.Deploy(intent, stream.ID, stream.Revision, 0, version)
		require.NoError(t, err)
		pending, err := registry.Stream(ctx, stream.ID)
		require.NoError(t, err)
		require.Positive(t, pending.PendingVersion)
		return pending
	}
	activate := func(pending repo.Stream) repo.Stream {
		t.Helper()
		require.NoError(t, service.ActivateReadyProgramV2(ctx))
		active, err := registry.Stream(ctx, pending.ID)
		require.NoError(t, err)
		require.Equal(t, pending.PendingVersion, active.ActiveVersion)
		require.Zero(t, active.PendingVersion)
		return active
	}
	publish := func(intent context.Context, stream repo.Stream, version int64) repo.Stream {
		t.Helper()
		return activate(stage(intent, stream, version))
	}
	healthySource, err := registry.Source(ctx, sourceID)
	require.NoError(t, err)
	require.Equal(t, "healthy", healthySource.Health, "real device discovery succeeded before starting the watch")
	pending := stage(withRelease("a", "original"), first, 0)
	require.NoError(t, service.ActivateReadyProgramV2(ctx))
	notYetActive, err := registry.Stream(ctx, first.ID)
	require.NoError(t, err)
	require.Zero(t, notYetActive.ActiveVersion)
	require.Equal(t, pending.PendingVersion, notYetActive.PendingVersion)
	startWatch()
	first = activate(pending)
	t.Logf("A04 encrypted OPC UA watch: version %d stayed pending, then activated with the same version after the watch opened", first.ActiveVersion)
	other = publish(ctx, other, 0)
	originalVersion := first.ActiveVersion
	matcher := service.NewSourceInputMatcher()
	capture := func(expected int) sourcestream.RawInput {
		t.Helper()
		device("write", "", float64(expected))
		deadline := time.NewTimer(7 * time.Second)
		defer deadline.Stop()
		for {
			select {
			case input := <-inputs:
				if input.Data.(map[string]any)["value"] != float64(expected) {
					continue
				}
				require.Equal(t, point, input.ResourceRef)
				require.Equal(t, true, input.Data.(map[string]any)["good"])
				refs, err := matcher.Match(ctx, sourceID, source.ConfigRevision, input.ResourceRef)
				require.NoError(t, err)
				return sourcestream.RawInput{MessageID: fmt.Sprintf("opcua-%d", expected), SourceID: sourceID,
					Trigger: sourcestream.SourceTrigger, Input: input, Plans: refs}
			case <-watchDone:
				t.Fatalf("shared watch exited: %v", watchErr)
			case <-deadline.C:
				t.Fatalf("device did not send %d", expected)
			}
		}
	}
	sampleCount := func(stream repo.Stream, value int) int64 {
		t.Helper()
		var count int64
		require.NoError(t, db.Model(&repo.UnsSample{}).
			Where("collection_id = ? AND record_id = ? AND stream_id = ? AND (data->>'temperature')::int = ?",
				collection.ID, record, strconv.FormatInt(stream.ID, 10), value).Count(&count).Error)
		return count
	}
	evidence := func(generation string) repo.StreamRolloutSample {
		t.Helper()
		_, sample, err := registry.StreamRolloutEvidence(ctx, center, actor, target, generation, first.ID)
		require.NoError(t, err)
		return sample
	}

	require.NoError(t, service.ProcessRaw(ctx, capture(31), sink))
	original := evidence("original")
	require.NotEmpty(t, original.EventID)
	queued := capture(32)
	queuedBytes, err := json.Marshal(queued)
	require.NoError(t, err)
	_, err = service.Disable(ctx, first.ID, first.Revision, false)
	require.NoError(t, err)
	first, err = registry.Stream(ctx, first.ID)
	require.NoError(t, err)
	require.Equal(t, "disabled", first.Status)
	stillPolling := capture(45)
	require.Len(t, stillPolling.Plans, 1)
	require.Equal(t, other.ID, stillPolling.Plans[0].StreamID)
	require.NoError(t, service.ProcessRaw(ctx, stillPolling, sink))
	require.Zero(t, sampleCount(first, 45))
	require.EqualValues(t, 1, sampleCount(other, 1045))
	unchangedSource, err := registry.Source(ctx, sourceID)
	require.NoError(t, err)
	require.Equal(t, source.Revision, unchangedSource.Revision)
	require.Equal(t, source.ConfigRevision, unchangedSource.ConfigRevision)
	require.Equal(t, source.DesiredState, unchangedSource.DesiredState)
	require.Equal(t, source.Document, unchangedSource.Document)
	t.Logf("B01 Stream %d disabled; Stream %d on Source %d continued with Sample 1045 before restarting the first Stream", first.ID, other.ID, sourceID)

	first = publish(ctx, first, 0)
	require.NotEqual(t, originalVersion, first.ActiveVersion)
	require.NoError(t, service.ProcessRaw(ctx, capture(48), sink))
	require.EqualValues(t, 1, sampleCount(first, 48))
	first = publish(withRelease("b", "rollback"), first, originalVersion)
	require.Equal(t, originalVersion, first.ActiveVersion)
	require.NoError(t, service.ActivateReadyProgramV2(ctx))
	unchangedRelease, err := registry.Stream(ctx, first.ID)
	require.NoError(t, err)
	require.Equal(t, first.Revision, unchangedRelease.Revision)

	releases, err := registry.ActiveStreamRolloutBindings(ctx)
	require.NoError(t, err)
	high := 32.0
	_, err = alarms.Put(collectionalarm.Rule{Kind: collectionalarm.KindThreshold, Enabled: true, Severity: "warning", High: &high,
		Binding: collectionalarm.Binding{StreamID: first.ID, VersionID: originalVersion, Generation: releases[first.ID].Identity,
			SourceID: sourceID, EntryID: entry, CollectionID: collection.ID, RecordID: record, Field: "temperature"}}, 0)
	require.NoError(t, err)
	plans, err := service.WatchPlans(ctx)
	require.NoError(t, err)
	service.UpdateCollectionAlarmStreams(plans)

	var delayed sourcestream.RawInput
	require.NoError(t, json.Unmarshal(queuedBytes, &delayed))
	require.NoError(t, service.ProcessRaw(ctx, delayed, sink))
	require.EqualValues(t, 1, sampleCount(first, 32))
	require.Empty(t, evidence("rollback").EventID, "delayed old generation must never prove the reactivated version")
	require.Equal(t, original, evidence("original"))

	require.NoError(t, service.ProcessRaw(ctx, capture(52), sink))
	require.EqualValues(t, 1, sampleCount(other, 1052))
	require.Zero(t, sampleCount(first, 52))
	require.Empty(t, evidence("rollback").EventID, "the same Collection and record from another Stream are insufficient")
	current := capture(61)
	require.NoError(t, service.ProcessRaw(ctx, current, sink))
	require.NoError(t, service.ProcessRaw(ctx, current, sink))
	result := evidence("rollback")
	require.NotEmpty(t, result.EventID)
	require.NotEqual(t, original.EventID, result.EventID)
	require.Equal(t, current.Input.ReceivedAt, result.InputReceivedAt)
	require.EqualValues(t, 1, sampleCount(first, 61))
	require.Eventually(t, func() bool { return len(alarms.PendingFor(center, 8)) > 0 }, time.Second, 5*time.Millisecond)
	alarmEvents := alarms.PendingFor(center, 8)
	require.Len(t, alarmEvents, 1, "stale, unrelated and duplicate Sample inputs do not create alarms")
	require.Equal(t, float64(61), *alarmEvents[0].Value)
	require.Equal(t, releases[first.ID].Identity, alarmEvents[0].Rule.Binding.Generation)
	run, err := registry.Run(ctx, result.RunID)
	require.NoError(t, err)
	require.Equal(t, first.ID, run.StreamID)
	require.Equal(t, originalVersion, run.VersionID)
	event, err := repo.NewStorageOutboxRepo(store).GetOutboxEvent(ctx, result.EventID)
	require.NoError(t, err)
	var delivery repo.CollectionStorageDelivery
	require.NoError(t, json.Unmarshal(event.Payload, &delivery))
	require.Equal(t, destination, delivery.Policy.TargetCollectionID)
	require.Equal(t, result.EventID, delivery.EventID)
	var deliveredSample unsmeta.IngestValue
	require.NoError(t, json.Unmarshal(delivery.Value, &deliveredSample))
	require.Equal(t, record, deliveredSample.RecordID)
	require.Equal(t, float64(61), deliveredSample.Sample["temperature"])
	require.Equal(t, result.SampleTime, deliveredSample.Time)
	require.Positive(t, notifications.Load())
	t.Logf("A02 old values 32 and 1052 did not prove the reactivated Stream; independent event %s came from %s and Sample 61 on Edge fixture %s", result.EventID, result.RunID, node)
}
