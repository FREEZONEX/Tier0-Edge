package sourcestream

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"sync/atomic"
	"time"

	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
	"backend/internal/streamexec"
	"gorm.io/gorm"
)

func programSourceFingerprint(raw RawInput, ref ExecutionRef) (json.RawMessage, string, error) {
	input, err := json.Marshal(raw.Input.Data)
	if err != nil || len(input) > streamexec.MaxJSONBytes || raw.MessageID == "" || len(raw.MessageID) > 128 || raw.Input.ReceivedAt <= 0 {
		return nil, "", repo.ErrInvalidArgument
	}
	// Match durable admission's request identity so speculative pure execution
	// and a host-call fallback cannot accept different inputs under one Run ID.
	values := []any{ref.StreamID, ref.VersionID, ref.EntryID, ref.SourceID, raw.Input.ResourceRef, raw.TopicID, json.RawMessage(input)}
	if raw.Input.Message != nil {
		values = append(values, raw.Input.Message)
	}
	if raw.MetadataTopicID != "" || raw.CollectionID != "" {
		values = append(values, raw.MetadataTopicID, raw.CollectionID)
	}
	if ref.RolloutBindingIdentity != "" {
		values = append(values, ref.RolloutBindingIdentity)
	}
	encoded, err := json.Marshal(values)
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(encoded)
	return input, hex.EncodeToString(sum[:]), nil
}

// Like Cloud SOURCE processing: pure code has no pre-execution Run/Task write.
// Host capabilities are never invoked by this probe. Checkpoint reads/writes
// are buffered and join the same transaction as business rows and the receipt.
// A host call delegates to the existing durable intent/effect/frozen path.
// pureSourceProgramRequest builds the execution request for one pure Sample
// input so a probe can hand it to the executor in a batch.
func pureSourceProgramRequest(raw RawInput, ref ExecutionRef, definition StreamDefinition, manifest streamexec.ProgramManifest, runID, workerScope string, input json.RawMessage) streamexec.ProgramRequest {
	inputTopicID := strconv.FormatInt(raw.TopicID, 10)
	if raw.MetadataTopicID != "" {
		inputTopicID = raw.MetadataTopicID
	}
	fields := map[string]any{"sourceId": strconv.FormatInt(ref.SourceID, 10), "streamId": strconv.FormatInt(ref.StreamID, 10),
		"versionId": strconv.FormatInt(ref.VersionID, 10), "runId": runID, "resourceRef": raw.Input.ResourceRef,
		"topicId": inputTopicID, "collectionId": raw.CollectionID, "receivedAt": raw.Input.ReceivedAt, "dryRun": false}
	if raw.Input.Message != nil {
		fields["message"] = raw.Input.Message
	}
	metadata := definition.pointContext(strconv.FormatInt(ref.SourceID, 10), input, fields)
	return streamexec.ProgramRequest{SourceAliases: definition.sourceAliases(), Code: definition.Script.Code,
		TimeoutMs: definition.Script.TimeoutMs, Input: input, Context: metadata, EntryID: ref.EntryID, ExpectedManifest: &manifest,
		WorkerScope: workerScope}
}

func (s *Service) processPureSourceEvent(ctx context.Context, raw RawInput, ref ExecutionRef, version repo.StreamVersion) (bool, error) {
	if raw.Trigger != "" && raw.Trigger != SourceTrigger {
		return false, nil
	}
	samples, _ := ctx.Value(rawSourceSampleKey{}).(*rawSourceSamples)
	probeOnly := samples != nil && samples.probeOnly
	plan := rawSourcePlan(ctx, version)
	var manifest streamexec.ProgramManifest
	var err error
	if plan != nil {
		manifest = plan.manifest
	} else {
		manifest, err = version.ProgramV2Manifest()
		if err != nil {
			return true, err
		}
	}
	// A source-event program with no UNS topics or with additional Source
	// bindings is a host-call workflow (for example MQTT -> Stream -> MQTT).
	// Probing it on the pure path executes user code once only to reject the
	// first host call; go straight to the durable execution path instead.
	if len(manifest.Topics) == 0 || len(manifest.Sources) > 1 {
		return false, nil
	}
	for _, topic := range manifest.Topics {
		if !topic.Canonical() {
			return false, nil // Historical numeric Topic sinks retain their old path.
		}
		if probeOnly && topic.Location == "cloud" {
			return true, errRawSampleProbe // Cloud writes cannot join the local Sample batch.
		}
	}
	r := repo.NewSourceStreamRepo(ctx)
	runID := repo.ProgramRunIdentity(raw.MessageID, ref.StreamID, ref.VersionID, ref.EntryID)
	var input json.RawMessage
	var fingerprint string
	if prepared, ok := ctx.Value(rawSourcePreparationKey{}).(rawSourcePreparation); ok {
		if prepared.stored.Admitted {
			return false, nil
		}
		input, fingerprint = prepared.input, prepared.fingerprint
	} else {
		if _, err := r.Run(ctx, runID); err == nil {
			return false, nil // Never probe an already admitted invocation.
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return true, err
		}
		input, fingerprint, err = programSourceFingerprint(raw, ref)
		if err != nil {
			return true, err
		}
	}
	executor, ok := s.executor.(interface {
		ExecuteProgram(context.Context, streamexec.ProgramRequest, streamexec.ProgramHost) (streamexec.ProgramResult, error)
	})
	if !ok {
		return true, ErrUnavailable
	}
	ctx, ownerID, release, err := s.acquireProgramExecution(ctx)
	if err != nil {
		return true, err
	}
	defer release()
	ctx, err = s.withRequestAuthority(ctx, version, ref.EntryID, true)
	if err != nil {
		return true, err
	}
	var definition StreamDefinition
	var bindings []repo.ProgramUNSBinding
	if plan != nil {
		definition, bindings = plan.definition, plan.bindings
	} else {
		if err := decodeStoredProgram([]byte(version.Document), &definition); err != nil {
			return true, err
		}
		bindings, err = version.ProgramV2Bindings()
		if err != nil {
			return true, err
		}
	}
	summaryFields := map[string]any{"requestHash": fingerprint, "phase": "source-compute", "usesNATS": true, "operationRepeated": false}
	if expiry := repo.StreamRawExpiry(raw.MessageID); expiry > 0 {
		summaryFields["replayExpiresAt"] = expiry
	}
	summary, _ := json.Marshal(summaryFields)
	run := repo.StreamRun{ID: runID, SourceID: ref.SourceID, StreamID: ref.StreamID, VersionID: ref.VersionID,
		EntryID: ref.EntryID, Model: "program", Status: "processing", MessageID: raw.MessageID,
		Summary: string(summary), CreatedAt: time.Now().UnixMilli(), InputReceivedAt: raw.Input.ReceivedAt, InputResourceRef: raw.Input.ResourceRef,
		RolloutBindingIdentity: ref.RolloutBindingIdentity}
	checkpoint := &programCheckpointBuffer{}
	var hostCalled atomic.Bool
	var checkpointFailure atomic.Pointer[error]
	workerScope := ownerID + ":" + strconv.FormatInt(ref.StreamID, 10) + ":" + strconv.FormatInt(ref.VersionID, 10) + ":" + ref.EntryID
	if probeOnly && samples.probeLane != 0 {
		workerScope += ":sample:" + strconv.Itoa(samples.probeLane)
	}
	var result streamexec.ProgramResult
	var collectorOutput *streamexec.ProgramOutput
	var specialized bool
	if probeOnly && plan != nil && ref.EntryID == "collect" {
		collectorOutput, specialized = plan.recordProgram.output(input)
	} else if probeOnly && plan != nil && plan.tagCreate != "" && ref.EntryID == "trigger" {
		collectorOutput, specialized = tagCreateOutput(plan.tagCreate, runID, input)
	}
	if specialized {
		result.Manifest = manifest
		if collectorOutput != nil {
			result.Outputs = []streamexec.ProgramOutput{*collectorOutput}
		}
	} else {
		request := pureSourceProgramRequest(raw, ref, definition, manifest, runID, workerScope, input)
		request.CaptureLogs = !probeOnly
		batched := false
		if probeOnly && samples.batchCapture != nil {
			result, batched = samples.batchCapture.execute(ctx, request)
		}
		if !batched {
			if probeOnly && samples.batchCapture != nil {
				samples.batchCapture.fallback.Lock()
				defer samples.batchCapture.fallback.Unlock()
			}
			result, err = executor.ExecuteProgram(ctx, request,
				func(callCtx context.Context, call streamexec.ProgramCall) (json.RawMessage, error) {
					if probeOnly {
						hostCalled.Store(true)
						return nil, streamexec.ErrSourceCall
					}
					if call.Kind == "checkpoint.get" || call.Kind == "checkpoint.set" {
						if !streamexec.AllowsProgramCall(manifest, call) {
							return nil, streamexec.ErrSourceDenied
						}
						data, err := checkpoint.callSource(callCtx, call, ref.StreamID, ref.EntryID)
						if err != nil {
							checkpointFailure.CompareAndSwap(nil, &err)
						}
						return data, err
					}
					hostCalled.Store(true)
					return nil, streamexec.ErrSourceCall
				})
		}
	}
	redactExecution(ctx, input, result.Logs, err)
	if len(result.Logs) > 0 {
		addRunLogs(summaryFields, result.Logs)
		encoded, _ := json.Marshal(summaryFields)
		run.Summary = string(encoded)
	}
	if failure := checkpointFailure.Load(); failure != nil {
		return true, *failure
	}
	if hostCalled.Load() {
		return false, nil
	}
	if err != nil {
		// The pure probe never dispatches effects. A lost executor response
		// can be recomputed with the same input and authoritative receipt.
		if errors.Is(err, ErrUnknownResult) {
			return true, ErrUnavailable
		}
		if probeOnly {
			return true, err
		}
		if errors.Is(err, streamexec.ErrExecution) || errors.Is(err, streamexec.ErrTimeout) || errors.Is(err, streamexec.ErrOutput) {
			created, admitErr := r.AdmitOwnedProgramV2Run(ctx, run, false, ownerID, raw.Lineage)
			if admitErr != nil {
				return true, admitErr
			}
			if created {
				return true, s.failProgramV2Run(ctx, run, err)
			}
			return false, nil
		}
		return true, err
	}
	result.Checkpoint = checkpoint.result()
	if err := manifest.ValidateRequestEffects(ref.EntryID, result); err != nil {
		return true, err
	}
	if err := validateProgramV2Outputs(manifest, result); err != nil {
		return true, err
	}
	writes, err := programMetadataWrites(bindings, result.Outputs)
	if err != nil {
		return true, err
	}
	batch := unsmeta.ProgramCommit{RunID: runID, StreamID: ref.StreamID, VersionID: ref.VersionID, EntryID: ref.EntryID, RolloutInput: run.RolloutInput(),
		SourceReplayExpiresAt: repo.StreamRawExpiry(raw.MessageID),
		ReceivedAt:            raw.Input.ReceivedAt, Writes: writes, Lineage: append(append([]int64{}, raw.Lineage...), ref.StreamID)}
	if result.Checkpoint != nil {
		batch.Checkpoint = &repo.ProgramCheckpointCommit{StreamID: ref.StreamID, EntryID: ref.EntryID, RunID: runID,
			ExpectedRevision: result.Checkpoint.Revision, Value: result.Checkpoint.Value}
	}
	guard := func(tx *gorm.DB) error {
		commitCtx := tx.Statement.Context
		if err := checkRequestExecution(commitCtx); err != nil {
			return err
		}
		if err := repo.NewSourceStreamRepo(tx).GuardProgramSourceCommit(commitCtx, run, ownerID, version); err != nil {
			return err
		}
		visible := len(result.Logs) > 0
		for _, write := range writes {
			visible = visible || write.CloudTarget != nil
			if write.CloudTarget == nil {
				policy, e := repo.CollectionStorage(tx, write.CollectionID)
				if e != nil {
					return e
				}
				visible = visible || policy.Mode != "local"
			}
		}
		if visible {
			// 云端输出或脚本日志需要可见的 Run，与写入在同一事务中提交。
			targets := []map[string]any{}
			for ordinal, write := range writes {
				target := map[string]any{"collectionId": write.CollectionID, "ordinal": ordinal, "status": "succeeded"}
				if write.CloudTarget != nil {
					target["location"], target["status"], target["centerCommitted"] = "cloud", "pendingUpload", false
				} else if policy, e := repo.CollectionStorage(tx, write.CollectionID); e == nil && policy.Mode != "local" {
					target["status"], target["centerCommitted"] = "pendingUpload", false
				}
				targets = append(targets, target)
			}
			fields := map[string]any{"requestHash": fingerprint, "phase": "uns-commit", "commitScope": "localAcceptance", "atomicScope": "localAcceptance", "committed": true, "atomicBatch": true, "targets": targets}
			addRunLogs(fields, result.Logs)
			summary, _ := json.Marshal(fields)
			run.Status, run.Summary, run.DurationMs = "succeeded", string(summary), result.DurationMs
			return repo.NewSourceStreamRepo(tx).CreateRun(commitCtx, run)
		}
		return nil
	}
	if len(result.Logs) == 0 && samples != nil && !hasRequestExecutionGuard(ctx) && ctx.Err() == nil {
		claim := repo.ProgramSourceSampleClaim{Run: run, OwnerID: ownerID, Version: version}
		if samples.stage(unsmeta.SourceSampleCommit{Batch: batch, Fingerprint: fingerprint, Guard: guard, Claim: claim}) {
			return true, nil
		}
	}
	if probeOnly {
		return true, errRawSampleProbe
	}
	committed, err := unsmeta.CommitSourceProgram(ctx, batch, fingerprint, guard)
	if errors.Is(err, repo.ErrProgramSourceAdmitted) {
		return false, nil
	}
	if errors.Is(err, repo.ErrStreamDependencyDeleted) || errors.Is(err, repo.ErrNotFound) || errors.Is(err, repo.ErrConflict) {
		dependencyErr := err
		if !errors.Is(dependencyErr, repo.ErrStreamDependencyDeleted) {
			dependencyErr = repo.ValidateProgramV2Bindings(ctx, manifest, bindings)
		}
		if errors.Is(dependencyErr, repo.ErrStreamDependencyDeleted) {
			stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			defer cancel()
			err = errors.Join(dependencyErr, repo.NewSourceStreamRepo(stopCtx).FailProgramV2DependencyDeleted(stopCtx, ref.StreamID, ref.VersionID, "", "", "", 0))
		}
	}
	s.observeSourceProgramCommit(run, batch, committed, err)
	return true, err
}
