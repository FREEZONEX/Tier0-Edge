package sourcestream

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
	"backend/internal/streamexec"
	"gorm.io/gorm"
)

var ErrDurableStreamPaused = errors.New("collectorBatch.inactiveDurableReference")

// ScalarPollSize returns the number of scalar events per unfiltered industrial
// scalar poll. A point output policy can emit structured events instead.
func (p ExecutionPlan) ScalarPollSize() int {
	if p.Entry == nil || p.HasPointOutput() {
		return 0
	}
	refs := p.Entry.ResourceRefs
	if len(refs) == 0 {
		return 0
	}
	prefix, _, _ := strings.Cut(refs[0], ":")
	if Protocol(prefix).UsesIndustrialAcquisition() && standardResourcePrefix(refs, prefix+":") {
		return len(refs)
	}
	return 0
}

// StandardCollectorMaxInputs keeps a sealed frame within the existing Sample
// write budget even when every frozen tag matches a single incoming payload.
func StandardCollectorMaxInputs(plan ExecutionPlan) int {
	limit, _ := standardCollectorInputBudget(plan)
	return limit
}

func standardCollectorInputBudget(plan ExecutionPlan) (limit int, expandsObjects bool) {
	if !IsStandardCollectorPlan(plan) {
		return 0, false
	}
	if plan.Definition.programBindings()[0].Alias != "tags" {
		return MaxRawSampleWindowSize, false
	}
	code := plan.Definition.Script.Code
	var tags []standardTag
	if _, ok := standardLiteral(code, "\nconst TAGS = ", &tags); !ok || len(tags) == 0 {
		return 0, false
	}
	// This literal line exists only in the complete, verified editor
	// template that expands object payloads. Embedded tag strings are JSON.
	expandsObjects = expandedStandardTagProgram(code)
	// Industrial scalar polls emit one scalar per exact resource.
	// Only tags bound to that resource can write for this input. Never apply
	// this bound to wildcard or object-valued protocols.
	if plan.ScalarPollSize() > 0 {
		counts := make(map[string]int, len(tags))
		peak := 0
		for _, tag := range tags {
			counts[tag.ResourceRef]++
			peak = max(peak, counts[tag.ResourceRef])
		}
		return max(1, MaxRawSampleWindowSize/peak), expandsObjects
	}
	outputs := len(tags)
	if expandsObjects {
		const maxLeaves = 64 // flattenScalars returns once out.length reaches 64.
		for _, tag := range tags {
			if tag.JSONPath == "" {
				outputs += maxLeaves - 1
			}
		}
	}
	return max(1, min(MaxRawSampleWindowSize, repo.MaxProgramSourceSampleBatch/outputs)), expandsObjects
}

// CollectorBatchStorageSupported is checked when the producer refreshes its
// frozen plans.
func CollectorBatchStorageSupported(ctx context.Context, plan ExecutionPlan) (bool, error) {
	if plan.Manifest == nil || len(plan.Manifest.Topics) == 0 {
		return false, nil
	}
	deferred := isDeferredMQTTPotentialPlan(plan)
	if deferred && !plan.HasPointMQTTSubscription() {
		r := repo.NewSourceStreamRepo(ctx)
		version, err := r.CollectorVersion(ctx, plan.StreamID, plan.VersionID)
		if err != nil {
			return false, err
		}
		sources, err := r.ProgramVersionSources(ctx, version)
		if errors.Is(err, repo.ErrConflict) || errors.Is(err, repo.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if len(deferredMQTTBatchCandidate(version, plan.SourceID, sources)) == 0 {
			return false, nil
		}
	}
	checkedMirror := false
	for _, topic := range plan.Manifest.Topics {
		if topic.CollectionID == "" || topic.Location != "" || topic.TopicID != "" {
			return false, nil
		}
		policy, err := repo.CollectionStorage(ctx, topic.CollectionID)
		if err != nil {
			return false, err
		}
		if policy.Mode == "local" {
			continue
		}
		if policy.Mode != "both" {
			return false, nil
		}
		if !checkedMirror {
			if !IsStandardCollectorPlan(plan) && !IsBatchableSourcePlan(plan) && !deferred {
				return false, nil
			}
			ready, err := collectorRolloutSampleRecorded(ctx, plan.ExecutionRef)
			if err != nil || !ready {
				return false, err
			}
			checkedMirror = true
		}
	}
	return true, nil
}

// The ordinary writer binds the first Rollout sample to its exact Fleet event.
// After that immutable candidate is recorded, later samples can use the batch.
func collectorRolloutSampleRecorded(ctx context.Context, ref ExecutionRef) (bool, error) {
	if ref.RolloutBindingIdentity == "" {
		return true, nil
	}
	return repo.NewSourceStreamRepo(ctx).HasStreamRolloutSample(ctx, ref.RolloutBindingIdentity)
}

type CollectorInputBatch struct {
	BatchID   string
	Inputs    []RawInput
	Partition *int
}

// Keep one immutable, validated definition per service. Only the collector
// reads its point indexes. Live Source, Stream and authority checks stay in
// ProcessStandardCollectorBatch, as do all per-group and per-input state.
type collectorDefinitionCache struct {
	mu         sync.Mutex
	ref        ExecutionRef
	version    repo.StreamVersion
	definition StreamDefinition
}

func (c *collectorDefinitionCache) resolve(stream repo.Stream, version repo.StreamVersion, ref ExecutionRef) (StreamDefinition, error) {
	// Delivery mode belongs to the RAW envelope, not the version.
	ref.DetachedPointMQTT = false
	const maxSnapshotBytes = 8 << 20
	if len(version.SourceManifest) < 64<<10 || len(version.SourceManifest)+len(version.ProgramManifest)+len(version.Document) > maxSnapshotBytes ||
		stream.Status != "enabled" || stream.ActiveVersion != version.ID || version.ActivatedAt <= 0 ||
		stream.ID != version.StreamID || stream.ID != ref.StreamID || version.ID != ref.VersionID {
		return resolveFrozenProgramV2Plan(stream, version, ref)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	// StreamVersion equality includes the exact document and both manifests.
	if c.ref == ref && c.version == version {
		return c.definition, nil
	}
	def, err := resolveFrozenProgramV2Plan(stream, version, ref)
	if err == nil {
		c.ref, c.version, c.definition = ref, version, def
	}
	return def, err
}

type collectorGroupContextKey struct{}

type collectorPreparedGroup struct {
	ctx      context.Context
	entries  []unsmeta.SealedCollectorGroupEntry
	releases []func()
	frozen   *collectorGroupFrozenPlan
	jobs     []collectorDeferredJob
	batches  []CollectorInputBatch
	results  map[string][]streamexec.ProgramResult
}

type collectorGroupFrozenPlan struct {
	stream            repo.Stream
	version           repo.StreamVersion
	def               StreamDefinition
	manifest          streamexec.ProgramManifest
	sources           []repo.Source
	bindings          []repo.ProgramUNSBinding
	resources         *sourceResourceIndex
	deferred          map[string]streamexec.ProgramSource
	limit             int
	expandsObjects    bool
	deferredPotential bool
	allowMirror       bool
}

func (s *Service) ProcessStandardCollectorGroup(ctx context.Context, batches []CollectorInputBatch, sink StreamSink) error {
	partitioned, _ := ctx.Value(partitionedCollectorContextKey{}).(bool)
	if !partitioned || len(batches) < 2 || len(batches) > 16 {
		return ErrBatchUnsupported
	}
	var first ExecutionRef
	total := 0
	seenBatches := make(map[string]bool, len(batches))
	seenInputs := make(map[string]bool)
	for i, batch := range batches {
		if !repo.IsDurableRawMessageID(batch.BatchID) || seenBatches[batch.BatchID] || len(batch.Inputs) == 0 || len(batch.Inputs[0].Plans) != 1 {
			return ErrBatchUnsupported
		}
		seenBatches[batch.BatchID] = true
		for _, input := range batch.Inputs {
			if seenInputs[input.MessageID] {
				return ErrBatchUnsupported
			}
			seenInputs[input.MessageID] = true
		}
		ref := batch.Inputs[0].Plans[0]
		if i == 0 {
			first = ref
		} else if ref != first {
			return ErrBatchUnsupported
		}
		total += len(batch.Inputs)
		if total > 8*repo.MaxProgramSourceSampleBatch {
			return ErrBatchUnsupported
		}
	}
	keys := make([]repo.ProgramSourceBatchKey, len(batches))
	for i, batch := range batches {
		keys[i] = repo.ProgramSourceBatchKey{StreamID: first.StreamID, VersionID: first.VersionID, EntryID: first.EntryID, BatchID: batch.BatchID}
	}
	committed, err := repo.ProgramSourceAnyBatchCommitted(ctx, keys)
	if err != nil {
		return err
	}
	if committed {
		return ErrBatchUnsupported
	}
	group := &collectorPreparedGroup{batches: batches}
	defer func() {
		for _, release := range group.releases {
			release()
		}
		*group = collectorPreparedGroup{}
	}()
	groupCtx := context.WithValue(ctx, collectorGroupContextKey{}, group)
	for _, batch := range batches {
		batchCtx := groupCtx
		if batch.Partition != nil {
			if *batch.Partition < 0 {
				return ErrBatchUnsupported
			}
			batchCtx = WithPartitionedCollectorLane(groupCtx, *batch.Partition)
		}
		if err := s.ProcessStandardCollectorBatch(batchCtx, batch.BatchID, batch.Inputs, sink); err != nil {
			return err
		}
	}
	if group.ctx == nil || len(group.entries) != len(batches) {
		return ErrBatchUnsupported
	}
	_, err = unsmeta.CommitSealedCollectorGroupWithDispatch(group.ctx, group.entries, func() { s.dispatchCollectorGroupJobs(group.jobs) })
	if errors.Is(err, unsmeta.ErrInvalid) {
		return ErrBatchUnsupported
	}
	return err
}

// ProcessStandardCollectorBatch is the sole consumer for an immutable batch
// envelope. Its members are never redelivered through the per-input writer.
func (s *Service) ProcessStandardCollectorBatch(ctx context.Context, batchID string, raws []RawInput, sink StreamSink) error {
	started := time.Now()
	expiry := repo.StreamRawExpiry(batchID)
	durable := repo.IsDurableRawMessageID(batchID)
	if expiry == 0 && !durable || len(raws) == 0 || len(raws) > MaxRawSampleWindowSize || len(raws[0].Plans) != 1 {
		return fmt.Errorf("%w: collectorBatch.expiry", repo.ErrInvalidArgument)
	}
	ref := raws[0].Plans[0]
	if ref.EntryID == "" || ref.SourceID <= 0 || ref.StreamID <= 0 || ref.VersionID <= 0 {
		return fmt.Errorf("%w: collectorBatch.ref", repo.ErrInvalidArgument)
	}
	key := repo.ProgramSourceBatchKey{StreamID: ref.StreamID, VersionID: ref.VersionID, EntryID: ref.EntryID, BatchID: batchID}
	seen := make(map[string]bool, len(raws))
	hash := sha256.New()
	encoder := json.NewEncoder(hash)
	var latest int64
	inputs := make([]json.RawMessage, len(raws))
	for i, raw := range raws {
		deadline := repo.StreamRawExpiry(raw.MessageID)
		if (durable && !repo.IsDurableRawMessageID(raw.MessageID)) || (!durable && deadline == 0) || seen[raw.MessageID] || raw.SourceID != ref.SourceID ||
			len(raw.Plans) != 1 || raw.Plans[0] != ref ||
			raw.Trigger != "" && raw.Trigger != SourceTrigger || raw.TopicID != 0 || raw.CollectionID != "" || raw.MetadataTopicID != "" ||
			raw.Input.ReceivedAt <= 0 || validateRaw(raw, sink) != nil {
			return fmt.Errorf("%w: collectorBatch.member", repo.ErrInvalidArgument)
		}
		latest = max(latest, deadline)
		seen[raw.MessageID] = true
		// Include timestamps, scopes, lineage, member IDs and order. A lost
		// ACK must not allow a changed delivery to reuse the batch identity.
		input, err := json.Marshal(raw.Input.Data)
		if err != nil || len(input) > streamexec.MaxJSONBytes {
			return fmt.Errorf("%w: collectorBatch.latest", repo.ErrInvalidArgument)
		}
		inputs[i] = input
		raw.Input.Data = nil
		if err := encoder.Encode(raw); err != nil {
			return fmt.Errorf("%w: collectorBatch.committed-nil", repo.ErrInvalidArgument)
		}
		// Marshal produces one compact JSON value; the newline delimits it
		// from the next member's metadata without re-encoding point data.
		hash.Write(input)
		hash.Write([]byte{'\n'})
	}
	if latest != expiry {
		return fmt.Errorf("%w: collectorBatch.manifest", repo.ErrInvalidArgument)
	}
	fingerprint := hex.EncodeToString(hash.Sum(nil))
	var err error
	streamexec.ObservePhase(ctx, "collector-batch-fingerprint", started, len(raws))
	started = time.Now()
	if group, _ := ctx.Value(collectorGroupContextKey{}).(*collectorPreparedGroup); group == nil {
		committed, err := repo.ProgramSourceBatchCommitted(ctx, key, fingerprint)
		streamexec.ObservePhase(ctx, "collector-batch-precheck", started, len(raws))
		if err != nil {
			return err
		}
		if committed {
			return unsmeta.PublishCommittedCollectorBatch(ctx, key, len(raws))
		}
	}
	started = time.Now()
	now := started.UnixMilli()
	if !durable && now >= expiry {
		return nil
	}
	members := len(raws)
	active := make([]RawInput, 0, members)
	activeInputs := inputs[:0]
	for i, raw := range raws {
		if durable || repo.StreamRawExpiry(raw.MessageID) > now {
			active = append(active, raw)
			activeInputs = append(activeInputs, inputs[i])
		}
	}
	raws, inputs = active, activeInputs
	planStage := time.Now()
	r := repo.NewSourceStreamRepo(ctx)
	group, _ := ctx.Value(collectorGroupContextKey{}).(*collectorPreparedGroup)
	var stream repo.Stream
	var version repo.StreamVersion
	var def StreamDefinition
	var manifest streamexec.ProgramManifest
	var sub *pointMQTTSubscription
	if durable && ref.DetachedPointMQTT && ref.RolloutBindingIdentity == "" && group == nil {
		if live := s.pointSubscription(ref); live != nil && live.pin != nil && live.sole.Load() {
			sub = live
		}
	}
	if sub != nil {
		stream, version, def, manifest = sub.stream, sub.version, sub.definition, *sub.manifest
	} else if group != nil && group.frozen != nil {
		stream, version, def, manifest = group.frozen.stream, group.frozen.version, group.frozen.def, group.frozen.manifest
	} else {
		stream, err = r.CollectorStream(ctx, ref.StreamID)
		if err != nil {
			return err
		}
		streamexec.ObservePhase(ctx, "collector-plan-stream-read", planStage, len(raws))
		versionReadStage := time.Now()
		version, err = r.CollectorVersion(ctx, ref.StreamID, ref.VersionID)
		if err != nil {
			return err
		}
		streamexec.ObservePhase(ctx, "collector-plan-deployment-read", versionReadStage, len(raws))
		streamexec.ObservePhase(ctx, "collector-plan-version-read", planStage, len(raws))
		versionStage := time.Now()
		def, err = s.collectorDefinition.resolve(stream, version, ref)
		if err != nil {
			return err
		}
		streamexec.ObservePhase(ctx, "collector-plan-version-resolve", versionStage, len(raws))
		versionStage = time.Now()
		manifest, err = version.ProgramV2Manifest()
		if err != nil || len(manifest.Entries) != 1 {
			return fmt.Errorf("%w: collectorBatch.budget", repo.ErrInvalidArgument)
		}
		streamexec.ObservePhase(ctx, "collector-plan-version-manifest", versionStage, len(raws))
	}
	plan := ExecutionPlan{ExecutionRef: ref, Definition: def, Manifest: &manifest, Entry: &manifest.Entries[0], pointMQTT: sub}
	streamexec.ObservePhase(ctx, "collector-plan-version", planStage, len(raws))
	planStage = time.Now()
	partitioned, _ := ctx.Value(partitionedCollectorContextKey{}).(bool)
	var limit int
	var expandsObjects, deferredPotential, allowMirror bool
	var bindings []repo.ProgramUNSBinding
	var resources *sourceResourceIndex
	if group != nil && group.frozen != nil {
		frozen := group.frozen
		limit, expandsObjects, deferredPotential, allowMirror = frozen.limit, frozen.expandsObjects, frozen.deferredPotential, frozen.allowMirror
		bindings, resources = frozen.bindings, frozen.resources
	} else {
		if partitioned && !CanPartitionCollectorPlan(plan) {
			return fmt.Errorf("%w: collectorBatch.partitionPlan", ErrBatchUnsupported)
		}
		limit, expandsObjects = standardCollectorInputBudget(plan)
		// A pinned subscription already validated the complete template and
		// its point list when this immutable version was activated.
		deferredPotential = sub != nil || isDeferredMQTTPotentialPlan(plan)
		allowMirror = limit > 0 || deferredPotential || IsBatchableSourcePlan(plan)
		if allowMirror && ref.RolloutBindingIdentity != "" {
			allowMirror, err = collectorRolloutSampleRecorded(ctx, ref)
			if err != nil {
				return err
			}
		}
		if limit == 0 {
			if !deferredPotential && !IsBatchableSourcePlan(plan) {
				return fmt.Errorf("%w: collectorBatch.bindings", ErrBatchUnsupported)
			}
			limit = MaxRawSampleWindowSize
		}
		bindings, err = version.ProgramV2Bindings()
		if err != nil {
			return err
		}
		if sub != nil {
			resources = sub.resources
		} else {
			resources = newSourceResourceIndex(plan.Entry.ResourceRefs)
		}
	}
	if expandsObjects && members > limit {
		// The expanding template has always had a per-frame fan-out budget.
		// Earlier scalar-only envelopes may predate producer-side sizing.
		return fmt.Errorf("%w: collectorBatch.bindings", ErrBatchUnsupported)
	}
	for _, raw := range raws {
		if !resources.matches(raw.Input.ResourceRef) || slices.Contains(raw.Lineage, ref.StreamID) {
			return fmt.Errorf("%w: collectorBatch.resource", repo.ErrInvalidArgument)
		}
	}
	streamexec.ObservePhase(ctx, "collector-plan-resources", planStage, len(raws))
	planStage = time.Now()
	var sources []repo.Source
	var sourceErr error
	// Group preparation is pure; every envelope rechecks live Source rows under the commit fence.
	if group != nil && group.frozen != nil {
		sources = group.frozen.sources
	} else if !ref.DetachedPointMQTT {
		sources, sourceErr = r.ProgramVersionSources(ctx, version)
	}
	if sourceErr != nil && !errors.Is(sourceErr, repo.ErrConflict) && !errors.Is(sourceErr, repo.ErrNotFound) && !errors.Is(sourceErr, gorm.ErrRecordNotFound) {
		return sourceErr
	}
	if stream.Status != "enabled" || version.ActivatedAt <= 0 || sourceErr != nil {
		if durable {
			if stream.Status == "disabled" && version.ActivatedAt > 0 && sourceErr == nil {
				return fmt.Errorf("%w: %w", repo.ErrConflict, ErrDurableStreamPaused)
			}
			return fmt.Errorf("%w: collectorBatch.inactiveDurableReference", repo.ErrConflict)
		}
		err = repo.NewUnsMetaRepo(ctx).Transaction(ctx, func(tx *gorm.DB) error {
			created, err := repo.ReserveProgramSourceBatch(tx, key, fingerprint, nil)
			if err != nil || !created {
				return err
			}
			r := repo.NewSourceStreamRepo(tx)
			for _, raw := range raws {
				if err := r.DiscardQueuedExecution(ctx, droppedReference(raw.MessageID, ref, ProgramAccess)); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		return unsmeta.PublishCommittedCollectorBatch(ctx, key, len(raws))
	}
	streamexec.ObservePhase(ctx, "collector-plan-sources", planStage, len(raws))
	planStage = time.Now()
	aliases := def.sourceAliases()
	var deferred map[string]streamexec.ProgramSource
	if group != nil && group.frozen != nil {
		deferred = group.frozen.deferred
	} else if ref.DetachedPointMQTT {
		// Storage only captures and discards the frozen publish action. The
		// commit fence validates live sources, and MQTT has its own guard.
		deferred = map[string]streamexec.ProgramSource{"action1": aliases["action1"]}
	} else if deferredPotential {
		deferred = deferredMQTTBatchCandidateUsingDefinition(version, ref.SourceID, sources, &def, nil)
		if len(deferred) == 0 {
			return fmt.Errorf("%w: collectorBatch.deferredSource", ErrBatchUnsupported)
		}
	}
	if group != nil && group.frozen == nil {
		group.frozen = &collectorGroupFrozenPlan{stream: stream, version: version, def: def, manifest: manifest, sources: sources,
			bindings: bindings, resources: resources, deferred: deferred, limit: limit, expandsObjects: expandsObjects,
			deferredPotential: deferredPotential, allowMirror: allowMirror}
	}
	ctx, owner, release, err := s.acquireProgramExecution(ctx)
	if err != nil {
		return err
	}
	keepRelease := false
	defer func() {
		if !keepRelease {
			release()
		}
	}()
	ctx, err = s.withRequestAuthority(ctx, version, ref.EntryID, true)
	if err != nil {
		return err
	}
	if hasRequestExecutionGuard(ctx) {
		return fmt.Errorf("%w: collectorBatch.commit", repo.ErrInvalidArgument)
	}
	executor, ok := s.executor.(programV2Executor)
	if !ok {
		return ErrUnavailable
	}
	allowed := programOutputBindings(bindings)
	allowedTopics := make(map[string]streamexec.ProgramTopic, len(manifest.Topics))
	for _, topic := range manifest.Topics {
		allowedTopics[topic.Key()] = topic
	}
	folder := compileOPCUAFolderProgram(def, manifest)
	ads := compileADSPointProgram(def, manifest)
	request := streamexec.ProgramRequest{Code: def.Script.Code, SourceAliases: aliases, EntryID: ref.EntryID,
		TimeoutMs: def.Script.TimeoutMs, ExpectedManifest: &manifest, DeferredMQTTSources: deferred}
	if ref.DetachedPointMQTT {
		if !durable || len(deferred["action1"].Resources) != 1 {
			return repo.ErrInvalidArgument
		}
		if sub != nil {
			folder = sub.program
		} else {
			folder = plan.compilePointMQTT()
		}
		if folder == nil {
			return repo.ErrInvalidArgument
		}
	}
	scope := owner + ":" + strconv.FormatInt(ref.StreamID, 10) + ":" + strconv.FormatInt(ref.VersionID, 10) + ":" + ref.EntryID + ":sample:"
	commits := make([]unsmeta.SourceSampleCommit, len(raws))
	deferredCalls := make([][]streamexec.ProgramCall, len(raws))
	deferredDrops := make([]int, len(raws))
	lanes := min(s.rawExecutionSlots(), len(raws))
	if partitioned {
		lanes = 1
	}
	failures := make([]error, lanes)
	var workers sync.WaitGroup
	streamexec.ObservePhase(ctx, "collector-plan-authority", planStage, len(raws))
	streamexec.ObservePhase(ctx, "collector-batch-plan", started, len(raws))
	started = time.Now()
	batchExecutor, canBatch := executor.(pureBatchExecutor)
	if len(deferred) > 0 && (!canBatch || folder != nil && !ref.DetachedPointMQTT || !streamexec.DeferredMQTTEligible(request)) {
		return fmt.Errorf("%w: collectorBatch.deferredExecutor", ErrBatchUnsupported)
	}
	batchLimit := streamexec.MaxPureProgramBatch
	if bounded, ok := executor.(interface {
		PureProgramRequestBatchLimit(streamexec.ProgramRequest) int
	}); ok {
		batchLimit = max(1, min(bounded.PureProgramRequestBatchLimit(request), streamexec.MaxStatelessProgramBatch))
	} else if bounded, ok := executor.(interface{ PureProgramBatchLimit(string) int }); ok {
		batchLimit = max(1, min(bounded.PureProgramBatchLimit(def.Script.Code), streamexec.MaxStatelessProgramBatch))
	}
	if group != nil && group.results == nil && partitioned && len(deferred) > 0 && !ref.DetachedPointMQTT {
		groupRequest := request
		groupRequest.WorkerScope = scope + "1"
		if err := s.prepareCollectorGroupResults(ctx, group, batchExecutor, groupRequest, ref, def, resources, sink, batchLimit); err != nil {
			return err
		}
	}
	for lane := range lanes {
		workers.Go(func() {
			req := request
			req.WorkerScope = collectorRequestWorkerScope(ctx, scope, partitioned, lane)
			var template []byte
			if canBatch && folder == nil && ads == nil && (group == nil || group.results == nil) {
				var err error
				template, err = json.Marshal(req)
				if err != nil || len(template) > streamexec.MaxPureProgramBatchBytes {
					failures[lane] = streamexec.ErrInput
					return
				}
			}
			runMember := func(i int) error {
				var outputs []streamexec.ProgramOutput
				var handled bool
				if ads != nil {
					var out *streamexec.ProgramOutput
					out, handled = ads.output(raws[i].Input.ResourceRef, inputs[i])
					if out != nil {
						outputs = []streamexec.ProgramOutput{*out}
					}
				}
				if !handled {
					var err error
					outputs, err = collectorMemberOutputs(ctx, executor, req, folder, def, ref, raws[i], inputs[i], nil, allowedTopics)
					if err != nil {
						return err
					}
				}
				commit, err := collectorCommit(allowed, raws[i], ref, version, owner, outputs)
				if err != nil {
					return err
				}
				commits[i] = commit
				return nil
			}
			for i := lane; i < len(raws); {
				if err := ctx.Err(); err != nil {
					failures[lane] = err
					return
				}
				if !canBatch || folder != nil || ads != nil {
					if err := runMember(i); err != nil {
						failures[lane] = err
						return
					}
					i += lanes
					continue
				}
				indexes := make([]int, 0, batchLimit)
				requests := make([]streamexec.ProgramRequest, 0, batchLimit)
				inputBytes := len(template)
				for i < len(raws) && len(indexes) < batchLimit {
					meta, err := collectorMemberContext(def, ref, raws[i], inputs[i])
					if err != nil {
						failures[lane] = err
						return
					}
					memberBytes := len(inputs[i]) + len(meta) + 64
					if inputBytes+memberBytes > streamexec.MaxPureProgramBatchBytes {
						if len(indexes) == 0 {
							failures[lane] = streamexec.ErrInput
							return
						}
						break
					}
					inputBytes += memberBytes
					member := req
					member.Input, member.Context = inputs[i], meta
					indexes = append(indexes, i)
					requests = append(requests, member)
					i += lanes
				}
				var results []streamexec.ProgramResult
				var err error
				if group != nil && group.results != nil {
					cached := group.results[batchID]
					if len(cached) != len(raws) {
						failures[lane] = ErrBatchUnsupported
						return
					}
					results = make([]streamexec.ProgramResult, len(indexes))
					for k, j := range indexes {
						results[k] = cached[j]
					}
				} else {
					results, err = s.executeCollectorBatch(ctx, batchExecutor, requests, partitioned, len(deferred) > 0)
				}
				if err != nil {
					// A transport or executor rejection fails the whole window.
					// Only a contract the batch endpoint does not accept falls
					// back to individual calls, so failures stay diagnosable.
					if !errors.Is(err, streamexec.ErrInput) || len(deferred) > 0 {
						failures[lane] = err
						return
					}
					for _, j := range indexes {
						if err := runMember(j); err != nil {
							failures[lane] = err
							return
						}
					}
					continue
				}
				if len(results) != len(indexes) {
					failures[lane] = streamexec.ErrOutput
					return
				}
				for k, j := range indexes {
					if err := streamexec.ValidateDeferredMQTTPublishes(requests[k], results[k]); err != nil {
						failures[lane] = err
						return
					}
					deferredCalls[j] = results[k].DeferredPublishes
					deferredDrops[j] = results[k].DeferredDropped
					outputs, err := collectorMemberOutputs(ctx, executor, requests[k], folder, def, ref, raws[j], inputs[j], &results[k], allowedTopics)
					if err != nil {
						failures[lane] = err
						return
					}
					commit, err := collectorCommit(allowed, raws[j], ref, version, owner, outputs)
					if err != nil {
						failures[lane] = err
						return
					}
					commits[j] = commit
				}
			}
		})
	}
	workers.Wait()
	streamexec.ObservePhase(ctx, "collector-batch-execute", started, len(raws))
	if err := errors.Join(failures...); err != nil {
		return err
	}
	if !collectorBatchConsistent(commits) {
		return fmt.Errorf("%w: collectorBatch.shape", ErrBatchUnsupported)
	}
	if partitioned && !collectorPartitionWritesMatch(raws, commits) {
		return fmt.Errorf("%w: collectorBatch.partitionWrite", repo.ErrInvalidArgument)
	}
	// A sealed point-only batch in the single ordered durable queue
	// has the same point ownership as an individual partition. Use the
	// shared Stream fence so a slow insert cannot hold the MQTT reader.
	if partitioned || ref.DetachedPointMQTT && collectorPartitionWritesMatch(raws, commits) {
		ctx = unsmeta.WithIndependentCollectorPartition(ctx)
		if sub != nil {
			commits[0].Claim.Deployment = sub.pin
		}
	}
	started = time.Now()
	if !ref.DetachedPointMQTT && len(deferred["action1"].Resources) == 1 && plan.HasPointOutput() && directOPCUAPointWorkflow(plan) {
		for i, calls := range deferredCalls {
			if len(calls) == 1 && len(commits[i].Batch.Writes) == 1 {
				commits[i].RepeatedTime = new(bool)
			}
		}
	}
	dispatch := func() {
		if ref.DetachedPointMQTT {
			return
		}
		for _, count := range deferredDrops {
			s.recordDeferredMQTTCaptureDrops(count)
		}
		var calls []streamexec.ProgramCall
		for i, items := range deferredCalls {
			if repeated := commits[i].RepeatedTime; repeated != nil && *repeated && replayedWindow(items[0], commits[i].Batch.Writes[0]) {
				continue
			}
			calls = append(calls, items...)
		}
		if len(calls) > 0 {
			orderKey := ""
			if lane, ok := ctx.Value(partitionedCollectorLaneKey{}).(int); partitioned && ok && lane >= 0 {
				orderKey = strconv.Itoa(lane)
			}
			job := deferredMQTTJob{streamID: ref.StreamID, versionID: ref.VersionID, inputSourceID: ref.SourceID, entryID: ref.EntryID, orderKey: orderKey, claim: &commits[0].Claim, calls: calls}
			if group != nil {
				group.jobs = append(group.jobs, collectorDeferredJob{ctx: ctx, job: job})
			} else {
				s.enqueueDeferredMQTT(ctx, job)
			}
		}
	}
	if group, _ := ctx.Value(collectorGroupContextKey{}).(*collectorPreparedGroup); group != nil {
		if group.ctx == nil {
			group.ctx = ctx
		}
		group.entries = append(group.entries, unsmeta.SealedCollectorGroupEntry{Key: key, Fingerprint: fingerprint, Commits: commits, AllowMirror: allowMirror, Dispatch: dispatch})
		group.releases = append(group.releases, release)
		keepRelease = true
		return nil
	}
	_, err = unsmeta.CommitStandardCollectorBatchWithDispatch(ctx, key, fingerprint, commits, allowMirror, dispatch)
	streamexec.ObservePhase(ctx, "collector-batch-commit", started, len(commits))
	return err
}

// Only the visual OPC UA collector's direct publish mirrors a point write.
// Custom scripts and independent actions keep their original delivery semantics.
func directOPCUAPointWorkflow(plan ExecutionPlan) bool {
	if plan.Entry == nil || plan.EntryID != "collect" || plan.programSourceBinding().Alias != "points" ||
		len(plan.Entry.ResourceRefs) == 0 || !strings.HasPrefix(plan.Entry.ResourceRefs[0], "opcua:") {
		return false
	}
	var flow struct {
		Version int
		Trigger struct{ Collector string }
		Actions []struct {
			Kind, Operation string
			Topic           json.RawMessage
			Payload         struct{ Kind, Step, Path string }
		}
		Connections []json.RawMessage
	}
	if json.Unmarshal(plan.Definition.Extensions["tier0Workflow"], &flow) != nil || flow.Version != 1 ||
		flow.Trigger.Collector != "opcua" || len(flow.Actions) != 1 || len(flow.Connections) != 0 {
		return false
	}
	a := flow.Actions[0]
	return a.Kind == "device-write" && a.Operation == "publish" && len(a.Topic) == 0 &&
		a.Payload.Kind == "field" && a.Payload.Step == "trigger" && a.Payload.Path == ""
}

// On reconnect a fresh window may contain only the last value of an already
// stored aggregate. Keep the original sample and its MQTT report consistent.
func replayedWindow(call streamexec.ProgramCall, write unsmeta.ProgramWrite) bool {
	var point struct {
		Reason, RecordID string
		SampleTime       int64
	}
	return json.Unmarshal(call.Input, &point) == nil && point.Reason == "window" &&
		point.RecordID == write.Value.RecordID && point.SampleTime == write.Value.Time
}

func (s *Service) executeCollectorBatch(ctx context.Context, executor pureBatchExecutor, batch []streamexec.ProgramRequest, partitioned, deferred bool) ([]streamexec.ProgramResult, error) {
	if partitioned && s.collectorExecution != nil {
		select {
		case s.collectorExecution <- struct{}{}:
			defer func() { <-s.collectorExecution }()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return executeCollectorPureBatch(ctx, executor, batch, deferred)
}

func collectorRequestWorkerScope(ctx context.Context, scope string, partitioned bool, lane int) string {
	if partitioned {
		if partitionLane, ok := ctx.Value(partitionedCollectorLaneKey{}).(int); ok && partitionLane >= 0 {
			return scope + "partition:" + strconv.Itoa(partitionLane)
		}
	}
	return scope + strconv.Itoa(lane+1)
}

func executeCollectorPureBatch(ctx context.Context, executor pureBatchExecutor, batch []streamexec.ProgramRequest, deferred bool) ([]streamexec.ProgramResult, error) {
	results, err := executor.ExecutePureProgramBatch(ctx, batch)
	if err == nil && len(results) != len(batch) {
		return nil, streamexec.ErrOutput
	}
	if err == nil || !deferred || len(batch) <= 1 || !errors.Is(err, streamexec.ErrInput) {
		return results, err
	}
	middle := len(batch) / 2
	first, err := executeCollectorPureBatch(ctx, executor, batch[:middle], deferred)
	if err != nil {
		return nil, err
	}
	second, err := executeCollectorPureBatch(ctx, executor, batch[middle:], deferred)
	if err != nil {
		return nil, err
	}
	return append(first, second...), nil
}

func collectorMemberContext(def StreamDefinition, ref ExecutionRef, raw RawInput, input json.RawMessage) (json.RawMessage, error) {
	sourceID := strconv.FormatInt(ref.SourceID, 10)
	fields := map[string]any{
		"sourceId": sourceID, "streamId": strconv.FormatInt(ref.StreamID, 10), "versionId": strconv.FormatInt(ref.VersionID, 10),
		"runId":       repo.ProgramRunIdentity(raw.MessageID, ref.StreamID, ref.VersionID, ref.EntryID),
		"resourceRef": raw.Input.ResourceRef, "topicId": strconv.FormatInt(raw.TopicID, 10), "collectionId": raw.CollectionID,
		"receivedAt": raw.Input.ReceivedAt, "dryRun": false,
	}
	if raw.Input.Message != nil {
		fields["message"] = raw.Input.Message
	}
	return def.pointContext(sourceID, input, fields), nil
}

func collectorMemberOutputs(ctx context.Context, executor programV2Executor, req streamexec.ProgramRequest, folder *opcuaRecordProgram,
	def StreamDefinition, ref ExecutionRef, raw RawInput, input json.RawMessage, precomputed *streamexec.ProgramResult, allowedTopics map[string]streamexec.ProgramTopic) ([]streamexec.ProgramOutput, error) {
	if output, native := folder.output(input); native {
		if output != nil {
			return []streamexec.ProgramOutput{*output}, nil
		}
		return nil, nil
	}
	result := precomputed
	if result == nil {
		meta, err := collectorMemberContext(def, ref, raw, input)
		if err != nil {
			return nil, err
		}
		req.Input, req.Context = input, meta
		if ref.DetachedPointMQTT {
			// Atypical values still use the sandbox's exact JS semantics.
			// A pure batch captures publish calls without host side effects.
			batch, ok := executor.(pureBatchExecutor)
			if !ok {
				return nil, ErrBatchUnsupported
			}
			results, err := batch.ExecutePureProgramBatch(ctx, []streamexec.ProgramRequest{req})
			if err != nil {
				return nil, err
			}
			if len(results) != 1 {
				return nil, streamexec.ErrOutput
			}
			result = &results[0]
		} else {
			executed, err := executor.ExecuteProgram(ctx, req, nil)
			if err != nil {
				return nil, err
			}
			result = &executed
		}
	}
	if result.Checkpoint != nil {
		return nil, repo.ErrInvalidArgument
	}
	if err := validateProgramV2OutputsWithAllowed(*req.ExpectedManifest, *result, allowedTopics); err != nil {
		return nil, err
	}
	return result.Outputs, nil
}

func collectorCommit(bindings map[string]repo.ProgramUNSBinding, raw RawInput, ref ExecutionRef, version repo.StreamVersion, owner string, outputs []streamexec.ProgramOutput) (unsmeta.SourceSampleCommit, error) {
	var commit unsmeta.SourceSampleCommit
	writes, err := boundProgramMetadataWrites(bindings, outputs)
	if err != nil {
		return commit, err
	}
	for _, write := range writes {
		// A frozen Sample-only template writes into an existing Record. The
		// commit path validates the Sample against the stored schema and the
		// parent Record; it only needs an empty mode for that shape.
		sampleOnly := write.Value.Record == nil && write.Mode == ""
		if write.CloudTarget != nil || write.TopicID != "" || write.Value.Sample == nil || write.ExpectedRevision != nil || !sampleOnly && write.Mode != "upsert" {
			return commit, fmt.Errorf("%w: collectorBatch.write", ErrBatchUnsupported)
		}
	}
	run := repo.StreamRun{ID: repo.ProgramRunIdentity(raw.MessageID, ref.StreamID, ref.VersionID, ref.EntryID), Model: "program", Summary: "{}",
		SourceID: ref.SourceID, StreamID: ref.StreamID, VersionID: ref.VersionID, EntryID: ref.EntryID, MessageID: raw.MessageID,
		InputReceivedAt: raw.Input.ReceivedAt, InputResourceRef: raw.Input.ResourceRef, RolloutBindingIdentity: ref.RolloutBindingIdentity}
	commit.Claim = repo.ProgramSourceSampleClaim{Run: run, OwnerID: owner, Version: version}
	commit.Batch = unsmeta.ProgramCommit{RunID: run.ID, StreamID: ref.StreamID, VersionID: ref.VersionID, EntryID: ref.EntryID,
		RolloutInput: run.RolloutInput(), ReceivedAt: raw.Input.ReceivedAt, Writes: writes, Lineage: append(slices.Clone(raw.Lineage), ref.StreamID)}
	return commit, nil
}

// collectorBatchConsistent rejects windows the single transaction cannot group:
// mixed record/sample writes across members and frames above the Sample budget.
// The caller replays such a window through the per-input path.
func collectorBatchConsistent(commits []unsmeta.SourceSampleCommit) bool {
	withRecords, writes := 0, 0
	for _, commit := range commits {
		for _, write := range commit.Batch.Writes {
			if write.Value.Record != nil {
				withRecords++
			}
			writes++
		}
	}
	if writes > repo.MaxProgramSourceSampleBatch {
		return false
	}
	return withRecords == 0 || withRecords == writes
}
