package sourcestream

// PG验证固定版本多入口与候选边界；就绪函数只是观察契约，协议确认另由真实Broker验收。
import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"strconv"
	"strings"
	"testing"
	"time"

	"backend/internal/config"
	"backend/internal/domain/dataingest"
	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
	"backend/internal/streamexec"
	"backend/internal/testkit"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestStreamRolloutGenerationIsFrozenBeforeSourceEnqueue(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := programV2ServiceContext("uns.stream.manage", "uns.source", "uns.read", "uns.write")
	const sourceID = 8101
	const point = "opcua:ns=2;s=temp"
	const centerID, targetCollection = "first-center", "center-records"
	programV2SourceFixture(t, store, sourceID)
	pair, err := unsmeta.New().CreateCollection(ctx, "", unsmeta.Document{Name: "Rollout collection",
		RecordSchema: &unsmeta.Schema{Type: "object"}, SampleSchema: &unsmeta.Schema{Type: "object"}})
	require.NoError(t, err)
	collection := pair["collection"].(repo.UnsMeta)
	require.NoError(t, repo.SaveGlobalStorage(store.UnsDB(), repo.GlobalStoragePolicy{
		ID: "edge", Mode: "both", Revision: 1, CenterID: centerID,
	}))
	require.NoError(t, repo.SaveStorageSyncScope(store.UnsDB(), repo.StorageSyncScope{
		ID: "edge", Mode: "selected", Revision: 1, CollectionIDs: []string{collection.ID},
	}))
	require.NoError(t, store.UnsDB().Create(&repo.StorageCollectionMapping{
		CollectionID: collection.ID, CenterID: centerID, TargetCollectionID: targetCollection,
		SourceRevision: collection.Revision, TargetRevision: 1,
	}).Error)
	s := New(nil, programV2RealExecutor{}, "")
	t.Cleanup(s.Close)
	s.SetAsyncReady(func() bool { return true })
	ready := false
	s.SetWatchState(func(WatchQuery) string {
		if ready {
			return "ready"
		}
		return "starting"
	})
	def := programV2Definition(fmt.Sprintf(`module.exports=api=>{
 const plc=api.sources.use({id:"8101",resources:["opcua:ns=2;s=temp"]});
 const out=api.uns.use({collectionId:%q,access:'write'});
 api.stream.onSource({id:"poll",source:plc,resourceRefs:["opcua:ns=2;s=temp"]},async ctx=>{
   await out.write({recordId:'device',record:{},sample:{temperature:ctx.input.value}});
 });
};`, collection.ID))
	created, err := s.saveProgramV2(ctx, 0, 0, def, programV2Raw(t, def))
	require.NoError(t, err)
	r := repo.NewSourceStreamRepo(store)
	stream, err := r.Stream(ctx, created["id"].(int64))
	require.NoError(t, err)
	first, second := strings.Repeat("a", 64), strings.Repeat("b", 64)
	withBinding := func(identity, generation, localCollection, remoteCollection string) context.Context {
		return repo.WithStreamRolloutBinding(repo.WithStreamReleaseIntent(ctx, identity, strings.Repeat("f", 64)), repo.StreamRolloutBinding{
			CenterID: centerID, Actor: "1/0/", TargetID: "target", Generation: generation, SourceID: sourceID,
			EntryID: "poll", ResourceRef: point, CollectionID: localCollection, TargetCollectionID: remoteCollection,
			RecordID: "device", SampleField: "temperature",
		})
	}
	readOnly := programV2Definition(fmt.Sprintf(`module.exports=api=>{
 const plc=api.sources.use({id:"8101",resources:["opcua:ns=2;s=temp"]});
 api.uns.use({collectionId:%q,access:'read'});
 api.stream.onSource({id:"poll",source:plc,resourceRefs:["opcua:ns=2;s=temp"]},ctx=>ctx.input);
};`, collection.ID))
	readOnly.Name = "Read-only rollout fixture"
	readOnlyView, err := s.saveProgramV2(ctx, 0, 0, readOnly, programV2Raw(t, readOnly))
	require.NoError(t, err)
	readOnlyStream, err := r.Stream(ctx, readOnlyView["id"].(int64))
	require.NoError(t, err)
	_, err = s.deployProgramV2(withBinding(first, "read-only", collection.ID, targetCollection), readOnlyStream,
		readOnlyStream.Revision, 0, readOnly, readOnlyStream.Document)
	require.ErrorIs(t, err, repo.ErrInvalidArgument)
	_, err = s.deployProgramV2(withBinding(first, "wrong-collection", "unregistered-output", targetCollection), stream, stream.Revision, 0, def, stream.Document)
	require.ErrorIs(t, err, repo.ErrInvalidArgument)
	_, err = s.deployProgramV2(withBinding(first, "wrong-destination", collection.ID, "other-destination"), stream, stream.Revision, 0, def, stream.Document)
	require.ErrorIs(t, err, repo.ErrStorageDefinitionPending)
	afterRejected, err := r.Stream(ctx, stream.ID)
	require.NoError(t, err)
	require.Equal(t, stream.Revision, afterRejected.Revision)
	require.Zero(t, afterRejected.PendingVersion)
	_, _, err = r.StreamRolloutEvidence(ctx, centerID, "1/0/", "target", "wrong-destination", stream.ID)
	require.ErrorIs(t, err, repo.ErrNotFound)
	_, err = s.deployProgramV2(withBinding(first, "first", collection.ID, targetCollection), stream, stream.Revision, 0, def, stream.Document)
	require.NoError(t, err)
	staged, err := r.Stream(ctx, stream.ID)
	require.NoError(t, err)
	require.Positive(t, staged.PendingVersion)
	binding, _, err := r.StreamRolloutEvidence(ctx, "first-center", "1/0/", "target", "first", stream.ID)
	require.NoError(t, err)
	require.Equal(t, staged.PendingVersion, binding.VersionID)
	require.Equal(t, staged.Revision, binding.StagedRevision)
	require.Zero(t, binding.ActivatedAt)
	matcher := s.NewSourceInputMatcher()
	catalog := s.NewActivePlanCatalog()
	checkCatalog := func(generation string) {
		t.Helper()
		plans, err := catalog.Plans(ctx)
		require.NoError(t, err)
		var found []ExecutionPlan
		for _, plan := range plans {
			if plan.StreamID == stream.ID && plan.EntryID == "poll" {
				found = append(found, plan)
			}
		}
		if generation == "" {
			require.Empty(t, found)
			return
		}
		require.Len(t, found, 1)
		require.Equal(t, generation, found[0].RolloutBindingIdentity)
	}
	matched, err := matcher.Match(ctx, sourceID, 1, point)
	require.NoError(t, err)
	require.Empty(t, matched)
	checkCatalog("")
	ready = true
	require.NoError(t, s.ActivateReadyProgramV2(ctx))
	matched, err = matcher.Match(ctx, sourceID, 1, point)
	require.NoError(t, err)
	require.Len(t, matched, 1)
	require.Equal(t, first, matched[0].RolloutBindingIdentity)
	checkCatalog(first)
	wire, err := json.Marshal(RawInput{SourceID: sourceID, Plans: matched})
	require.NoError(t, err)
	binding, _, err = r.StreamRolloutEvidence(ctx, "first-center", "1/0/", "target", "first", stream.ID)
	require.NoError(t, err)
	require.Positive(t, binding.ActivatedAt)
	require.True(t, binding.Active)

	active, err := r.Stream(ctx, stream.ID)
	require.NoError(t, err)
	version, err := r.Version(ctx, stream.ID, active.ActiveVersion)
	require.NoError(t, err)
	manifest, err := version.ProgramV2Manifest()
	require.NoError(t, err)
	sources, err := version.Sources()
	require.NoError(t, err)
	bindings, err := version.ProgramV2Bindings()
	require.NoError(t, err)
	active, _, err = r.StageProgramV2(withBinding(second, "second", collection.ID, targetCollection), active.ID, active.Revision, version.ID,
		version.Document, manifest, sources, bindings)
	require.NoError(t, err)
	matched, err = matcher.Match(ctx, sourceID, 1, point)
	require.NoError(t, err)
	require.Len(t, matched, 1)
	require.Equal(t, first, matched[0].RolloutBindingIdentity, "a pending same-version rollback cannot capture input")
	checkCatalog(first)
	require.NoError(t, s.ActivateReadyProgramV2(ctx))
	matched, err = matcher.Match(ctx, sourceID, 1, point)
	require.NoError(t, err)
	require.Len(t, matched, 1)
	require.Equal(t, version.ID, matched[0].VersionID)
	require.Equal(t, second, matched[0].RolloutBindingIdentity)
	checkCatalog(second)
	var queued RawInput
	require.NoError(t, json.Unmarshal(wire, &queued))
	require.Equal(t, first, queued.Plans[0].RolloutBindingIdentity, "an existing envelope retains its original generation")
	binding, _, err = r.StreamRolloutEvidence(ctx, "first-center", "1/0/", "target", "first", active.ID)
	require.NoError(t, err)
	require.False(t, binding.Active)
}

func TestProgramV2PlansAllEntriesAndCandidateReadiness(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := programV2ServiceContext("uns.stream.manage", "uns.source", "uns.read")
	programV2SourceFixture(t, store, 8101)
	programV2SourceFixture(t, store, 8102)
	s := New(nil, programV2RealExecutor{}, "")
	s.SetAsyncReady(func() bool { return true })
	ready := map[int64]bool{}
	s.SetWatchState(func(query WatchQuery) string {
		if ready[query.SourceID] && query.ConfigRevision == 1 && len(query.ResourceRefs) == 1 {
			return "ready"
		}
		return "starting"
	})
	def := programV2Definition(`module.exports=api=>{
 const a=api.sources.use({id:"8101",resources:["opcua:ns=2;s=temp"]});
 const b=api.sources.use({id:"8102",resources:["opcua:ns=2;s=temp"]});
 api.stream.onSource({id:"a",source:a,resourceRefs:["opcua:ns=2;s=temp"]},ctx=>ctx.input);
 api.stream.onSource({id:"b",source:b,resourceRefs:["opcua:ns=2;s=temp"]},ctx=>ctx.input);
 api.stream.every({id:"tick",intervalMs:1000},()=>1);
 api.stream.onRequest({id:"request"},ctx=>ctx.input);
};`)
	created, err := s.saveProgramV2(ctx, 0, 0, def, programV2Raw(t, def))
	require.NoError(t, err)
	r := repo.NewSourceStreamRepo(store)
	item, err := r.Stream(ctx, created["id"].(int64))
	require.NoError(t, err)
	_, err = s.deployProgramV2(ctx, item, item.Revision, 0, def, item.Document)
	require.NoError(t, err)
	active, err := s.Plans(ctx)
	require.NoError(t, err)
	require.Empty(t, active, "candidate never enters business dispatch")
	watch, err := s.WatchPlans(ctx)
	require.NoError(t, err)
	require.Len(t, watch, 4)
	catalog := s.NewActivePlanCatalog()
	cachedWatch, err := catalog.WatchPlans(ctx)
	require.NoError(t, err)
	require.Len(t, cachedWatch, 4)
	for _, plan := range cachedWatch {
		require.True(t, plan.Candidate)
	}
	for _, plan := range watch {
		require.True(t, plan.Candidate)
		require.False(t, plan.MatchesSourceInput(8101, "opcua:ns=2;s=temp"))
	}
	ready[8101] = true
	require.NoError(t, s.ActivateReadyProgramV2(ctx))
	active, err = s.Plans(ctx)
	require.NoError(t, err)
	require.Empty(t, active, "one ready Source cannot activate a multi-Source version")
	ready[8102] = true
	require.NoError(t, s.ActivateReadyProgramV2(ctx))
	active, err = s.Plans(ctx)
	require.NoError(t, err)
	require.Len(t, active, 4)
	cachedActive, err := catalog.Plans(ctx)
	require.NoError(t, err)
	require.Len(t, cachedActive, 4)
	for _, plan := range cachedActive {
		require.False(t, plan.Candidate)
	}
	stored, err := r.Stream(ctx, item.ID)
	require.NoError(t, err)
	require.Zero(t, stored.PendingVersion)
	version, err := r.Version(ctx, item.ID, stored.ActiveVersion)
	require.NoError(t, err)
	require.Positive(t, version.ActivatedAt)
	for _, plan := range active {
		require.False(t, plan.Candidate)
		_, err := s.loadPlan(context.Background(), plan.ExecutionRef)
		require.NoError(t, err)
		wrong := plan.ExecutionRef
		wrong.EntryID = "missing"
		_, err = s.loadPlan(ctx, wrong)
		require.Error(t, err)
		if plan.Entry.Kind == "source-event" {
			require.True(t, plan.MatchesSourceInput(plan.SourceID, "opcua:ns=2;s=temp"))
			wrong = plan.ExecutionRef
			wrong.SourceRevision++
			_, err = s.loadPlan(ctx, wrong)
			require.Error(t, err)
		} else {
			require.Zero(t, plan.SourceID)
			require.False(t, plan.MatchesSourceInput(8101, "opcua:ns=2;s=temp"))
		}
	}
	currentSource, err := r.Source(ctx, 8102)
	require.NoError(t, err)
	_, err = r.ChangeSource(ctx, currentSource.ID, currentSource.Revision, func(_ *gorm.DB, source *repo.Source) error {
		source.ConfigRevision++
		return nil
	})
	require.NoError(t, err)
	_, err = s.loadPlan(ctx, active[0].ExecutionRef)
	require.ErrorIs(t, err, errInactivePlan, "changed snapshot invalidates the whole frozen program")
}

// 每轮遍历乱序输入；索引随活动计划建立，不计入稳态查找时间。
func BenchmarkStreamSourceResourceMatch(b *testing.B) {
	for _, tc := range []struct {
		name, prefix string
		size         int
	}{
		{"opcua-10000", "opcua:ns=2;s=Plant.Unit01.Device.Signal", 10000},
		{"mqtt-512", "mqtt:plant/assembly/signal/", 512},
	} {
		b.Run(tc.name, func(b *testing.B) {
			refs := make([]string, tc.size)
			for i := range refs {
				refs[i] = fmt.Sprintf("%s%05d", tc.prefix, i)
			}
			inputs := make([]string, len(refs))
			for i, k := range rand.New(rand.NewSource(7)).Perm(len(refs)) {
				inputs[i] = strings.Clone(refs[k])
			}
			plans := []ExecutionPlan{{ExecutionRef: ExecutionRef{SourceID: 7}, Entry: &streamexec.ProgramEntry{Kind: "source-event", ResourceRefs: refs}}}
			service := &Service{}
			service.indexActiveSourcePlans(plans)
			b.ReportAllocs()
			for b.Loop() {
				for _, input := range inputs {
					if !plans[0].MatchesSourceInput(7, input) {
						b.Fatal(input)
					}
				}
			}
		})
	}
}

func TestStreamSourceResourceIndex(t *testing.T) {
	refs := []string{"opcua:ns=2;s=pressure", "mqtt:line/temperature", "mqtt:line/+/temperature", "mqtt:factory/#", "custom:exact"}
	for i := 0; i < 32; i++ {
		refs = append(refs, fmt.Sprintf("custom:%d", i))
	}
	plan := ExecutionPlan{ExecutionRef: ExecutionRef{StreamID: 1, VersionID: 1, EntryID: "read", SourceID: 7}, Entry: &streamexec.ProgramEntry{Kind: "source-event", ResourceRefs: refs}}
	plans := []ExecutionPlan{plan}
	service := &Service{}
	service.indexActiveSourcePlans(plans)
	require.NotNil(t, plans[0].resourceIndex)
	for _, tc := range []struct {
		ref  string
		want bool
	}{
		{"opcua:ns=2;s=pressure", true}, {"opcua:ns=3;s=pressure", false},
		{"custom:exact", true}, {"custom:missing", false}, {"mqtt:line/temperature", true},
		{"mqtt:factory", true}, {"mqtt:line/a/temperature", true}, {"mqtt:$SYS/status", false},
		{"mqtt:line/+/temperature", true}, {"mqtt:line/a/b/temperature", false},
		{"mqtt:factory/line/state", true}, {"mqtt:other", false},
	} {
		require.Equal(t, tc.want, plan.MatchesSourceInput(7, tc.ref))
		require.Equal(t, tc.want, plans[0].MatchesSourceInput(7, tc.ref))
	}
	require.False(t, plans[0].MatchesSourceInput(8, refs[0]))
	candidate := plans[0]
	candidate.Candidate = true
	require.False(t, candidate.MatchesSourceInput(7, refs[0]))
	reloaded := []ExecutionPlan{plan}
	service.indexActiveSourcePlans(reloaded)
	require.Same(t, plans[0].resourceIndex, reloaded[0].resourceIndex)
	revised := plan
	revised.VersionID++
	revised.Entry = &streamexec.ProgramEntry{Kind: "source-event", ResourceRefs: refs[1:]}
	current := []ExecutionPlan{revised}
	service.indexActiveSourcePlans(current)
	require.False(t, current[0].MatchesSourceInput(7, refs[0]))
	require.True(t, plans[0].MatchesSourceInput(7, refs[0]))
	require.NotContains(t, service.sourceIndexes, plan.ExecutionRef)
	service.indexActiveSourcePlans(nil)
	require.Empty(t, service.sourceIndexes)
}

func TestProgramV2PlansRejectMalformedSnapshotsAndMQTTMatching(t *testing.T) {
	manifest := streamexec.ProgramManifest{Sources: []streamexec.ProgramSource{{ID: "8101", Resources: []string{"mqtt:factory/+/telemetry"}}},
		Topics: []streamexec.ProgramTopic{}, Entries: []streamexec.ProgramEntry{{ID: "mqtt", Kind: "source-event", SourceID: "8101", ResourceRefs: []string{"mqtt:factory/+/telemetry"}, QoS: 1}}}
	encoded, err := json.Marshal(manifest)
	require.NoError(t, err)
	snapshots, err := json.Marshal([]repo.StreamSourceSnapshot{{Alias: "8101", SourceID: 8101, ConfigRevision: 1, Resources: []string{"mqtt:factory/+/telemetry"}}})
	require.NoError(t, err)
	def := programV2Definition(`module.exports=api=>{const s=api.sources.use({id:"8101",resources:["mqtt:factory/+/telemetry"]});api.stream.onSource({id:"mqtt",source:s,resourceRefs:["mqtt:factory/+/telemetry"],qos:1},ctx=>ctx.input);};`)
	item := repo.StreamExecution{Stream: repo.Stream{ID: 101}, Version: repo.StreamVersion{ID: 102, StreamID: 101, ActivatedAt: 1, Document: programV2Raw(t, def), ProgramManifest: string(encoded), SourceManifest: string(snapshots)}}
	plans, err := programV2Plans(item, false)
	require.NoError(t, err)
	require.Len(t, plans, 1)
	require.True(t, plans[0].MatchesSourceInput(8101, "mqtt:factory/press/telemetry"))
	require.False(t, plans[0].MatchesSourceInput(8101, "mqtt:factory/press/other"))
	require.False(t, plans[0].MatchesSourceInput(8102, "mqtt:factory/press/telemetry"))
	item.Version.ActivatedAt = 0
	_, err = programV2Plans(item, false)
	require.ErrorIs(t, err, errInactivePlan)
	_, err = programV2Plans(item, true)
	require.NoError(t, err)
	item.Version.SourceManifest = `[]`
	_, err = programV2Plans(item, true)
	require.ErrorIs(t, err, repo.ErrInvalidArgument)
	legacyDownlink := ExecutionPlan{ExecutionRef: ExecutionRef{SourceID: 8101}, Definition: StreamDefinition{Model: Subscribe, NativeResourceRefs: []string{"mqtt:factory/press/telemetry"}}}
	require.False(t, legacyDownlink.MatchesSourceInput(8101, "mqtt:factory/press/telemetry"))
}

// 同一 UNS 事件冻结每个入口的独立身份；真实执行器和持久结果不会在重投时重新执行。
func TestProgramV2PlansMatchEveryUNSEntryAndPreserveLineage(t *testing.T) {
	store, dsn := testkit.NewTestDB(t)
	ctx := programV2ServiceContext("uns.stream.manage", "uns.read", "uns.write")
	topic, err := repo.NewUnsRepo(store).CreateUnsNode(ctx, repo.UnsNode{Name: "Program input", Type: 2, TopicType: 3,
		Schema: json.RawMessage(`{"fields":[{"name":"value","type":"double"}]}`)}, nil, nil)
	require.NoError(t, err)
	sink, err := dataingest.New(ctx, config.DataIngestConf{Enabled: true}, dsn)
	require.NoError(t, err)
	defer sink.Close()
	s := New(nil, programV2RealExecutor{}, "")
	require.NoError(t, s.StartProgramExecutions(ctx))
	t.Cleanup(s.Close)
	s.SetAsyncReady(func() bool { return true })
	code := fmt.Sprintf(`module.exports=api=>{
 const topic=api.uns.use({topicId:%q});
 api.stream.onTopic({id:"first",topics:[topic]},ctx=>({value:ctx.input.value+1}));
 api.stream.onTopic({id:"second",topics:[topic]},ctx=>({value:ctx.input.value+2}));
};`, strconv.FormatInt(topic.ID, 10))
	def := programV2Definition(code)
	created, err := s.saveProgramV2(ctx, 0, 0, def, programV2Raw(t, def))
	require.NoError(t, err)
	r := repo.NewSourceStreamRepo(store)
	stream, err := r.Stream(ctx, created["id"].(int64))
	require.NoError(t, err)
	_, err = s.deployProgramV2(ctx, stream, stream.Revision, 0, def, stream.Document)
	require.NoError(t, err)
	stream, err = r.Stream(ctx, stream.ID)
	require.NoError(t, err)
	event := dataingest.StreamEvent{MessageID: "multi-entry-event", TopicID: topic.ID, ReceivedAt: time.Now(), Data: map[string]any{"value": 7}}
	require.NoError(t, s.MatchProgramEvent(ctx, event, sink))
	for i, entry := range []string{"first", "second"} {
		id := repo.ProgramRunIdentity(event.MessageID, stream.ID, stream.ActiveVersion, entry)
		run, err := r.Run(ctx, id)
		require.NoError(t, err)
		require.Equal(t, "succeeded", run.Status)
		require.Equal(t, entry, run.EntryID)
		task, err := r.Task(ctx, id)
		require.NoError(t, err)
		var result streamexec.ProgramResult
		require.NoError(t, json.Unmarshal([]byte(task.Output), &result))
		require.JSONEq(t, fmt.Sprintf(`{"value":%d}`, 8+i), string(result.Data))
	}
	require.NoError(t, s.MatchProgramEvent(ctx, event, sink))
	var count int64
	require.NoError(t, store.CommonDB().Model(&repo.StreamRun{}).Where("stream_id=?", stream.ID).Count(&count).Error)
	require.EqualValues(t, 2, count)
	event.MessageID = "feedback-event"
	event.Lineage = []int64{stream.ID}
	require.NoError(t, s.MatchProgramEvent(ctx, event, sink))
	require.NoError(t, store.CommonDB().Model(&repo.StreamRun{}).Where("stream_id=?", stream.ID).Count(&count).Error)
	require.EqualValues(t, 2, count, "feedback does not create another execution")
}

func TestPublishedCollectionFlowUsesFrozenTargets(t *testing.T) {
	flow := publishedCollectionFlow([]streamexec.ProgramSource{{ID: "s", Resources: []string{"private"}}}, []repo.ProgramUNSBinding{
		{Reference: streamexec.ProgramTopic{TopicID: "topic", Access: "write"}, CollectionID: "table"},
		{Reference: streamexec.ProgramTopic{CollectionID: "table", Access: "write"}, CollectionID: "table"},
		{Reference: streamexec.ProgramTopic{CollectionID: "input", Access: "read"}, CollectionID: "input"},
		{Reference: streamexec.ProgramTopic{CollectionID: "cloud", Location: "cloud", Access: "write"}, CollectionID: "cloud"},
	})
	require.Equal(t, map[string][]string{"sourceIds": {"s"}, "collectionIds": {"table"}}, flow)
}
