package sourcestream

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
	"backend/internal/streamexec"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func newStandardCollectorFixture(t *testing.T) sourceEventFixture {
	t.Helper()
	return sourceEventFixtureForProgram(t, programV2SourceFixture, func(collection, _, _ string) StreamDefinition {
		code := strings.NewReplacer("{{outputs}}", `  const output = api.uns.use({"collectionId":"`+collection+`","access":"write"});`,
			"{{resources}}", `["opcua:ns=2;s=temp"]`, "{{field}}", `"reading"`, "{{guard}}", "Number.isFinite(value)").Replace(standardCollectorForms["scalar"])
		def := programV2Definition(code)
		def.ProgramSources = []ProgramSourceBinding{{Alias: "points", SourceID: "8101", ConfigRevision: 1, Resources: []string{"opcua:ns=2;s=temp"},
			Acquisition: map[string]json.RawMessage{"pointIdentity": json.RawMessage("true"), "namespaceUris": json.RawMessage(`{"2":"urn:test:temp"}`), "samplingIntervalMs": json.RawMessage("1000")}}}
		return def
	})
}

func standardCollectorID(t *testing.T, expiry time.Time) string {
	t.Helper()
	var uuid [16]byte
	_, err := rand.Read(uuid[:])
	require.NoError(t, err)
	return repo.StreamRawMessageID(uuid[:], expiry)
}

func standardCollectorRaws(t *testing.T, f sourceEventFixture, n int) (string, []RawInput) {
	t.Helper()
	expiry := time.Now().Add(time.Hour)
	raws := make([]RawInput, n)
	for i := range raws {
		raws[i] = f.raw
		raws[i].MessageID = standardCollectorID(t, expiry)
		raws[i].Input.Data = map[string]any{"good": true, "recordId": fmt.Sprintf("point-%d", i), "value": i, "sampleTime": f.raw.Input.ReceivedAt + int64(i)}
	}
	return standardCollectorID(t, expiry), raws
}

type collectorPureBatchFunc func(context.Context, []streamexec.ProgramRequest) ([]streamexec.ProgramResult, error)

func (f collectorPureBatchFunc) ExecutePureProgramBatch(ctx context.Context, requests []streamexec.ProgramRequest) ([]streamexec.ProgramResult, error) {
	return f(ctx, requests)
}

func TestPartitionedCollectorWaitsForExecutionCapacity(t *testing.T) {
	service := &Service{collectorExecution: make(chan struct{}, 1)}
	entered := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	executor := collectorPureBatchFunc(func(ctx context.Context, requests []streamexec.ProgramRequest) ([]streamexec.ProgramResult, error) {
		calls.Add(1)
		close(entered)
		select {
		case <-release:
			return make([]streamexec.ProgramResult, len(requests)), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	requests := []streamexec.ProgramRequest{{}}
	done := make(chan error, 1)
	go func() {
		_, err := service.executeCollectorBatch(context.Background(), executor, requests, true, false)
		done <- err
	}()
	<-entered
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := service.executeCollectorBatch(ctx, executor, requests, true, false)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.EqualValues(t, 1, calls.Load(), "waiting work must not enter the saturated executor")
	close(release)
	require.NoError(t, <-done)
	require.Empty(t, service.collectorExecution)
}

func TestDeferredCollectorPureBatchSplitsRejectedWindows(t *testing.T) {
	var sizes []int
	executor := collectorPureBatchFunc(func(_ context.Context, requests []streamexec.ProgramRequest) ([]streamexec.ProgramResult, error) {
		sizes = append(sizes, len(requests))
		if len(requests) > 2 {
			return nil, streamexec.ErrInput
		}
		results := make([]streamexec.ProgramResult, len(requests))
		for i := range requests {
			results[i].Data = requests[i].Input
		}
		return results, nil
	})
	requests := make([]streamexec.ProgramRequest, 5)
	for i := range requests {
		requests[i].Input = json.RawMessage(fmt.Sprintf("%d", i))
	}
	results, err := executeCollectorPureBatch(context.Background(), executor, requests, true)
	require.NoError(t, err)
	require.Equal(t, []int{5, 2, 3, 1, 2}, sizes)
	require.Len(t, results, len(requests))
	for i := range results {
		require.Equal(t, requests[i].Input, results[i].Data)
	}
	sizes = nil
	_, err = executeCollectorPureBatch(context.Background(), executor, requests, false)
	require.ErrorIs(t, err, streamexec.ErrInput)
	require.Equal(t, []int{5}, sizes)
	sizes = nil
	executor = func(_ context.Context, requests []streamexec.ProgramRequest) ([]streamexec.ProgramResult, error) {
		sizes = append(sizes, len(requests))
		return nil, streamexec.ErrInput
	}
	_, err = executeCollectorPureBatch(context.Background(), executor, requests, true)
	require.ErrorIs(t, err, streamexec.ErrInput)
	require.Equal(t, []int{5, 2, 1}, sizes)
	failure := errors.New("transport failure")
	sizes = nil
	executor = func(_ context.Context, requests []streamexec.ProgramRequest) ([]streamexec.ProgramResult, error) {
		sizes = append(sizes, len(requests))
		return nil, failure
	}
	_, err = executeCollectorPureBatch(context.Background(), executor, requests, true)
	require.ErrorIs(t, err, failure)
	require.Equal(t, []int{5}, sizes)
	sizes = nil
	executor = func(_ context.Context, requests []streamexec.ProgramRequest) ([]streamexec.ProgramResult, error) {
		sizes = append(sizes, len(requests))
		if len(requests) > 2 {
			return nil, streamexec.ErrInput
		}
		return make([]streamexec.ProgramResult, len(requests)+1), nil
	}
	_, err = executeCollectorPureBatch(context.Background(), executor, requests, true)
	require.ErrorIs(t, err, streamexec.ErrOutput)
	require.Equal(t, []int{5, 2}, sizes, "a malformed sub-batch must stop before the remaining results")
}

// 真实点表脚本按轮提交，跨越 ADS 设备的 64 点分批边界，重投不能重复落库。
func TestStandardCollectorADSScalarRound(t *testing.T) {
	doc := standardEditorDocuments(t, "scalar-polls.json.gz")["ads"]
	f := sourceEventFixtureForProgram(t, func(t *testing.T, store *repo.Store, id int64) {
		conn := SourceDefinition{Name: "PLC", Protocol: ADS, RuntimeLocation: "local", Endpoint: "tcp://127.0.0.1:48898",
			Industrial: json.RawMessage(`{"sourceNetId":"1.2.3.4.1.1","targetNetId":"5.6.7.8.1.1","sourcePort":32905,"targetPort":851}`)}
		encoded, err := json.Marshal(conn)
		require.NoError(t, err)
		r := repo.NewSourceStreamRepo(store)
		row, err := r.CreateSource(t.Context(), repo.Source{ID: id, Name: conn.Name, Protocol: string(ADS), Document: string(encoded)})
		require.NoError(t, err)
		_, err = r.ChangeSource(t.Context(), id, row.Revision, func(_ *gorm.DB, item *repo.Source) error {
			item.DesiredState, item.Health = "enabled", "healthy"
			return nil
		})
		require.NoError(t, err)
	}, func(collection, _, _ string) StreamDefinition {
		def := programV2Definition(strings.ReplaceAll(doc.Script, "7a73d772-1e9a-43d0-93c3-121217025335", collection))
		def.ProgramSources = doc.Sources
		def.ProgramSources[0].SourceID, def.ProgramSources[0].ConfigRevision = "8101", 1
		return def
	})
	plans, err := f.service.Plans(f.ctx)
	require.NoError(t, err)
	plan := plans[0]
	require.Equal(t, 129, plan.ScalarPollSize())
	require.GreaterOrEqual(t, BatchCollectorInputBudget(plan), plan.ScalarPollSize())
	require.NoError(t, repo.ConfigureResourceEventPublisher(f.store.UnsDB(), func(context.Context, string, string, []byte) error { return nil }))
	batchID, raws := standardCollectorRaws(t, f, plan.ScalarPollSize())
	for i := range raws {
		raws[i].Input.ResourceRef = plan.Entry.ResourceRefs[i]
		raws[i].Input.Data = i - 64
	}
	for range 2 {
		require.NoError(t, f.service.ProcessStandardCollectorBatch(f.ctx, batchID, raws, f.sink))
	}
	require.EqualValues(t, 1, sourceEventCount(t, f, "public.uns_stream_batch_receipt"))
	require.EqualValues(t, len(raws), f.executor.calls.Load())
	var samples []repo.UnsSample
	require.NoError(t, f.store.UnsDB().Where("collection_id=?", f.collection).Find(&samples).Error)
	require.Len(t, samples, len(raws))
	for _, sample := range samples {
		n, err := strconv.Atoi(strings.TrimPrefix(sample.RecordID, "Speed"))
		require.NoError(t, err)
		require.JSONEq(t, fmt.Sprintf(`{"value":%d}`, n-64), string(sample.Data))
		require.Equal(t, raws[0].Input.ReceivedAt, sample.Time.UnixMilli())
	}
}

func TestStandardCollectorCommitsAndReplaysWholeEnvelope(t *testing.T) {
	f := newStandardCollectorFixture(t)
	plans, err := f.service.Plans(f.ctx)
	require.NoError(t, err)
	require.Equal(t, MaxRawSampleWindowSize, StandardCollectorMaxInputs(plans[0]))
	batchID, raws := standardCollectorRaws(t, f, 3)
	raws[1].Input.Data.(map[string]any)["good"] = false
	for i := range raws {
		raws[i].Input.Data.(map[string]any)["sampleTime"] = raws[i].Input.ReceivedAt - 10_000 + int64(i)*1000
	}
	var observed []repo.CommittedProgramSample
	require.NoError(t, repo.ConfigureProgramSampleObserver(f.store.UnsDB(),
		func(sample repo.CommittedProgramSample) bool { return !sample.ExecutionOnly },
		func(sample repo.CommittedProgramSample) { observed = append(observed, sample) },
		func() { t.Error("unexpected observer gap") }))
	transient := errors.New("notification consumer unavailable")
	var unavailable atomic.Bool
	unavailable.Store(true)
	seen := map[string]bool{}
	require.NoError(t, repo.ConfigureResourceEventPublisher(f.store.UnsDB(), func(_ context.Context, _, id string, _ []byte) error {
		if unavailable.Load() {
			return transient
		}
		require.False(t, seen[id])
		seen[id] = true
		return nil
	}))
	process := func() error { return f.service.ProcessStandardCollectorBatch(f.ctx, batchID, raws, f.sink) }
	require.Error(t, process())
	require.EqualValues(t, 2, sourceEventCount(t, f, "public.uns_sample"))
	require.EqualValues(t, 2, sourceEventCount(t, f, "public.uns_record"))
	require.EqualValues(t, 1, sourceEventCount(t, f, "public.uns_stream_batch_receipt"))
	require.Zero(t, sourceEventCount(t, f, "public.uns_stream_commit_receipt"))
	require.EqualValues(t, 3, f.executor.calls.Load())
	require.Len(t, observed, 2, "the committed Samples are observed even while notification publication retries")
	for i, sourceIndex := range []int{0, 2} {
		input := raws[sourceIndex].Input
		expectedTime := input.Data.(map[string]any)["sampleTime"].(int64)
		require.Equal(t, fmt.Sprintf("point-%d", sourceIndex), observed[i].RecordID)
		require.Equal(t, input.ReceivedAt, observed[i].ReceivedAt)
		require.Equal(t, expectedTime, observed[i].SampleTimeMS)
		var sample repo.UnsSample
		require.NoError(t, f.store.UnsDB().Where("collection_id=? AND record_id=?", f.collection, observed[i].RecordID).First(&sample).Error)
		require.Equal(t, expectedTime, sample.Time.UnixMilli())
	}
	unavailable.Store(false)
	require.NoError(t, process())
	require.Len(t, seen, 2)
	require.NoError(t, process())
	require.EqualValues(t, 3, f.executor.calls.Load())
	require.EqualValues(t, 2, sourceEventCount(t, f, "public.uns_sample"))
	require.Len(t, seen, 2)
	require.Len(t, observed, 2, "replaying the committed batch must not repeat alarm observations")
	raws[0].Input.ReceivedAt++
	require.ErrorIs(t, process(), repo.ErrConflict)
	raws[0].Input.ReceivedAt--
	raws[0], raws[1] = raws[1], raws[0]
	require.ErrorIs(t, process(), repo.ErrConflict)
}

func TestCollectorBatchOutcomeDistinguishesReplay(t *testing.T) {
	f := newStandardCollectorFixture(t)
	unavailable := true
	require.NoError(t, repo.ConfigureResourceEventPublisher(f.store.UnsDB(), func(context.Context, string, string, []byte) error {
		if unavailable {
			return errors.New("notifications unavailable")
		}
		return nil
	}))
	batchID, raws := standardCollectorRaws(t, f, 1)
	ref := raws[0].Plans[0]
	version, err := repo.NewSourceStreamRepo(f.ctx).Version(f.ctx, ref.StreamID, ref.VersionID)
	require.NoError(t, err)
	bindings, err := version.ProgramV2Bindings()
	require.NoError(t, err)
	ctx, owner, release, err := f.service.acquireProgramExecution(f.ctx)
	require.NoError(t, err)
	defer release()
	payload := fmt.Sprintf(`{"recordId":"point-0","mode":"upsert","record":{},"sample":{"value":1},"time":%d}`, raws[0].Input.ReceivedAt)
	commit, err := collectorCommit(programOutputBindings(bindings), raws[0], ref, version, owner, []streamexec.ProgramOutput{{CollectionID: f.collection, Data: json.RawMessage(payload)}})
	require.NoError(t, err)
	key := repo.ProgramSourceBatchKey{StreamID: ref.StreamID, VersionID: ref.VersionID, EntryID: ref.EntryID, BatchID: batchID}
	fingerprint := strings.Repeat("a", 64)
	dispatches := 0
	dispatch := func() {
		dispatches++
		require.EqualValues(t, 1, sourceEventCount(t, f, "public.uns_sample"), "dispatch must run after the transaction commits")
	}
	created, err := unsmeta.CommitStandardCollectorBatchWithDispatch(ctx, key, fingerprint, []unsmeta.SourceSampleCommit{commit}, false, dispatch)
	require.ErrorIs(t, err, repo.ErrProgramSourceBatchNotificationPending)
	require.True(t, created)
	require.Equal(t, 1, dispatches, "notification failure cannot prevent scheduling the side effect")
	unavailable = false
	created, err = unsmeta.CommitStandardCollectorBatchWithDispatch(ctx, key, fingerprint, []unsmeta.SourceSampleCommit{commit}, false, dispatch)
	require.NoError(t, err)
	require.False(t, created, "a replay cannot claim a second side effect")
	require.Equal(t, 1, dispatches)
	require.EqualValues(t, 1, sourceEventCount(t, f, "public.uns_sample"))
}

func TestCollectorGroupCommitsAtomicallyAndReplays(t *testing.T) {
	f := newStandardCollectorFixture(t)
	unavailable := false
	require.NoError(t, repo.ConfigureResourceEventPublisher(f.store.UnsDB(), func(context.Context, string, string, []byte) error {
		if unavailable {
			return errors.New("notifications unavailable")
		}
		return nil
	}))
	ctx, owner, release, err := f.service.acquireProgramExecution(f.ctx)
	require.NoError(t, err)
	defer release()
	ctx = unsmeta.WithIndependentCollectorPartition(ctx)
	var entries []unsmeta.SealedCollectorGroupEntry
	dispatches := 0
	for i := range 2 {
		batchID, raws := standardCollectorRaws(t, f, 1)
		ref := raws[0].Plans[0]
		version, err := repo.NewSourceStreamRepo(ctx).Version(ctx, ref.StreamID, ref.VersionID)
		require.NoError(t, err)
		bindings, err := version.ProgramV2Bindings()
		require.NoError(t, err)
		payload := fmt.Sprintf(`{"recordId":"point-%d","mode":"upsert","record":{},"sample":{"value":%d},"time":%d}`, i, i+1, raws[0].Input.ReceivedAt)
		commit, err := collectorCommit(programOutputBindings(bindings), raws[0], ref, version, owner, []streamexec.ProgramOutput{{CollectionID: f.collection, Data: json.RawMessage(payload)}})
		require.NoError(t, err)
		entries = append(entries, unsmeta.SealedCollectorGroupEntry{
			Key:         repo.ProgramSourceBatchKey{StreamID: ref.StreamID, VersionID: ref.VersionID, EntryID: ref.EntryID, BatchID: batchID},
			Fingerprint: strings.Repeat(string(rune('a'+i)), 64), Commits: []unsmeta.SourceSampleCommit{commit},
			Dispatch: func() { dispatches++; require.EqualValues(t, 2, sourceEventCount(t, f, "public.uns_sample")) },
		})
	}
	validFingerprint := entries[1].Fingerprint
	entries[1].Fingerprint = strings.Repeat("g", 64)
	created, err := unsmeta.CommitSealedCollectorGroup(ctx, entries)
	require.Error(t, err)
	require.Nil(t, created)
	require.Zero(t, dispatches)
	require.Zero(t, sourceEventCount(t, f, "public.uns_sample"))
	require.Zero(t, sourceEventCount(t, f, "public.uns_stream_batch_receipt"))
	entries[1].Fingerprint = validFingerprint
	originalClaim := entries[1].Commits[0].Claim
	for name, mutate := range map[string]func(*repo.ProgramSourceSampleClaim){
		"owner":   func(claim *repo.ProgramSourceSampleClaim) { claim.OwnerID = "different" },
		"version": func(claim *repo.ProgramSourceSampleClaim) { claim.Version.SourceManifest += " " },
		"source":  func(claim *repo.ProgramSourceSampleClaim) { claim.Run.SourceID++ },
		"model":   func(claim *repo.ProgramSourceSampleClaim) { claim.Run.Model = "other" },
	} {
		t.Run(name, func(t *testing.T) {
			entries[1].Commits[0].Claim = originalClaim
			mutate(&entries[1].Commits[0].Claim)
			_, err := unsmeta.CommitSealedCollectorGroup(ctx, entries)
			require.Error(t, err)
			require.Zero(t, sourceEventCount(t, f, "public.uns_sample"))
			require.Zero(t, sourceEventCount(t, f, "public.uns_stream_batch_receipt"))
		})
	}
	entries[1].Commits[0].Claim = originalClaim
	unavailable = true
	created, err = unsmeta.CommitSealedCollectorGroup(ctx, entries)
	require.ErrorIs(t, err, repo.ErrProgramSourceBatchNotificationPending)
	require.Equal(t, []bool{true, true}, created)
	require.Equal(t, 2, dispatches)
	require.EqualValues(t, 2, sourceEventCount(t, f, "public.uns_sample"))
	unavailable = false
	created, err = unsmeta.CommitSealedCollectorGroup(ctx, entries)
	require.NoError(t, err)
	require.Equal(t, []bool{false, false}, created)
	require.Equal(t, 2, dispatches)
	require.EqualValues(t, 2, sourceEventCount(t, f, "public.uns_sample"))
	require.NoError(t, f.store.UnsDB().Transaction(func(tx *gorm.DB) error {
		_, err := unsmeta.CommitSealedCollectorGroup(repo.WithUnsTransaction(ctx, tx), entries)
		require.ErrorIs(t, err, unsmeta.ErrInvalid)
		return nil
	}))
	require.Equal(t, 2, dispatches)
	entries[1].Fingerprint = strings.Repeat("c", 64)
	created, err = unsmeta.CommitSealedCollectorGroup(ctx, entries)
	require.ErrorIs(t, err, repo.ErrConflict)
	require.Nil(t, created)
	require.Equal(t, 2, dispatches)
	require.EqualValues(t, 2, sourceEventCount(t, f, "public.uns_sample"))
}

func TestStandardCollectorGroupPreservesAtomicityAndReplay(t *testing.T) {
	f := sourceEventFixtureForProgram(t, programV2SourceFixture, func(collection, _, _ string) StreamDefinition {
		code := fmt.Sprintf(`module.exports=api=>{const source=api.sources.use('points');const target=api.uns.use({collectionId:%q,access:'write'});api.stream.onMessage({id:'collect',source,resourceRefs:['opcua:ns=2;s=temp']},async ctx=>{const p=ctx.input;await target.write({recordId:p.recordId,sample:{value:p.value},time:p.sampleTime});});};`, collection)
		def := programV2Definition(code)
		def.ProgramSources = []ProgramSourceBinding{{Alias: "points", SourceID: "8101", ConfigRevision: 1, Resources: []string{"opcua:ns=2;s=temp"}, Acquisition: map[string]json.RawMessage{"pointIdentity": json.RawMessage(`true`), "namespaceUris": json.RawMessage(`{"2":"urn:test"}`)}}}
		return def
	})
	require.NoError(t, repo.ConfigureResourceEventPublisher(f.store.UnsDB(), func(context.Context, string, string, []byte) error { return nil }))
	ctx := WithPartitionedCollectorLane(f.ctx, 0)
	point := strings.Repeat("00", 32)
	require.NoError(t, f.store.UnsDB().Create(&repo.UnsRecord{CollectionID: f.collection, ID: point, Data: []byte(`{}`), Revision: 1, CreatedAt: 1, UpdatedAt: 1}).Error)
	batches := make([]CollectorInputBatch, 2)
	for i := range batches {
		raw := f.raw
		raw.MessageID = repo.StreamDurableRawMessageID(bytes.Repeat([]byte{byte(i + 1)}, 16))
		raw.Input.ReceivedAt += int64(i)
		raw.Input.Data = map[string]any{"good": true, "recordId": point, "value": i + 1, "sampleTime": raw.Input.ReceivedAt}
		batches[i] = CollectorInputBatch{BatchID: repo.StreamDurableRawMessageID(bytes.Repeat([]byte{byte(i + 11)}, 16)), Inputs: []RawInput{raw}}
	}
	bad := append([]CollectorInputBatch(nil), batches...)
	bad[1].Inputs = append([]RawInput(nil), batches[1].Inputs...)
	bad[1].Inputs[0].Input.ResourceRef = "opcua:wrong"
	require.Error(t, f.service.ProcessStandardCollectorGroup(ctx, bad, f.sink))
	require.Zero(t, sourceEventCount(t, f, "public.uns_sample"))
	require.Zero(t, sourceEventCount(t, f, "public.uns_stream_batch_receipt"))
	require.NoError(t, f.service.ProcessStandardCollectorGroup(ctx, batches, f.sink))
	require.EqualValues(t, 2, sourceEventCount(t, f, "public.uns_sample"))
	require.EqualValues(t, 2, sourceEventCount(t, f, "public.uns_stream_batch_receipt"))
	var samples []repo.UnsSample
	require.NoError(t, f.store.UnsDB().Where("collection_id=? AND record_id=?", f.collection, point).Order("time").Find(&samples).Error)
	require.Len(t, samples, 2)
	require.JSONEq(t, `{"value":1}`, string(samples[0].Data))
	require.JSONEq(t, `{"value":2}`, string(samples[1].Data))
	require.ErrorIs(t, f.service.ProcessStandardCollectorGroup(ctx, batches, f.sink), ErrBatchUnsupported)
	for _, batch := range batches {
		require.NoError(t, f.service.ProcessStandardCollectorBatch(ctx, batch.BatchID, batch.Inputs, f.sink))
	}
	require.EqualValues(t, 2, sourceEventCount(t, f, "public.uns_sample"))

	fresh := make([]CollectorInputBatch, 2)
	for i := range fresh {
		raw := f.raw
		raw.MessageID = repo.StreamDurableRawMessageID(bytes.Repeat([]byte{byte(i + 31)}, 16))
		raw.Input.ReceivedAt += int64(i + 100)
		raw.Input.Data = map[string]any{"good": true, "recordId": point, "value": i + 3, "sampleTime": raw.Input.ReceivedAt}
		fresh[i] = CollectorInputBatch{BatchID: repo.StreamDurableRawMessageID(bytes.Repeat([]byte{byte(i + 41)}, 16)), Inputs: []RawInput{raw}}
	}
	require.ErrorIs(t, f.service.ProcessStandardCollectorGroup(ctx, []CollectorInputBatch{fresh[0], batches[1]}, f.sink), ErrBatchUnsupported)
	require.EqualValues(t, 2, sourceEventCount(t, f, "public.uns_sample"))
	require.EqualValues(t, 2, sourceEventCount(t, f, "public.uns_stream_batch_receipt"))
	previousCalls := f.executor.calls.Load()
	mutation := make(chan error, 1)
	f.executor.after = func() {
		if f.executor.calls.Load() != previousCalls+2 {
			return
		}
		r := repo.NewSourceStreamRepo(f.store)
		source, err := r.Source(ctx, f.raw.SourceID)
		if err == nil {
			_, err = r.ChangeSource(ctx, source.ID, source.Revision, func(_ *gorm.DB, item *repo.Source) error {
				item.DesiredState = "disabled"
				return nil
			})
		}
		mutation <- err
	}
	err := f.service.ProcessStandardCollectorGroup(ctx, fresh, f.sink)
	require.Error(t, err, "source revocation during preparation must fence the entire group")
	select {
	case err := <-mutation:
		require.NoError(t, err)
	default:
		t.Fatal("source revocation was not exercised")
	}
	require.EqualValues(t, 2, sourceEventCount(t, f, "public.uns_sample"))
	require.EqualValues(t, 2, sourceEventCount(t, f, "public.uns_stream_batch_receipt"))

	r := repo.NewSourceStreamRepo(f.store)
	source, err := r.Source(ctx, f.raw.SourceID)
	require.NoError(t, err)
	_, err = r.ChangeSource(ctx, source.ID, source.Revision, func(_ *gorm.DB, item *repo.Source) error {
		item.DesiredState = "enabled"
		return nil
	})
	require.NoError(t, err)
	for i := range fresh {
		fresh[i].BatchID = repo.StreamDurableRawMessageID(bytes.Repeat([]byte{byte(i + 51)}, 16))
		fresh[i].Inputs[0].MessageID = repo.StreamDurableRawMessageID(bytes.Repeat([]byte{byte(i + 61)}, 16))
	}
	previousCalls = f.executor.calls.Load()
	f.executor.after = func() {
		if f.executor.calls.Load() == previousCalls+2 {
			mutation <- f.store.UnsDB().Exec(`UPDATE public.uns_meta SET data=jsonb_set(data, '{activatedAt}', '1'::jsonb) WHERE kind='source_plan' AND id=?`, strconv.FormatInt(f.raw.Plans[0].VersionID, 10)).Error
		}
	}
	err = f.service.ProcessStandardCollectorGroup(ctx, fresh, f.sink)
	require.ErrorIs(t, err, repo.ErrConflict, "a version changed during preparation must fence the entire group")
	select {
	case err := <-mutation:
		require.NoError(t, err)
	default:
		t.Fatal("version change was not exercised")
	}
	require.EqualValues(t, 2, sourceEventCount(t, f, "public.uns_sample"))
	require.EqualValues(t, 2, sourceEventCount(t, f, "public.uns_stream_batch_receipt"))
}

type partitionTrackingExecutor struct {
	*sourceEventTestExecutor
	lanes chan int
}

func (e *partitionTrackingExecutor) ExecuteProgram(ctx context.Context, request streamexec.ProgramRequest, host streamexec.ProgramHost) (streamexec.ProgramResult, error) {
	if !request.CheckOnly && request.EntryID == "collect" {
		lane, ok := ctx.Value(partitionedCollectorLaneKey{}).(int)
		if !ok {
			lane = -1
		}
		e.lanes <- lane
	}
	return e.sourceEventTestExecutor.ExecuteProgram(ctx, request, host)
}

func TestCollectorGroupCommitsIndependentPartitionsAndReplays(t *testing.T) {
	f := sourceEventFixtureForProgram(t, programV2SourceFixture, func(collection, _, _ string) StreamDefinition {
		code := fmt.Sprintf(`module.exports=api=>{const source=api.sources.use('points');const target=api.uns.use({collectionId:%q,access:'write'});api.stream.onMessage({id:'collect',source,resourceRefs:['opcua:ns=2;s=temp']},async ctx=>{const p=ctx.input;await target.write({recordId:p.recordId,sample:{value:p.value},time:p.sampleTime});});};`, collection)
		def := programV2Definition(code)
		def.ProgramSources = []ProgramSourceBinding{{Alias: "points", SourceID: "8101", ConfigRevision: 1, Resources: []string{"opcua:ns=2;s=temp"}, Acquisition: map[string]json.RawMessage{"pointIdentity": json.RawMessage(`true`), "namespaceUris": json.RawMessage(`{"2":"urn:test"}`)}}}
		return def
	})
	require.NoError(t, repo.ConfigureResourceEventPublisher(f.store.UnsDB(), func(context.Context, string, string, []byte) error { return nil }))
	batches := make([]CollectorInputBatch, 2)
	for i := range batches {
		point := fmt.Sprintf("%02x%062x", i, i)
		require.NoError(t, f.store.UnsDB().Create(&repo.UnsRecord{CollectionID: f.collection, ID: point, Data: []byte(`{}`), Revision: 1, CreatedAt: 1, UpdatedAt: 1}).Error)
		raw := f.raw
		raw.MessageID = repo.StreamDurableRawMessageID(bytes.Repeat([]byte{byte(i + 1)}, 16))
		raw.Input.Data = map[string]any{"good": true, "recordId": point, "value": i + 1, "sampleTime": raw.Input.ReceivedAt}
		partition := i
		batches[i] = CollectorInputBatch{BatchID: repo.StreamDurableRawMessageID(bytes.Repeat([]byte{byte(i + 11)}, 16)), Inputs: []RawInput{raw}, Partition: &partition}
	}
	ctx := WithPartitionedCollectorLane(f.ctx, 0)
	bad := append([]CollectorInputBatch(nil), batches...)
	bad[1].Inputs = append([]RawInput(nil), batches[1].Inputs...)
	bad[1].Inputs[0].Input.ResourceRef = "opcua:wrong"
	require.Error(t, f.service.ProcessStandardCollectorGroup(ctx, bad, f.sink))
	require.Zero(t, sourceEventCount(t, f, "public.uns_sample"))
	require.Zero(t, sourceEventCount(t, f, "public.uns_stream_batch_receipt"))
	tracking := &partitionTrackingExecutor{sourceEventTestExecutor: f.executor, lanes: make(chan int, len(batches))}
	f.service.executor = tracking
	require.NoError(t, f.service.ProcessStandardCollectorGroup(ctx, batches, f.sink))
	require.Equal(t, 0, <-tracking.lanes)
	require.Equal(t, 1, <-tracking.lanes)
	for i, batch := range batches {
		require.NoError(t, f.service.ProcessStandardCollectorBatch(WithPartitionedCollectorLane(f.ctx, i), batch.BatchID, batch.Inputs, f.sink))
	}
	require.EqualValues(t, 2, sourceEventCount(t, f, "public.uns_sample"))
	require.EqualValues(t, 2, sourceEventCount(t, f, "public.uns_stream_batch_receipt"))
}

func TestDurableCollectorCommitsAndReplaysWholeEnvelope(t *testing.T) {
	f := newStandardCollectorFixture(t)
	require.NoError(t, repo.ConfigureResourceEventPublisher(f.store.UnsDB(), func(context.Context, string, string, []byte) error { return nil }))
	_, raws := standardCollectorRaws(t, f, 3)
	newID := func() string {
		var id [16]byte
		_, err := rand.Read(id[:])
		require.NoError(t, err)
		return repo.StreamDurableRawMessageID(id[:])
	}
	batchID := newID()
	for i := range raws {
		raws[i].MessageID = newID()
	}
	process := func() error { return f.service.ProcessStandardCollectorBatch(f.ctx, batchID, raws, f.sink) }
	require.NoError(t, process())
	require.NoError(t, process())
	require.EqualValues(t, 3, sourceEventCount(t, f, "public.uns_sample"))
	require.EqualValues(t, 1, sourceEventCount(t, f, "public.uns_stream_batch_receipt"))
	raws[0].Input.ReceivedAt++
	require.ErrorIs(t, process(), repo.ErrConflict)
	raws[0].Input.ReceivedAt--
	raws[0].MessageID = standardCollectorID(t, time.Now().Add(time.Hour))
	require.ErrorIs(t, process(), repo.ErrInvalidArgument, "a durable batch cannot contain expiring members")
}

func TestCustomCollectorMirrorsBatchAndPreservesContext(t *testing.T) {
	f := sourceEventFixtureForProgram(t, programV2SourceFixture, func(collection, _, _ string) StreamDefinition {
		code := fmt.Sprintf(`module.exports=api=>{
			const source=api.sources.use('points');
			const output=api.uns.use({collectionId:%q,access:'write'});
			api.stream.onMessage({id:'collect',source,resourceRefs:['opcua:ns=2;s=temp']},async ctx=>{
				await output.write({recordId:ctx.input.recordId,mode:'upsert',
					record:{source:ctx.sourceId,stream:ctx.streamId,version:ctx.versionId,run:ctx.runId,topic:ctx.topicId,dryRun:ctx.dryRun},
					sample:{value:ctx.input.value,unit:ctx.input.unit?.symbol||''},time:ctx.input.sampleTime});
			});};`, collection)
		def := programV2Definition(code)
		def.ProgramSources = []ProgramSourceBinding{{Alias: "points", SourceID: "8101", ConfigRevision: 1, Resources: []string{"opcua:ns=2;s=temp"}}}
		return def
	})
	db := f.store.UnsDB()
	require.NoError(t, repo.ConfigureResourceEventPublisher(db, func(context.Context, string, string, []byte) error { return nil }))
	require.NoError(t, repo.SaveGlobalStorage(db, repo.GlobalStoragePolicy{ID: "edge", Mode: "both", CenterID: "custom-center", Revision: 1}))
	require.NoError(t, repo.SaveStorageSyncScope(db, repo.StorageSyncScope{ID: "edge", Mode: "selected", CollectionIDs: []string{f.collection}, Revision: 1}))
	plans, err := f.service.Plans(f.ctx)
	require.NoError(t, err)
	require.Len(t, plans, 1)
	require.False(t, IsStandardCollectorPlan(plans[0]))
	require.True(t, IsBatchableSourcePlan(plans[0]))
	eligible, err := CollectorBatchStorageSupported(f.ctx, plans[0])
	require.NoError(t, err)
	require.True(t, eligible)
	batchID, raws := standardCollectorRaws(t, f, 2)
	for i := range raws {
		raws[i].Input.Data.(map[string]any)["unit"] = map[string]any{"symbol": "V"}
	}
	require.NoError(t, f.service.ProcessStandardCollectorBatch(f.ctx, batchID, raws, f.sink))
	require.NoError(t, f.service.ProcessStandardCollectorBatch(f.ctx, batchID, raws, f.sink))
	require.EqualValues(t, 2, sourceEventCount(t, f, "public.uns_record"))
	require.EqualValues(t, 2, sourceEventCount(t, f, "public.uns_sample"))
	require.EqualValues(t, 2, sourceEventCount(t, f, "public.uns_collection_storage_record_backfill"))
	require.EqualValues(t, 2, sourceEventCount(t, f, "public.uns_collection_storage_sample_backfill"))
	var record repo.UnsRecord
	require.NoError(t, db.Where("collection_id=? AND id=?", f.collection, "point-0").First(&record).Error)
	var data map[string]any
	require.NoError(t, json.Unmarshal(record.Data, &data))
	ref := plans[0].ExecutionRef
	require.Equal(t, "8101", data["source"])
	require.Equal(t, fmt.Sprint(ref.StreamID), data["stream"])
	require.Equal(t, fmt.Sprint(ref.VersionID), data["version"])
	require.Equal(t, repo.ProgramRunIdentity(raws[0].MessageID, ref.StreamID, ref.VersionID, ref.EntryID), data["run"])
	require.Equal(t, "0", data["topic"])
	require.Equal(t, false, data["dryRun"])
}

func TestStandardCollectorKeepsCollectingWithFleetBacklog(t *testing.T) {
	f := sourceEventFixtureForProgram(t, programV2SourceFixture, func(collection, _, _ string) StreamDefinition {
		code := strings.NewReplacer("{{outputs}}", `  const output = api.uns.use({"collectionId":"`+collection+`","access":"write"});`,
			"{{resources}}", `["opcua:ns=2;s=temp"]`, "{{names}}", `{}`).Replace(standardCollectorForms["point"])
		def := programV2Definition(code)
		def.ProgramSources = []ProgramSourceBinding{{Alias: "points", SourceID: "8101", ConfigRevision: 1, Resources: []string{"opcua:ns=2;s=temp"},
			Acquisition: map[string]json.RawMessage{"pointIdentity": json.RawMessage("true"), "namespaceUris": json.RawMessage(`{"2":"urn:test:temp"}`), "samplingIntervalMs": json.RawMessage("1000")}}}
		return def
	})
	db := f.store.UnsDB()
	const center, target, capacityEvent = "collector-center", "collector-target", "collector-queue-capacity"
	require.NoError(t, repo.ConfigureResourceEventPublisher(db, func(context.Context, string, string, []byte) error { return nil }))
	require.NoError(t, repo.SaveGlobalStorage(db, repo.GlobalStoragePolicy{ID: "edge", Mode: "both", CenterID: center, Revision: 1}))
	require.NoError(t, repo.SaveStorageSyncScope(db, repo.StorageSyncScope{ID: "edge", Mode: "selected", CollectionIDs: []string{f.collection}, Revision: 1}))
	require.NoError(t, repo.NewStorageOutboxRepo(db).EnqueueOutbox(f.ctx, repo.OutboxEvent{
		EventID: capacityEvent, EventType: repo.CollectionStorageEvent, AggregateID: "capacity", Payload: json.RawMessage(`{}`),
	}))
	require.NoError(t, db.Exec("UPDATE public.uns_storage_queue_budget SET max_events=1 WHERE budget_id='collection-storage'").Error)
	plans, err := f.service.Plans(f.ctx)
	require.NoError(t, err)
	require.Len(t, plans, 1)
	require.True(t, IsStandardCollectorPlan(plans[0]))
	eligible, err := CollectorBatchStorageSupported(f.ctx, plans[0])
	require.NoError(t, err)
	require.True(t, eligible, "the standard collector remains eligible before center mapping")
	require.NoError(t, db.Exec(`
		CREATE TABLE collector_write_transactions (relation text NOT NULL, tx xid8 NOT NULL);
		CREATE FUNCTION collector_write_transaction() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN
				INSERT INTO collector_write_transactions VALUES (TG_TABLE_NAME, pg_current_xact_id());
				RETURN NULL;
			END;
		$$;
		CREATE TRIGGER collector_write_transaction AFTER INSERT ON public.uns_record
			FOR EACH STATEMENT EXECUTE FUNCTION collector_write_transaction();
		CREATE TRIGGER collector_write_transaction AFTER INSERT ON public.uns_sample
			FOR EACH STATEMENT EXECUTE FUNCTION collector_write_transaction();
		CREATE TRIGGER collector_write_transaction AFTER INSERT ON public.uns_collection_storage_record_backfill
			FOR EACH STATEMENT EXECUTE FUNCTION collector_write_transaction();
		CREATE TRIGGER collector_write_transaction AFTER INSERT ON public.uns_collection_storage_sample_backfill
			FOR EACH STATEMENT EXECUTE FUNCTION collector_write_transaction();`).Error)

	batchID, raws := standardCollectorRaws(t, f, 4)
	setPoint := func(raw RawInput, recordID, unit string) {
		data := raw.Input.Data.(map[string]any)
		data["recordId"] = recordID
		data["nodeId"] = "ns=2;s=" + recordID
		data["namespaceUri"] = "urn:test:temp"
		data["engineeringUnit"] = map[string]any{"symbol": unit}
	}
	// The second revision and third unchanged observation share the same Record ID.
	setPoint(raws[0], "point-0", "V")
	setPoint(raws[1], "point-0", "mV")
	setPoint(raws[2], "point-0", "mV")
	setPoint(raws[3], "point-1", "A")
	process := func() error { return f.service.ProcessStandardCollectorBatch(f.ctx, batchID, raws, f.sink) }
	require.NoError(t, process(), "an unconfirmed center mapping and a full queue must not reject the local batch")
	require.NoError(t, process(), "the same RAW envelope may be redelivered after its commit")
	require.EqualValues(t, 4, f.executor.calls.Load())
	require.EqualValues(t, 2, sourceEventCount(t, f, "public.uns_record"))
	require.EqualValues(t, 4, sourceEventCount(t, f, "public.uns_sample"))
	require.EqualValues(t, 1, sourceEventCount(t, f, "public.uns_stream_batch_receipt"))
	require.EqualValues(t, 3, sourceEventCount(t, f, "public.uns_collection_storage_record_backfill"))
	require.EqualValues(t, 4, sourceEventCount(t, f, "public.uns_collection_storage_sample_backfill"))
	require.EqualValues(t, 1, sourceEventCount(t, f, "public.uns_collection_storage_outbox"), "only the unrelated capacity event occupies the queue")
	var receipt struct{ LocalInputs, CommittedWrites int64 }
	require.NoError(t, db.Table("public.uns_stream_batch_receipt").Select("local_inputs", "committed_writes").Take(&receipt).Error)
	require.EqualValues(t, 4, receipt.LocalInputs)
	require.Zero(t, receipt.CommittedWrites, "local acceptance must not be reported as a confirmed Center write")

	var writes struct{ Tables, Transactions int64 }
	require.NoError(t, db.Raw("SELECT count(DISTINCT relation) AS tables, count(DISTINCT tx) AS transactions FROM collector_write_transactions").Scan(&writes).Error)
	require.EqualValues(t, 4, writes.Tables)
	require.EqualValues(t, 1, writes.Transactions, "local writes and both durable registrations belong to one transaction")

	badID, bad := standardCollectorRaws(t, f, 2)
	setPoint(bad[0], "must-rollback", "V")
	setPoint(bad[1], "invalid/record", "V")
	require.Error(t, f.service.ProcessStandardCollectorBatch(f.ctx, badID, bad, f.sink))
	require.EqualValues(t, 2, sourceEventCount(t, f, "public.uns_record"))
	require.EqualValues(t, 4, sourceEventCount(t, f, "public.uns_sample"))
	require.EqualValues(t, 3, sourceEventCount(t, f, "public.uns_collection_storage_record_backfill"))
	require.EqualValues(t, 4, sourceEventCount(t, f, "public.uns_collection_storage_sample_backfill"))

	// The backfill job starts with a new connection pool and no in-memory
	// state from ingestion. It can reconstruct both deliveries from PostgreSQL.
	freshDB, err := gorm.Open(postgres.Open(f.dsn), &gorm.Config{
		SkipDefaultTransaction: true,
		Logger:                 db.Logger,
	})
	require.NoError(t, err)
	freshPool, err := freshDB.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, freshPool.Close()) })
	backfill := repo.WithUnsTransaction(context.Background(), freshDB)
	collection, err := repo.NewUnsMetaRepo(backfill).Get(backfill, f.collection, false, "collection")
	require.NoError(t, err)
	require.NoError(t, freshDB.Create(&repo.StorageCollectionMapping{CollectionID: f.collection, CenterID: center,
		TargetCollectionID: target, SourceRevision: collection.Revision, TargetRevision: 1}).Error)
	candidate, err := repo.NextCollectionRecordBackfillDestination(backfill)
	require.NoError(t, err)
	require.Equal(t, target, candidate.TargetCollectionID)
	binding, err := repo.ClaimCollectionSampleBackfill(freshDB)
	require.NoError(t, err)
	require.NotEmpty(t, binding.ID)
	staged, err := unsmeta.StageCollectionStorageRecordBackfill(backfill, candidate, 64)
	require.NoError(t, err)
	require.Zero(t, staged)
	staged, err = unsmeta.StageCollectionStorageBackfillWindow(backfill, binding.ID, 64, 8*1024*1024)
	require.NoError(t, err)
	require.Zero(t, staged)

	require.NoError(t, freshDB.Exec("UPDATE public.uns_storage_queue_budget SET max_events=1000 WHERE budget_id='collection-storage'").Error)
	staged, err = unsmeta.StageCollectionStorageRecordBackfill(backfill, candidate, 64)
	require.NoError(t, err)
	require.Equal(t, 3, staged)
	staged, err = unsmeta.StageCollectionStorageBackfillWindow(backfill, binding.ID, 64, 8*1024*1024)
	require.NoError(t, err)
	require.Equal(t, 4, staged)

	var events []repo.OutboxEvent
	require.NoError(t, db.Table("public.uns_collection_storage_outbox").Where("event_id<>?", capacityEvent).Order("id").Find(&events).Error)
	require.Len(t, events, 3)
	for i, event := range events {
		var delivery repo.CollectionStorageDelivery
		require.NoError(t, json.Unmarshal(event.Payload, &delivery))
		require.Equal(t, target, delivery.Policy.TargetCollectionID)
		require.Equal(t, "upsert", delivery.Kind)
		var value unsmeta.IngestValue
		require.NoError(t, json.Unmarshal(delivery.Value, &value))
		require.Equal(t, []string{"point-0", "point-0", "point-1"}[i], value.RecordID)
		require.Equal(t, []string{"V", "mV", "A"}[i], value.Record["unit"])
		require.Nil(t, value.Sample, "ordinary Record delivery should not contain a copy of the Sample")
	}
	var window repo.CollectionStorageWindow
	require.NoError(t, db.Table("public.uns_collection_storage_window").Take(&window).Error)
	var intent unsmeta.CollectionStorageWindow
	require.NoError(t, json.Unmarshal(window.Payload, &intent))
	require.Equal(t, target, intent.Policy.TargetCollectionID)
	require.Len(t, intent.Samples, 4)
	for _, sample := range intent.Samples {
		require.NotEmpty(t, sample.Generation)
	}
	require.NoError(t, process())
	require.EqualValues(t, 4, sourceEventCount(t, f, "public.uns_collection_storage_outbox"))
	require.EqualValues(t, 1, sourceEventCount(t, f, "public.uns_collection_storage_window"))
}

func TestStandardCollectorWithoutSampleHistory(t *testing.T) {
	f := newStandardCollectorFixture(t)
	row, err := repo.NewUnsMetaRepo(f.ctx).Get(f.ctx, f.collection, false, "collection")
	require.NoError(t, err)
	var doc unsmeta.Document
	require.NoError(t, json.Unmarshal(row.Data, &doc))
	doc.SamplePolicy = &unsmeta.SamplePolicy{
		RealtimeStream: unsmeta.SampleRealtimePolicy{Enabled: true},
		Persistence:    unsmeta.SamplePersistencePolicy{Mode: unsmeta.SamplePersistenceNone},
	}
	_, err = unsmeta.New().Save(f.ctx, f.collection, "collection", row.Revision, doc)
	require.NoError(t, err)
	var observed []repo.CommittedProgramSample
	require.NoError(t, repo.ConfigureRealtimeSampleObserver(f.store.UnsDB(),
		func(sample repo.CommittedProgramSample) bool { return sample.RealtimeEnabled },
		func(sample repo.CommittedProgramSample) { observed = append(observed, sample) },
		func() { t.Error("unexpected observer gap") }))
	var unavailable atomic.Bool
	unavailable.Store(true)
	seen := map[string]bool{}
	require.NoError(t, repo.ConfigureResourceEventPublisher(f.store.UnsDB(), func(_ context.Context, _, id string, _ []byte) error {
		if unavailable.Load() {
			return errors.New("notification consumer unavailable")
		}
		require.False(t, seen[id])
		seen[id] = true
		return nil
	}))
	batchID, raws := standardCollectorRaws(t, f, 3)
	process := func() error { return f.service.ProcessStandardCollectorBatch(f.ctx, batchID, raws, f.sink) }
	require.Error(t, process())
	require.Zero(t, sourceEventCount(t, f, "public.uns_sample"))
	require.EqualValues(t, 3, sourceEventCount(t, f, "public.uns_record"))
	require.EqualValues(t, 1, sourceEventCount(t, f, "public.uns_stream_batch_receipt"))
	var pendingBytes int64
	require.NoError(t, f.store.UnsDB().Raw("SELECT COALESCE(octet_length(pending_events), 0) FROM public.uns_stream_batch_receipt").Scan(&pendingBytes).Error)
	require.Positive(t, pendingBytes, "batch publication retries retain pending notification payloads")
	require.Len(t, observed, 3)
	for i, sample := range observed {
		require.Equal(t, fmt.Sprintf("point-%d", i), sample.RecordID)
		require.Equal(t, "Good", sample.Quality)
	}
	unavailable.Store(false)
	require.NoError(t, process())
	require.NoError(t, process())
	require.NoError(t, f.store.UnsDB().Raw("SELECT COALESCE(octet_length(pending_events), 0) FROM public.uns_stream_batch_receipt").Scan(&pendingBytes).Error)
	require.Zero(t, pendingBytes, "confirmed batch notifications must be cleared")
	require.Len(t, seen, 3)
	require.Len(t, observed, 3)
	require.EqualValues(t, 3, f.executor.calls.Load())

	badID, bad := standardCollectorRaws(t, f, 2)
	bad[1].Input.Data.(map[string]any)["recordId"] = "invalid/record"
	require.Error(t, f.service.ProcessStandardCollectorBatch(f.ctx, badID, bad, f.sink))
	require.EqualValues(t, 3, sourceEventCount(t, f, "public.uns_record"))
	require.EqualValues(t, 1, sourceEventCount(t, f, "public.uns_stream_batch_receipt"))
	require.Len(t, observed, 3)
}

func TestStandardCollectorSingleFilteredAndExpiredMembers(t *testing.T) {
	f := newStandardCollectorFixture(t)
	batchID, raws := standardCollectorRaws(t, f, 2)
	raws[0].MessageID = standardCollectorID(t, time.Now().Add(-time.Hour))
	raws[1].Input.Data.(map[string]any)["good"] = false
	require.NoError(t, f.service.ProcessStandardCollectorBatch(f.ctx, batchID, raws, f.sink))
	require.EqualValues(t, 1, f.executor.calls.Load())
	require.EqualValues(t, 0, sourceEventCount(t, f, "public.uns_sample"))
	require.EqualValues(t, 1, sourceEventCount(t, f, "public.uns_stream_batch_receipt"))
	require.NoError(t, f.service.ProcessStandardCollectorBatch(f.ctx, batchID, raws, f.sink))
	require.EqualValues(t, 1, f.executor.calls.Load())
	batchID, raws = standardCollectorRaws(t, f, 1)
	raws[0].Input.Data.(map[string]any)["good"] = false
	require.NoError(t, f.service.ProcessStandardCollectorBatch(f.ctx, batchID, raws, f.sink))
	require.EqualValues(t, 2, sourceEventCount(t, f, "public.uns_stream_batch_receipt"))
}

func TestStandardCollectorInvalidWriteRollsBackWholeBatch(t *testing.T) {
	f := newStandardCollectorFixture(t)
	batchID, raws := standardCollectorRaws(t, f, 3)
	raws[1].Input.Data.(map[string]any)["recordId"] = "invalid/record"
	require.Error(t, f.service.ProcessStandardCollectorBatch(f.ctx, batchID, raws, f.sink))
	require.Zero(t, sourceEventCount(t, f, "public.uns_sample"))
	require.Zero(t, sourceEventCount(t, f, "public.uns_record"))
	require.Zero(t, sourceEventCount(t, f, "public.uns_stream_batch_receipt"))
}

func TestDurableCollectorInactiveReferenceRemainsPending(t *testing.T) {
	f := newStandardCollectorFixture(t)
	require.NoError(t, repo.ConfigureResourceEventPublisher(f.store.UnsDB(), func(context.Context, string, string, []byte) error { return nil }))
	_, raws := standardCollectorRaws(t, f, 2)
	newID := func() string {
		var id [16]byte
		_, err := rand.Read(id[:])
		require.NoError(t, err)
		return repo.StreamDurableRawMessageID(id[:])
	}
	batchID := newID()
	for i := range raws {
		raws[i].MessageID = newID()
	}
	r := repo.NewSourceStreamRepo(f.store)
	source, err := r.Source(f.ctx, f.raw.SourceID)
	require.NoError(t, err)
	source, err = r.ChangeSource(f.ctx, source.ID, source.Revision, func(_ *gorm.DB, item *repo.Source) error {
		item.DesiredState = "disabled"
		return nil
	})
	require.NoError(t, err)
	err = f.service.ProcessStandardCollectorBatch(f.ctx, batchID, raws, f.sink)
	require.ErrorIs(t, err, repo.ErrConflict)
	require.NotErrorIs(t, err, ErrDurableStreamPaused)
	require.Zero(t, sourceEventCount(t, f, "public.uns_sample"))
	require.Zero(t, sourceEventCount(t, f, "public.uns_stream_batch_receipt"))
	_, err = r.ChangeSource(f.ctx, source.ID, source.Revision, func(_ *gorm.DB, item *repo.Source) error {
		item.DesiredState = "enabled"
		return nil
	})
	require.NoError(t, err)
	require.NoError(t, f.service.ProcessStandardCollectorBatch(f.ctx, batchID, raws, f.sink))
	require.NoError(t, f.service.ProcessStandardCollectorBatch(f.ctx, batchID, raws, f.sink))
	require.EqualValues(t, 2, sourceEventCount(t, f, "public.uns_sample"))
	require.EqualValues(t, 1, sourceEventCount(t, f, "public.uns_stream_batch_receipt"))
}

func TestDurableCollectorDisabledStreamResumesOriginalVersion(t *testing.T) {
	f := newStandardCollectorFixture(t)
	require.NoError(t, repo.ConfigureResourceEventPublisher(f.store.UnsDB(), func(context.Context, string, string, []byte) error { return nil }))
	_, raws := standardCollectorRaws(t, f, 2)
	newID := func() string {
		var id [16]byte
		_, err := rand.Read(id[:])
		require.NoError(t, err)
		return repo.StreamDurableRawMessageID(id[:])
	}
	batchID := newID()
	for i := range raws {
		raws[i].MessageID = newID()
	}
	r := repo.NewSourceStreamRepo(f.store)
	stream, err := r.Stream(f.ctx, raws[0].Plans[0].StreamID)
	require.NoError(t, err)
	versionID := stream.ActiveVersion
	_, err = f.service.Disable(f.ctx, stream.ID, stream.Revision, false)
	require.NoError(t, err)
	pausedErr := f.service.ProcessStandardCollectorBatch(f.ctx, batchID, raws, f.sink)
	require.ErrorIs(t, pausedErr, repo.ErrConflict)
	require.ErrorIs(t, pausedErr, ErrDurableStreamPaused)
	require.Zero(t, sourceEventCount(t, f, "public.uns_sample"))
	disabled, err := r.Stream(f.ctx, stream.ID)
	require.NoError(t, err)
	_, err = f.service.Deploy(f.ctx, stream.ID, disabled.Revision, 0, versionID)
	require.NoError(t, err)
	require.NoError(t, f.service.ActivateReadyProgramV2(f.ctx))
	active, err := r.Stream(f.ctx, stream.ID)
	require.NoError(t, err)
	require.Equal(t, versionID, active.ActiveVersion)
	require.Equal(t, "enabled", active.Status)
	require.NoError(t, f.service.ProcessStandardCollectorBatch(f.ctx, batchID, raws, f.sink))
	require.NoError(t, f.service.ProcessStandardCollectorBatch(f.ctx, batchID, raws, f.sink))
	require.EqualValues(t, 2, sourceEventCount(t, f, "public.uns_sample"))
	require.EqualValues(t, 1, sourceEventCount(t, f, "public.uns_stream_batch_receipt"))
}

func TestDurableCollectorSupersededReferenceRetainsSamples(t *testing.T) {
	f := newStandardCollectorFixture(t)
	require.NoError(t, repo.ConfigureResourceEventPublisher(f.store.UnsDB(), func(context.Context, string, string, []byte) error { return nil }))
	_, raws := standardCollectorRaws(t, f, 2)
	newID := func() string {
		var id [16]byte
		_, err := rand.Read(id[:])
		require.NoError(t, err)
		return repo.StreamDurableRawMessageID(id[:])
	}
	batchID := newID()
	for i := range raws {
		raws[i].MessageID = newID()
	}
	r := repo.NewSourceStreamRepo(f.store)
	stream, err := r.Stream(f.ctx, raws[0].Plans[0].StreamID)
	require.NoError(t, err)
	_, err = f.service.Deploy(f.ctx, stream.ID, stream.Revision, 0, 0)
	require.NoError(t, err)
	require.NoError(t, f.service.ActivateReadyProgramV2(f.ctx))
	active, err := r.Stream(f.ctx, stream.ID)
	require.NoError(t, err)
	require.NotEqual(t, stream.ActiveVersion, active.ActiveVersion)
	source, err := r.Source(f.ctx, raws[0].SourceID)
	require.NoError(t, err)
	source, err = r.ChangeSource(f.ctx, source.ID, source.Revision, func(_ *gorm.DB, item *repo.Source) error {
		item.DesiredState = "disabled"
		return nil
	})
	require.NoError(t, err)
	require.ErrorIs(t, f.service.ProcessStandardCollectorBatch(f.ctx, batchID, raws, f.sink), repo.ErrConflict)
	require.Zero(t, sourceEventCount(t, f, "public.uns_sample"))
	require.Zero(t, sourceEventCount(t, f, "public.uns_stream_batch_receipt"))
	_, err = r.ChangeSource(f.ctx, source.ID, source.Revision, func(_ *gorm.DB, item *repo.Source) error {
		item.DesiredState = "enabled"
		return nil
	})
	require.NoError(t, err)
	require.NoError(t, f.service.ProcessStandardCollectorBatch(f.ctx, batchID, raws, f.sink))
	require.NoError(t, f.service.ProcessStandardCollectorBatch(f.ctx, batchID, raws, f.sink))
	require.EqualValues(t, 2, sourceEventCount(t, f, "public.uns_sample"))
	require.EqualValues(t, 1, sourceEventCount(t, f, "public.uns_stream_batch_receipt"))
	after, err := r.Stream(f.ctx, stream.ID)
	require.NoError(t, err)
	require.Equal(t, active.ActiveVersion, after.ActiveVersion)

	freshBatchID := newID()
	for i := range raws {
		raws[i].MessageID = newID()
	}
	source, err = r.Source(f.ctx, source.ID)
	require.NoError(t, err)
	_, err = r.ChangeSource(f.ctx, source.ID, source.Revision, func(_ *gorm.DB, item *repo.Source) error {
		item.ConfigRevision++
		return nil
	})
	require.NoError(t, err)
	require.ErrorIs(t, f.service.ProcessStandardCollectorBatch(f.ctx, freshBatchID, raws, f.sink), repo.ErrConflict)
	require.EqualValues(t, 2, sourceEventCount(t, f, "public.uns_sample"))
	require.EqualValues(t, 1, sourceEventCount(t, f, "public.uns_stream_batch_receipt"))
}

func TestDurableCollectorVersionSwitchDuringExecutionKeepsSample(t *testing.T) {
	f := newStandardCollectorFixture(t)
	require.NoError(t, repo.ConfigureResourceEventPublisher(f.store.UnsDB(), func(context.Context, string, string, []byte) error { return nil }))
	_, raws := standardCollectorRaws(t, f, 2)
	newID := func() string {
		var id [16]byte
		_, err := rand.Read(id[:])
		require.NoError(t, err)
		return repo.StreamDurableRawMessageID(id[:])
	}
	batchID := newID()
	for i := range raws {
		raws[i].MessageID = newID()
	}
	r := repo.NewSourceStreamRepo(f.store)
	stream, err := r.Stream(f.ctx, raws[0].Plans[0].StreamID)
	require.NoError(t, err)
	var switchErr error
	var switched bool
	f.executor.after = func() {
		if switched {
			return
		}
		switched = true
		_, switchErr = f.service.Deploy(f.ctx, stream.ID, stream.Revision, 0, 0)
		if switchErr == nil {
			switchErr = f.service.ActivateReadyProgramV2(f.ctx)
		}
	}
	require.NoError(t, f.service.ProcessStandardCollectorBatch(f.ctx, batchID, raws, f.sink))
	require.True(t, switched)
	require.NoError(t, switchErr)
	active, err := r.Stream(f.ctx, stream.ID)
	require.NoError(t, err)
	require.NotEqual(t, stream.ActiveVersion, active.ActiveVersion)
	require.NoError(t, f.service.ProcessStandardCollectorBatch(f.ctx, batchID, raws, f.sink))
	require.EqualValues(t, 2, sourceEventCount(t, f, "public.uns_sample"))
	require.EqualValues(t, 1, sourceEventCount(t, f, "public.uns_stream_batch_receipt"))
}

func TestStandardCollectorInactiveBatchRemainsDroppedOnReplay(t *testing.T) {
	f := newStandardCollectorFixture(t)
	batchID, raws := standardCollectorRaws(t, f, 2)
	r := repo.NewSourceStreamRepo(f.store)
	source, err := r.Source(f.ctx, f.raw.SourceID)
	require.NoError(t, err)
	setState := func(state string) {
		source, err = r.ChangeSource(f.ctx, source.ID, source.Revision, func(_ *gorm.DB, item *repo.Source) error {
			item.DesiredState = state
			return nil
		})
		require.NoError(t, err)
	}
	setState("disabled")
	require.NoError(t, f.service.ProcessStandardCollectorBatch(f.ctx, batchID, raws, f.sink))
	setState("enabled")
	require.NoError(t, f.service.ProcessStandardCollectorBatch(f.ctx, batchID, raws, f.sink))
	for _, raw := range raws {
		ref := raw.Plans[0]
		run, err := r.Run(f.ctx, repo.ProgramRunIdentity(raw.MessageID, ref.StreamID, ref.VersionID, ref.EntryID))
		require.NoError(t, err)
		require.Equal(t, "dropped", run.Status)
	}
	require.Zero(t, f.executor.calls.Load())
	require.Zero(t, sourceEventCount(t, f, "public.uns_sample"))
	require.EqualValues(t, 1, sourceEventCount(t, f, "public.uns_stream_batch_receipt"))
}

func TestStandardCollectorMQTTWildcardFanout(t *testing.T) {
	const resource = "mqtt:data/#"
	setup := func(t *testing.T, store *repo.Store, id int64) {
		def := SourceDefinition{Name: "MQTT source", Protocol: MQTT, Endpoint: "mqtt://127.0.0.1:1883", RuntimeLocation: "local", MQTT: &MQTTOptions{ClientID: "fixture", QoS: 1, TopicFilters: []string{"data/#"}}}
		doc, err := json.Marshal(def)
		require.NoError(t, err)
		r := repo.NewSourceStreamRepo(store)
		source, err := r.CreateSource(t.Context(), repo.Source{ID: id, Name: def.Name, Protocol: string(MQTT), Document: string(doc)})
		require.NoError(t, err)
		resources, err := json.Marshal([]NativeResource{{ID: resource, Models: []AccessModel{Publish}}})
		require.NoError(t, err)
		_, err = r.ChangeSource(t.Context(), id, source.Revision, func(_ *gorm.DB, s *repo.Source) error {
			s.Resources, s.DesiredState, s.Health = string(resources), "enabled", "healthy"
			return nil
		})
		require.NoError(t, err)
	}
	f := sourceEventFixtureForProgram(t, setup, func(collection, _, _ string) StreamDefinition {
		code := strings.NewReplacer("{{protocol}}", `"mqtt"`, "{{tags}}", `[{"tagCode":"Temp","name":"T","dataType":"number","resourceRef":"mqtt:data/#","jsonPath":"temperature"},{"tagCode":"Press","name":"P","dataType":"number","resourceRef":"mqtt:data/#","jsonPath":"pressure"}]`,
			"{{resources}}", `["mqtt:data/#"]`, "{{qos}}", ", qos: 1", "{{outputs}}", "  const output = "+standardOutput(collection)+";", "{{writePrefix}}", "      await output.").Replace(standardCollectorForms["tags"])
		def := programV2Definition(code)
		def.ProgramSources = []ProgramSourceBinding{{Alias: "tags", SourceID: "8101", ConfigRevision: 1, Resources: []string{resource}, Acquisition: map[string]json.RawMessage{"qos": json.RawMessage("1")}}}
		return def
	})
	plans, err := f.service.Plans(f.ctx)
	require.NoError(t, err)
	require.Equal(t, repo.MaxProgramSourceSampleBatch/2, StandardCollectorMaxInputs(plans[0]))
	events := map[string]bool{}
	require.NoError(t, repo.ConfigureResourceEventPublisher(f.store.UnsDB(), func(_ context.Context, _, id string, _ []byte) error {
		require.False(t, events[id])
		events[id] = true
		return nil
	}))
	batchID, raws := standardCollectorRaws(t, f, 2)
	for i := range raws {
		raws[i].Input.ResourceRef = "mqtt:data/line1"
		raws[i].Input.ReceivedAt += int64(i)
		raws[i].Input.Data = map[string]any{"temperature": i, "pressure": 10 + i}
	}
	require.NoError(t, f.service.ProcessStandardCollectorBatch(f.ctx, batchID, raws, f.sink))
	require.NoError(t, f.service.ProcessStandardCollectorBatch(f.ctx, batchID, raws, f.sink))
	var samples []repo.UnsSample
	require.NoError(t, f.store.UnsDB().Order("time,record_id").Find(&samples).Error)
	require.Len(t, samples, 4)
	require.Len(t, events, 4)
	for i, sample := range samples {
		require.Equal(t, []string{"Press_line1", "Temp_line1"}[i%2], sample.RecordID)
		require.Equal(t, raws[i/2].Input.ReceivedAt, sample.Time.UnixMilli())
		require.Equal(t, "Good", sample.Quality)
		require.JSONEq(t, fmt.Sprintf(`{"value":%d}`, []int{10, 0, 11, 1}[i]), string(sample.Data))
	}
	require.EqualValues(t, 1, sourceEventCount(t, f, "public.uns_stream_batch_receipt"))
	require.Zero(t, sourceEventCount(t, f, "public.uns_stream_commit_receipt"))
	require.EqualValues(t, 2, f.executor.calls.Load())
}

func TestStandardCollectorRejectsHostProgramBeforeExecution(t *testing.T) {
	f := sourceEventFixtureForProgram(t, programV2SourceFixture, func(collection, _, _ string) StreamDefinition {
		// A host read makes the window non-batchable: it must fail before the
		// executor runs, so the caller can replay the members per input.
		code := fmt.Sprintf(`module.exports = api => {
			const source = api.sources.use({id:"8101",resources:["opcua:ns=2;s=temp"]});
			const output = api.uns.use({collectionId:%q,access:"write"});
			api.stream.onMessage({id:"collect",source,resourceRefs:["opcua:ns=2;s=temp"]}, async () => {
				await output.write({recordId:"custom",mode:"upsert",record:{},sample:{value:source.read("opcua:ns=2;s=temp")}});
			});};`, collection)
		return programV2Definition(code)
	})
	batchID, raws := standardCollectorRaws(t, f, 2)
	plans, err := f.service.Plans(f.ctx)
	require.NoError(t, err)
	require.Zero(t, StandardCollectorMaxInputs(plans[0]))
	require.Zero(t, StandardCollectorMaxInputs(ExecutionPlan{}))
	require.Zero(t, BatchCollectorInputBudget(plans[0]))
	require.ErrorIs(t, f.service.ProcessStandardCollectorBatch(f.ctx, batchID, raws, f.sink), ErrBatchUnsupported)
	require.Zero(t, f.executor.calls.Load())
	require.Zero(t, sourceEventCount(t, f, "public.uns_sample"))
	require.Zero(t, sourceEventCount(t, f, "public.uns_stream_batch_receipt"))
}

func TestStandardCollectorOrderedSQLAndPublication(t *testing.T) {
	for _, indexed := range []bool{false, true} {
		t.Run(fmt.Sprintf("unique_%t", indexed), func(t *testing.T) {
			f := newStandardCollectorFixture(t)
			if indexed {
				row, err := repo.NewUnsMetaRepo(f.ctx).Get(f.ctx, f.collection, false, "collection")
				require.NoError(t, err)
				var doc unsmeta.Document
				require.NoError(t, json.Unmarshal(row.Data, &doc))
				doc.RecordSchema.Properties = map[string]unsmeta.Schema{"serial": {Type: "string"}}
				doc.Indexes = []unsmeta.IndexSpec{{Path: "serial", Unique: true}}
				_, err = unsmeta.New().Save(f.ctx, f.collection, "collection", row.Revision, doc)
				require.NoError(t, err)
			}
			ctx, cancel := context.WithTimeout(f.ctx, 15*time.Second)
			defer cancel()
			aID, a := standardCollectorRaws(t, f, 1)
			bID, b := standardCollectorRaws(t, f, 1)
			b[0].Input.Data.(map[string]any)["recordId"] = "second"
			publishing, release := make(chan struct{}), make(chan struct{})
			releaseFirst := sync.OnceFunc(func() { close(release) })
			defer releaseFirst()
			var attempts atomic.Int32
			var confirmed []string
			require.NoError(t, repo.ConfigureResourceEventPublisher(f.store.UnsDB(), func(_ context.Context, _, id string, _ []byte) error {
				if attempts.Add(1) == 1 {
					close(publishing)
					<-release
					return errors.New("lost first PubAck")
				}
				confirmed = append(confirmed, id)
				return nil
			}))
			prepared := make(chan struct{})
			finishPrepare := sync.OnceFunc(func() { close(prepared) })
			secondCtx := streamexec.WithPhaseObserver(ctx, func(stage string, _ time.Duration, _ int) {
				if stage == "collector-batch-prepare-writes" {
					finishPrepare()
				}
			})
			ca, oa := unsmeta.OrderSourceSampleWindow(ctx, nil)
			cb, ob := unsmeta.OrderSourceSampleWindow(secondCtx, oa)
			run := func(c context.Context, o *unsmeta.SourceSampleOrder, id string, inputs []RawInput) <-chan bool {
				ch := make(chan bool, 1)
				go func() { ch <- o.Finish(c, f.service.ProcessStandardCollectorBatch(c, id, inputs, f.sink) == nil) }()
				return ch
			}
			doneA := run(ca, oa, aID, a)
			select {
			case <-publishing:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			doneB := run(cb, ob, bID, b)
			select {
			case <-prepared:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			storedSecond := func() bool { return sourceEventCount(t, f, "public.uns_sample") == 2 }
			if indexed {
				// Different Record IDs can conflict on a unique field. The
				// successor cannot enter its write phase while A owns the window.
				require.Never(t, storedSecond, 250*time.Millisecond, 20*time.Millisecond)
			} else {
				// A's SQL transaction has finished but its PubAck is blocked.
				// B can durably stage its Sample and notification under its own receipt.
				require.Eventually(t, storedSecond, 5*time.Second, 20*time.Millisecond)
			}
			require.EqualValues(t, 1, attempts.Load(), "no publication may overtake A")
			releaseFirst()
			require.False(t, <-doneA)
			require.False(t, <-doneB)
			require.NoError(t, f.service.ProcessStandardCollectorBatch(ctx, aID, a, f.sink))
			require.NoError(t, f.service.ProcessStandardCollectorBatch(ctx, bID, b, f.sink))
			require.Len(t, confirmed, 2)
			require.NotEqual(t, confirmed[0], confirmed[1])
			require.True(t, storedSecond())
			require.EqualValues(t, 2, sourceEventCount(t, f, "public.uns_stream_batch_receipt"))
		})
	}
}

func TestStandardCollectorUsesOneReceiptLookupPerEnvelope(t *testing.T) {
	f := newStandardCollectorFixture(t)
	type traceKey struct{}
	type counts struct{ batch, legacy atomic.Int32 }
	trace := func(tx *gorm.DB) {
		c, _ := tx.Statement.Context.Value(traceKey{}).(*counts)
		if c == nil {
			return
		}
		sql := strings.ToLower(tx.Statement.SQL.String())
		switch {
		case strings.Contains(sql, "uns_stream_batch_receipt") && strings.Contains(sql, "fingerprint"):
			c.batch.Add(1)
		case strings.Contains(sql, "uns_stream_run") || strings.Contains(sql, "uns_stream_commit_receipt"):
			c.legacy.Add(1)
		}
	}
	db := f.store.UnsDB()
	require.NoError(t, db.Callback().Row().After("gorm:row").Register("test:trace_collector_rows", trace))
	require.NoError(t, db.Callback().Query().After("gorm:query").Register("test:trace_collector_queries", trace))
	require.NoError(t, db.Callback().Raw().After("gorm:raw").Register("test:trace_collector_raw", func(tx *gorm.DB) {
		if strings.HasPrefix(strings.ToLower(tx.Statement.SQL.String()), "select") {
			trace(tx)
		}
	}))
	for _, n := range []int{1, 128} {
		batchID, raws := standardCollectorRaws(t, f, n)
		for _, raw := range raws {
			raw.Input.Data.(map[string]any)["good"] = false
		}
		for delivery := 1; delivery <= 2; delivery++ {
			var c counts
			ctx := context.WithValue(f.ctx, traceKey{}, &c)
			require.NoError(t, f.service.ProcessStandardCollectorBatch(ctx, batchID, raws, f.sink))
			require.EqualValues(t, 1, c.batch.Load(), "n=%d delivery=%d", n, delivery)
			require.Zero(t, c.legacy.Load(), "n=%d delivery=%d", n, delivery)
		}
	}
}

func TestCollectorGroupComputationKeepsEnvelopeBoundaries(t *testing.T) {
	f := newStandardCollectorFixture(t)
	ref := f.raw.Plans[0]
	batches := make([]CollectorInputBatch, 2)
	for i := range batches {
		batchID := repo.StreamDurableRawMessageID(bytes.Repeat([]byte{byte(i + 11)}, 16))
		for j := range 2 {
			raw := f.raw
			raw.MessageID = repo.StreamDurableRawMessageID(bytes.Repeat([]byte{byte(1 + 2*i + j)}, 16))
			raw.Input.Data = map[string]any{"value": i*2 + j}
			batches[i].Inputs = append(batches[i].Inputs, raw)
		}
		batches[i].BatchID = batchID
	}
	var sizes []int
	executor := collectorPureBatchFunc(func(_ context.Context, requests []streamexec.ProgramRequest) ([]streamexec.ProgramResult, error) {
		sizes = append(sizes, len(requests))
		results := make([]streamexec.ProgramResult, len(requests))
		for i := range requests {
			results[i].Data = requests[i].Input
		}
		return results, nil
	})
	resources := newSourceResourceIndex([]string{f.raw.Input.ResourceRef})
	group := &collectorPreparedGroup{batches: batches}
	err := f.service.prepareCollectorGroupResults(f.ctx, group, executor, streamexec.ProgramRequest{}, ref, StreamDefinition{}, resources, f.sink, 3)
	require.NoError(t, err)
	require.Equal(t, []int{3, 1}, sizes)
	for i, batch := range batches {
		require.Len(t, group.results[batch.BatchID], 2)
		for j := range batch.Inputs {
			require.JSONEq(t, fmt.Sprintf(`{"value":%d}`, i*2+j), string(group.results[batch.BatchID][j].Data))
		}
	}
	bad := append([]CollectorInputBatch(nil), batches...)
	bad[1].Inputs = append([]RawInput(nil), batches[1].Inputs...)
	bad[1].Inputs[0].Input.ResourceRef = "opcua:unauthorized"
	group = &collectorPreparedGroup{batches: bad}
	err = f.service.prepareCollectorGroupResults(f.ctx, group, executor, streamexec.ProgramRequest{}, ref, StreamDefinition{}, resources, f.sink, 3)
	require.ErrorIs(t, err, ErrBatchUnsupported)
	require.Nil(t, group.results)
	failing := collectorPureBatchFunc(func(context.Context, []streamexec.ProgramRequest) ([]streamexec.ProgramResult, error) {
		return nil, errors.New("executor unavailable")
	})
	group = &collectorPreparedGroup{batches: batches}
	err = f.service.prepareCollectorGroupResults(f.ctx, group, failing, streamexec.ProgramRequest{}, ref, StreamDefinition{}, resources, f.sink, 3)
	require.ErrorIs(t, err, ErrBatchUnsupported)
	require.Nil(t, group.results)
}

func TestMirroredRecordSampleBatchDeduplicates(t *testing.T) {
	f := sourceEventFixtureForProgram(t, programV2SourceFixture, func(collection, _, _ string) StreamDefinition {
		code := fmt.Sprintf(`module.exports=api=>{const source=api.sources.use('points');const target=api.uns.use({collectionId:%q,access:'write'});api.stream.onMessage({id:'collect',source,resourceRefs:['opcua:ns=2;s=temp']},async ctx=>{const p=ctx.input;await target.write({mode:'upsert',recordId:p.recordId,record:{value:p.value},sample:{value:p.value},time:p.sampleTime});});};`, collection)
		def := programV2Definition(code)
		def.ProgramSources = []ProgramSourceBinding{{Alias: "points", SourceID: "8101", ConfigRevision: 1, Resources: []string{"opcua:ns=2;s=temp"}, Acquisition: map[string]json.RawMessage{"pointIdentity": json.RawMessage(`true`), "namespaceUris": json.RawMessage(`{"2":"urn:test"}`)}}}
		return def
	})
	db := f.store.UnsDB()
	point := strings.Repeat("00", 32)
	require.NoError(t, db.Create(&repo.UnsRecord{CollectionID: f.collection, ID: point, Data: []byte(`{}`), Revision: 1, CreatedAt: 1, UpdatedAt: 1}).Error)
	require.NoError(t, repo.SaveGlobalStorage(db, repo.GlobalStoragePolicy{ID: "edge", Mode: "both", CenterID: "test-center", Revision: 1}))
	require.NoError(t, repo.SaveStorageSyncScope(db, repo.StorageSyncScope{ID: "edge", Mode: "selected", CollectionIDs: []string{f.collection}, Revision: 1}))
	require.NoError(t, repo.ConfigureResourceEventPublisher(db, func(context.Context, string, string, []byte) error { return nil }))
	ctx := WithPartitionedCollectorLane(f.ctx, 0)
	raws := make([]RawInput, 2)
	for i := range raws {
		raw := f.raw
		raw.MessageID = repo.StreamDurableRawMessageID(bytes.Repeat([]byte{byte(i + 1)}, 16))
		raw.Input.Data = map[string]any{"recordId": point, "value": i + 1, "sampleTime": f.raw.Input.ReceivedAt}
		raws[i] = raw
	}
	batch := repo.StreamDurableRawMessageID(bytes.Repeat([]byte{30}, 16))
	require.NoError(t, f.service.ProcessStandardCollectorBatch(ctx, batch, raws, f.sink))
	require.NoError(t, f.service.ProcessStandardCollectorBatch(ctx, batch, raws, f.sink))
	require.EqualValues(t, 1, sourceEventCount(t, f, "public.uns_sample"))
	var count int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM public.uns_sample s JOIN public.uns_collection_storage_sample_backfill b
		ON b.collection_id=s.collection_id AND b.record_id=s.record_id AND b.sample_time=s.time
		AND b.generation=s.edge_retention_generation AND b.binding_id=s.edge_storage_binding_id WHERE s.collection_id=?`, f.collection).Scan(&count).Error)
	require.EqualValues(t, 1, count)
	var value string
	require.NoError(t, db.Raw(`SELECT data->>'value' FROM public.uns_sample WHERE collection_id=? AND record_id=?`, f.collection, point).Scan(&value).Error)
	require.Equal(t, "1", value)
}

func TestCollectorDefinitionCacheOnlyReusesIdenticalActivePlan(t *testing.T) {
	def := fixedRecordFixture()
	for i := range 3000 {
		def.ProgramSources[0].Resources = append(def.ProgramSources[0].Resources, fmt.Sprintf("opcua:ns=3;s=plant.point.%05d", i))
	}
	document, err := json.Marshal(def)
	require.NoError(t, err)
	compiled, err := streamexec.ExecuteProgram(t.Context(), streamexec.ProgramRequest{Code: def.Script.Code, SourceAliases: def.sourceAliases(), TimeoutMs: 1000, CheckOnly: true}, nil)
	require.NoError(t, err)
	manifest, err := json.Marshal(compiled.Manifest)
	require.NoError(t, err)
	sources, err := json.Marshal([]repo.StreamSourceSnapshot{{Alias: "9", SourceID: 9, ConfigRevision: 1, Resources: compiled.Manifest.Sources[0].Resources}})
	require.NoError(t, err)
	stream := repo.Stream{ID: 1, Status: "enabled", ActiveVersion: 2}
	version := repo.StreamVersion{ID: 2, StreamID: 1, ActivatedAt: 10, SourceManifest: string(sources), ProgramManifest: string(manifest), Document: string(document)}
	ref := ExecutionRef{StreamID: 1, VersionID: 2, EntryID: "collect", SourceID: 9, SourceRevision: 1}
	service := &Service{}
	resolve := service.collectorDefinition.resolve
	first, err := resolve(stream, version, ref)
	require.NoError(t, err)
	require.NotNil(t, first.opcuaPointOptions)
	// A new DB read returns distinct strings holding the same frozen bytes.
	version.Document = strings.Clone(version.Document)
	hit, err := resolve(stream, version, ref)
	require.NoError(t, err)
	require.Same(t, first.opcuaPointOptions, hit.opcuaPointOptions)
	other, err := (&Service{}).collectorDefinition.resolve(stream, version, ref)
	require.NoError(t, err)
	require.NotSame(t, first.opcuaPointOptions, other.opcuaPointOptions)

	for name, change := range map[string]func(*repo.StreamVersion, *ExecutionRef){
		"inactive":         func(v *repo.StreamVersion, _ *ExecutionRef) { v.ActivatedAt = 0 },
		"changed document": func(v *repo.StreamVersion, _ *ExecutionRef) { v.Document = "{}" },
		"changed manifest": func(v *repo.StreamVersion, _ *ExecutionRef) { v.ProgramManifest = "{}" },
		"changed source snapshot": func(v *repo.StreamVersion, _ *ExecutionRef) {
			v.SourceManifest = strings.Replace(v.SourceManifest, `"configRevision":1`, `"configRevision":2`, 1)
		},
		"changed entry":    func(_ *repo.StreamVersion, r *ExecutionRef) { r.EntryID = "other" },
		"changed source":   func(_ *repo.StreamVersion, r *ExecutionRef) { r.SourceID++ },
		"changed revision": func(_ *repo.StreamVersion, r *ExecutionRef) { r.SourceRevision++ },
	} {
		t.Run(name, func(t *testing.T) {
			v, r := version, ref
			change(&v, &r)
			_, err := resolve(stream, v, r)
			require.Error(t, err)
		})
	}
	updated := version
	updated.Document = strings.Replace(version.Document, "压力", "温度", 1)
	replacement, err := resolve(stream, updated, ref)
	require.NoError(t, err)
	require.Equal(t, "温度", replacement.opcuaPointOptions.ByIdentity[[2]string{"urn:test", "s=Pressure"}].Name)
	require.Equal(t, "压力", first.opcuaPointOptions.ByIdentity[[2]string{"urn:test", "s=Pressure"}].Name)
}
