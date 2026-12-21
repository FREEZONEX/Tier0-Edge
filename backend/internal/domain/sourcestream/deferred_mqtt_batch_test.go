package sourcestream

import (
	"bytes"
	"context"
	"testing"
	"time"

	"backend/internal/repo"
	"backend/internal/streamexec"
	"github.com/stretchr/testify/require"
)

type deferredSessionExecutor struct {
	programV2RealExecutor
	dropFirst bool
}

func (e deferredSessionExecutor) ExecutePureProgramBatch(ctx context.Context, requests []streamexec.ProgramRequest) ([]streamexec.ProgramResult, error) {
	var input, output bytes.Buffer
	for i := range requests {
		message := streamexec.Exchange{Kind: "program-pure-start", Sequence: i + 1, ProgramRequest: &requests[i]}
		if i > 0 {
			message = streamexec.Exchange{Kind: "program-next", Sequence: i + 1, ProgramInput: &streamexec.PureProgramBatchInput{Input: requests[i].Input, Context: requests[i].Context}}
		}
		if err := streamexec.WriteExchange(&input, message); err != nil {
			return nil, err
		}
	}
	if err := streamexec.RunControlledProgramSession(ctx, &input, &output); err != nil {
		return nil, err
	}
	reader := streamexec.NewExchangeReader(&output)
	results := make([]streamexec.ProgramResult, len(requests))
	for i := range results {
		frame, err := reader.Read()
		if err != nil || frame.Kind != "program-result" || frame.ProgramResult == nil || frame.ProgramResult.Error != "" {
			return nil, streamexec.ErrInput
		}
		results[i] = *frame.ProgramResult
		results[i].Manifest = *requests[i].ExpectedManifest
		ready, err := reader.Read()
		if err != nil || ready.Kind != "program-ready" {
			return nil, streamexec.ErrOutput
		}
	}
	if e.dropFirst && len(results) > 0 {
		results[0].DeferredPublishes = nil
		results[0].DeferredDropped = 1
	}
	return results, nil
}

func TestDeferredMQTTFullQueueDoesNotBlockSamplesOrFleet(t *testing.T) {
	fixture := newDeferredMQTTFixture(t)
	require.NoError(t, fixture.store.UnsDB().Create(&repo.UnsRecord{CollectionID: fixture.collection, ID: "point", Data: []byte(`{}`), Revision: 1, CreatedAt: 1, UpdatedAt: 1}).Error)
	db := fixture.store.UnsDB()
	require.NoError(t, repo.SaveGlobalStorage(db, repo.GlobalStoragePolicy{ID: "edge", Mode: "both", CenterID: "full-queue-center", Revision: 1}))
	require.NoError(t, repo.SaveStorageSyncScope(db, repo.StorageSyncScope{ID: "edge", Mode: "selected", CollectionIDs: []string{fixture.collection}, Revision: 1}))
	runtime := &deferredTestRuntime{sourceEventTestRuntime: fixture.runtime, delivered: make(chan string, 2)}
	service := New(runtime, deferredSessionExecutor{}, "")
	defer service.Close()
	service.SetProgramUNS(nil, fixture.sink)
	require.NoError(t, service.StartProgramExecutions(fixture.ctx))
	require.NoError(t, repo.ConfigureResourceEventPublisher(db, func(context.Context, string, string, []byte) error { return nil }))
	queue := newDeferredMQTTQueue(fixture.ctx, 1, deferredMQTTQueueMaxBytes, service.sendDeferredMQTT)
	service.deferredMQTTMu.Lock()
	service.deferredMQTT = queue
	service.deferredMQTTMu.Unlock()
	batchID, raws := standardCollectorRaws(t, fixture, 2)
	raws[1].Input.ReceivedAt++
	require.NoError(t, service.ProcessStandardCollectorBatch(fixture.ctx, batchID, raws, fixture.sink))
	require.EqualValues(t, 2, sourceEventCount(t, fixture, "public.uns_sample"))
	require.EqualValues(t, 2, sourceEventCount(t, fixture, "public.uns_collection_storage_sample_backfill"))
	require.EqualValues(t, 2, queue.dropped.Load())
	require.Zero(t, queue.accepted.Load())
	select {
	case <-runtime.delivered:
		t.Fatal("a rejected group cannot publish")
	default:
	}
	require.NoError(t, service.ProcessStandardCollectorBatch(fixture.ctx, batchID, raws, fixture.sink))
	require.EqualValues(t, 2, queue.dropped.Load(), "replay must not drop or count the same MQTT messages again")
}

func TestDeferredMQTTCaptureDropIsCountedAfterCommit(t *testing.T) {
	fixture := newDeferredMQTTFixture(t)
	runtime := &deferredTestRuntime{sourceEventTestRuntime: fixture.runtime, delivered: make(chan string, 1)}
	service := New(runtime, deferredSessionExecutor{dropFirst: true}, "")
	defer service.Close()
	service.SetProgramUNS(nil, fixture.sink)
	require.NoError(t, service.StartProgramExecutions(fixture.ctx))
	require.NoError(t, repo.ConfigureResourceEventPublisher(fixture.store.UnsDB(), func(context.Context, string, string, []byte) error { return nil }))
	require.NoError(t, fixture.store.UnsDB().Create(&repo.UnsRecord{CollectionID: fixture.collection, ID: "point", Data: []byte(`{}`), Revision: 1, CreatedAt: 1, UpdatedAt: 1}).Error)
	batchID, raws := standardCollectorRaws(t, fixture, 1)
	require.NoError(t, service.ProcessStandardCollectorBatch(fixture.ctx, batchID, raws, fixture.sink))
	require.EqualValues(t, 1, sourceEventCount(t, fixture, "public.uns_sample"))
	service.deferredMQTTMu.Lock()
	q := service.deferredMQTT
	service.deferredMQTTMu.Unlock()
	require.NotNil(t, q)
	require.EqualValues(t, 1, q.capturedDrop.Load())
	require.NoError(t, service.ProcessStandardCollectorBatch(fixture.ctx, batchID, raws, fixture.sink))
	require.EqualValues(t, 1, q.capturedDrop.Load(), "replay must not count the same dropped call again")
}

func TestDeferredMQTTBatchCommitsThenDispatchesOnce(t *testing.T) {
	testDeferredMQTTBatchCommits(t, false)
}

func TestDeferredMQTTBatchCommitsFleetMirror(t *testing.T) {
	testDeferredMQTTBatchCommits(t, true)
}

func testDeferredMQTTBatchCommits(t *testing.T, mirror bool) {
	fixture := newDeferredMQTTFixture(t)
	require.NoError(t, fixture.store.UnsDB().Create(&repo.UnsRecord{CollectionID: fixture.collection, ID: "point", Data: []byte(`{}`), Revision: 1, CreatedAt: 1, UpdatedAt: 1}).Error)
	if mirror {
		db := fixture.store.UnsDB()
		require.NoError(t, repo.SaveGlobalStorage(db, repo.GlobalStoragePolicy{ID: "edge", Mode: "both", CenterID: "mqtt-test-center", Revision: 1}))
		require.NoError(t, repo.SaveStorageSyncScope(db, repo.StorageSyncScope{ID: "edge", Mode: "selected", CollectionIDs: []string{fixture.collection}, Revision: 1}))
	}
	runtime := &deferredTestRuntime{sourceEventTestRuntime: fixture.runtime, delivered: make(chan string, 4)}
	service := New(runtime, deferredSessionExecutor{}, "")
	defer service.Close()
	service.SetProgramUNS(nil, fixture.sink)
	require.NoError(t, service.StartProgramExecutions(fixture.ctx))
	require.NoError(t, repo.ConfigureResourceEventPublisher(fixture.store.UnsDB(), func(context.Context, string, string, []byte) error { return nil }))
	batchID, raws := standardCollectorRaws(t, fixture, 2)
	raws[1].Input.ReceivedAt++
	require.NoError(t, service.ProcessStandardCollectorBatch(fixture.ctx, batchID, raws, fixture.sink))
	require.EqualValues(t, 2, sourceEventCount(t, fixture, "public.uns_sample"))
	if mirror {
		require.EqualValues(t, 2, sourceEventCount(t, fixture, "public.uns_collection_storage_sample_backfill"))
		var matched int64
		require.NoError(t, fixture.store.UnsDB().Raw(`SELECT count(*) FROM public.uns_sample s
			JOIN public.uns_collection_storage_sample_backfill b
			ON b.collection_id=s.collection_id AND b.record_id=s.record_id AND b.sample_time=s.time
			WHERE s.edge_retention_generation::text=b.xmin::text`).Scan(&matched).Error)
		require.EqualValues(t, 2, matched, "Samples and Fleet intents must share the top-level transaction")
	}
	for range 2 {
		select {
		case resource := <-runtime.delivered:
			require.Equal(t, "mqtt:factory/out", resource)
		case <-time.After(5 * time.Second):
			t.Fatal("MQTT publication was not dispatched")
		}
	}
	require.NoError(t, service.ProcessStandardCollectorBatch(fixture.ctx, batchID, raws, fixture.sink))
	require.EqualValues(t, 2, sourceEventCount(t, fixture, "public.uns_sample"))
	if mirror {
		require.EqualValues(t, 2, sourceEventCount(t, fixture, "public.uns_collection_storage_sample_backfill"))
	}
	select {
	case <-runtime.delivered:
		t.Fatal("a committed batch replay dispatched MQTT again")
	case <-time.After(250 * time.Millisecond):
	}
}
