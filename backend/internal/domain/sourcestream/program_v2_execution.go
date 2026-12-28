package sourcestream

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"backend/internal/contextx"
	"backend/internal/domain/collectionalarm"
	"backend/internal/domain/dataingest"
	"backend/internal/repo"
	"backend/internal/streamexec"
	"backend/internal/unsref"
	"gorm.io/gorm"
)

// Admission precedes user code. A missing result after admission is ambiguous:
// replay may resume persisted Topic outputs, but must never repeat device I/O.
func (s *Service) prepareProgramV2Task(ctx context.Context, messageID string, ref ExecutionRef, input any, receivedAt int64, resourceRef string, topicID int64, activeOnly bool, lineage []int64, metadataRefs ...string) (repo.StreamTask, bool, error) {
	return s.prepareProgramV2TaskVersion(ctx, messageID, ref, input, receivedAt, resourceRef, topicID, activeOnly, lineage, nil, nil, false, metadataRefs...)
}

// A RAW entry may reuse its immutable matching version within this invocation.
// Admission/freezing still lock and validate current Source/Stream state; every
// actual SDK call still reads its own live execution snapshot.
func (s *Service) prepareProgramV2TaskVersion(ctx context.Context, messageID string, ref ExecutionRef, input any, receivedAt int64, resourceRef string, topicID int64, activeOnly bool, lineage []int64, matchedVersion *repo.StreamVersion, message *SourceMessage, completeEmpty bool, metadataRefs ...string) (repo.StreamTask, bool, error) {
	ctx, ownerID, release, err := s.acquireProgramExecution(ctx)
	if err != nil {
		return repo.StreamTask{}, false, err
	}
	defer release()
	metadataTopicID, collectionID := "", ""
	if len(metadataRefs) > 2 {
		return repo.StreamTask{}, false, repo.ErrInvalidArgument
	}
	if len(metadataRefs) > 0 {
		metadataTopicID = metadataRefs[0]
	}
	if len(metadataRefs) > 1 {
		collectionID = metadataRefs[1]
	}
	if metadataTopicID != "" && (!unsref.ValidMetadataID(metadataTopicID) || topicID != 0) || collectionID != "" && !unsref.ValidMetadataID(collectionID) {
		return repo.StreamTask{}, false, repo.ErrInvalidArgument
	}
	r := repo.NewSourceStreamRepo(ctx)
	var version repo.StreamVersion
	if matchedVersion == nil {
		version, err = r.Version(ctx, ref.StreamID, ref.VersionID)
	} else {
		version = *matchedVersion
		if version.StreamID != ref.StreamID || version.ID != ref.VersionID {
			return repo.StreamTask{}, false, repo.ErrInvalidArgument
		}
	}
	if err != nil {
		return repo.StreamTask{}, false, err
	}
	ctx, err = s.withRequestAuthority(ctx, version, ref.EntryID, true)
	if err != nil {
		return repo.StreamTask{}, false, err
	}
	manifest, err := version.ProgramV2Manifest()
	if err != nil {
		return repo.StreamTask{}, false, err
	}
	var def StreamDefinition
	if decodeStoredProgram([]byte(version.Document), &def) != nil {
		return repo.StreamTask{}, false, repo.ErrInvalidArgument
	}
	raw, err := json.Marshal(input)
	if err != nil || len(raw) > streamexec.MaxJSONBytes || messageID == "" || len(messageID) > 128 || receivedAt <= 0 {
		return repo.StreamTask{}, false, repo.ErrInvalidArgument
	}
	hashInput := []any{ref.StreamID, ref.VersionID, ref.EntryID, ref.SourceID, resourceRef, topicID, json.RawMessage(raw)}
	if message != nil {
		hashInput = append(hashInput, message)
	}
	if metadataTopicID != "" || collectionID != "" {
		hashInput = append(hashInput, metadataTopicID, collectionID)
	}
	if ref.RolloutBindingIdentity != "" {
		hashInput = append(hashInput, ref.RolloutBindingIdentity)
	}
	hashBytes, _ := json.Marshal(hashInput)
	hash := sha256.Sum256(hashBytes)
	requestHash := hex.EncodeToString(hash[:])
	runID := repo.ProgramRunIdentity(messageID, ref.StreamID, ref.VersionID, ref.EntryID)
	summaryFields := map[string]any{"requestHash": requestHash, "phase": "admitted", "usesNATS": !activeOnly, "operationRepeated": false, "input": dataSummary(raw)}
	if expiry := repo.StreamRawExpiry(messageID); !activeOnly && expiry > 0 {
		summaryFields["replayExpiresAt"] = expiry
	}
	for _, entry := range manifest.Entries {
		if entry.ID == ref.EntryID && entry.Request != nil {
			if subject, ok := contextx.SubjectFrom(ctx); ok {
				summaryFields["requestIdentity"] = appRequestIdentity{EntryKind: requestCallerEntry(ctx), AppID: subject.APIKeyAppID, KeyID: subject.APIKeyID, KeyType: subject.KeyType, UserID: subject.UserID, AuthType: subject.AuthType, GrantID: subject.MCPGrantID, Scopes: append([]string(nil), subject.MCPScopes...)}
			}
		}
	}
	summary, _ := json.Marshal(summaryFields)
	admittedSummary := string(summary)
	run := repo.StreamRun{ID: runID, SourceID: ref.SourceID, StreamID: ref.StreamID, VersionID: ref.VersionID, EntryID: ref.EntryID,
		Model: "program", Status: "processing", MessageID: messageID, Summary: string(summary), CreatedAt: time.Now().UnixMilli(), InputReceivedAt: receivedAt, InputResourceRef: resourceRef,
		RolloutBindingIdentity: ref.RolloutBindingIdentity}
	created, err := r.AdmitOwnedProgramV2Run(ctx, run, activeOnly, ownerID, lineage)
	if err != nil {
		if errors.Is(err, repo.ErrStreamDependencyDeleted) {
			if existing, readErr := r.Run(ctx, run.ID); readErr == nil && (existing.Status == "processing" || existing.Status == "partial-failure") {
				return repo.StreamTask{}, false, s.failProgramV2Run(ctx, existing, err)
			}
			return repo.StreamTask{}, false, errors.Join(err, r.FailProgramV2DependencyDeleted(ctx, ref.StreamID, ref.VersionID, "", "", "", 0))
		}
		return repo.StreamTask{}, false, err
	}
	if !created {
		task, taskErr := r.Task(ctx, runID)
		if taskErr == nil {
			return task, true, nil
		}
		if !errors.Is(taskErr, gorm.ErrRecordNotFound) {
			return task, true, taskErr
		}
		stored, runErr := r.Run(ctx, runID)
		if runErr != nil {
			return repo.StreamTask{}, true, runErr
		}
		if stored.Status == "failed" {
			// The admitted execution already ended without recoverable outputs.
			// Do not rerun it, but do not misreport a known failure as unknown.
			return repo.StreamTask{}, true, recordedDiagnostics(ErrExecutionFailed, stored.Summary)
		}
		return repo.StreamTask{}, true, recordedDiagnostics(ErrUnknownResult, stored.Summary)
	}
	executor, ok := s.executor.(interface {
		ExecuteProgram(context.Context, streamexec.ProgramRequest, streamexec.ProgramHost) (streamexec.ProgramResult, error)
	})
	if !ok {
		return repo.StreamTask{}, false, s.failProgramV2Run(ctx, run, ErrUnavailable)
	}
	snapshots, err := version.Sources()
	if err != nil {
		return repo.StreamTask{}, false, s.failProgramV2Run(ctx, run, err)
	}
	ctx, guard := WithProgramSecretGuard(ctx)
	guard.observeData(raw)
	ctx, checkpoint := withProgramCheckpoint(ctx, nil)
	host, err := s.programV2Host(ctx, manifest, snapshots, runID, ref.EntryID, s.programReader, false, nil, nil, run)
	if err != nil {
		return repo.StreamTask{}, false, s.failProgramV2Run(ctx, run, err)
	}
	inputTopicID := strconv.FormatInt(topicID, 10)
	if metadataTopicID != "" {
		inputTopicID = metadataTopicID
	}
	metadataFields := map[string]any{"sourceId": strconv.FormatInt(ref.SourceID, 10), "streamId": strconv.FormatInt(ref.StreamID, 10), "versionId": strconv.FormatInt(ref.VersionID, 10),
		"runId": runID, "resourceRef": resourceRef, "topicId": inputTopicID, "collectionId": collectionID, "receivedAt": receivedAt, "dryRun": false}
	if message != nil {
		metadataFields["message"] = message
	}
	metadata := def.pointContext(strconv.FormatInt(ref.SourceID, 10), raw, metadataFields)
	observed := &programHostDiagnostics{}
	workerScope := ""
	for _, entry := range manifest.Entries {
		if entry.ID == ref.EntryID && (entry.Kind == "source-event" || entry.Kind == "interval" || entry.Kind == "uns-event") {
			workerScope = ownerID + ":" + strconv.FormatInt(ref.StreamID, 10) + ":" + strconv.FormatInt(ref.VersionID, 10) + ":" + ref.EntryID
		}
	}
	// The effect journal can outlive the worker. An unconfirmed external write
	// ends this run even if user code catches its rejected promise.
	workerCtx, stopWorker := context.WithCancelCause(ctx)
	defer stopWorker(nil)
	observedHost := observed.wrap(host)
	guardedHost := func(callCtx context.Context, call streamexec.ProgramCall) (json.RawMessage, error) {
		if cause := context.Cause(workerCtx); cause != nil {
			return nil, cause
		}
		data, callErr := observedHost(callCtx, call)
		if errors.Is(callErr, ErrUnknownResult) {
			stopWorker(callErr)
		}
		return data, callErr
	}
	result, err := executor.ExecuteProgram(workerCtx, streamexec.ProgramRequest{CaptureLogs: true, SourceAliases: def.sourceAliases(), Code: def.Script.Code, TimeoutMs: def.Script.TimeoutMs,
		Input: raw, Context: metadata, EntryID: ref.EntryID, ExpectedManifest: &manifest, WorkerScope: workerScope}, guardedHost)
	if cause := context.Cause(workerCtx); errors.Is(cause, ErrUnknownResult) {
		err = cause
	}
	if observed.dependencyWasDeleted() {
		err = errors.Join(err, repo.ErrStreamDependencyDeleted)
	}
	err = observed.failure(err)
	redactExecution(ctx, nil, result.Logs, err)
	if len(result.Logs) > 0 {
		addRunLogs(summaryFields, result.Logs)
		encoded, _ := json.Marshal(summaryFields)
		run.Summary = string(encoded)
	}
	if err != nil {
		return repo.StreamTask{}, false, s.failProgramV2Run(ctx, run, err)
	}
	// A caught host failure can still explain a later validation error.
	fail := func(cause error) error {
		failure := observed.failure(cause)
		redactExecution(ctx, nil, nil, failure)
		return s.failProgramV2Run(ctx, run, failure)
	}
	result.Checkpoint = checkpoint.result()
	if err := checkRequestExecution(ctx); err != nil {
		return repo.StreamTask{}, false, fail(err)
	}
	guard.RedactResult(&result)
	if err = manifest.ValidateRequestEffects(ref.EntryID, result); err != nil {
		return repo.StreamTask{}, false, fail(err)
	}
	if err = validateProgramV2Outputs(manifest, result); err != nil {
		return repo.StreamTask{}, false, fail(errors.Join(streamexec.ErrOutput, err))
	}
	output, err := json.Marshal(result)
	if err != nil || len(output) > streamexec.MaxProgramDataBytes {
		return repo.StreamTask{}, false, fail(errors.Join(streamexec.ErrOutput, repo.ErrInvalidArgument))
	}
	task := repo.StreamTask{ID: runID, SourceID: ref.SourceID, StreamID: ref.StreamID, VersionID: ref.VersionID, EntryID: ref.EntryID,
		SourceRevision: ref.SourceRevision, Model: "program", Output: string(output), ReceivedAt: receivedAt}
	// A program with only host effects has no UNS output, checkpoint, or
	// record check to commit after the frozen Task is persisted. Complete its
	// Task and Run in the same transaction instead of a second commit pass.
	var completionSummary string
	inlineComplete := completeEmpty && len(result.Outputs) == 0 && result.Checkpoint == nil
	if inlineComplete {
		var merged map[string]any
		if json.Unmarshal([]byte(admittedSummary), &merged) != nil {
			return repo.StreamTask{}, false, fail(repo.ErrInvalidArgument)
		}
		merged["phase"], merged["targets"], merged["usesNATS"], merged["operationRepeated"] = "uns-commit", []any{}, true, false
		addRunLogs(merged, result.Logs)
		recordCommitError(merged, nil)
		encoded, marshalErr := json.Marshal(merged)
		if marshalErr != nil {
			return repo.StreamTask{}, false, fail(repo.ErrInvalidArgument)
		}
		completionSummary = string(encoded)
	}
	if inlineComplete {
		task, err = r.PutCompletedProgramV2Task(ctx, task, run, completionSummary, result.DurationMs)
	} else {
		task, err = r.PutProgramV2Task(ctx, task, run)
	}
	if err != nil {
		if errors.Is(err, repo.ErrStreamDependencyDeleted) {
			return repo.StreamTask{}, false, s.failProgramV2Run(ctx, run, err)
		}
		// A failed commit response is not proof the transaction rolled back.
		// Resolve under the admission lock without evaluating user code again.
		finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		stored, recovered, finishErr := r.ResolveProgramV2PreparationFailure(finishCtx, run)
		if finishErr != nil {
			return task, false, errors.Join(err, finishErr)
		}
		if recovered {
			return stored, false, nil
		}
		return task, false, recordedProgramFailure{cause: err, unknown: true}
	}
	s.observeStreamAlarm(collectionalarm.KindStreamExecution, run, false, "")
	return task, false, err
}

func (s *Service) failProgramV2Run(ctx context.Context, run repo.StreamRun, cause error) error {
	// Finalization must survive the script cancellation, but remains bounded.
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	r := repo.NewSourceStreamRepo(finishCtx)
	status := "failed"
	ownerLost := errors.Is(context.Cause(ctx), errProgramExecutionOwnerLost)
	if epoch, ok := ctx.Value(programExecutionEpochKey{}).(*programExecutionEpoch); ok && epoch.owner.Ping(finishCtx) != nil {
		ownerLost = true
	}
	var effects int64
	effectStates := []string{"dispatching", "unknown"}
	if isStreamRequestContext(ctx) || ctx.Value(streamRequestAuthorityKey{}) != nil {
		// A completed external write cannot be rolled back when the request's
		// remaining execution or output fails. Cloud requests expose uncertainty
		// for the overall result, while retaining the exact effect receipt.
		effectStates = append(effectStates, "completed")
	}
	if err := repo.GetUnsConn(finishCtx).Model(&repo.StreamProgramEffect{}).
		Where("run_id=? AND entry_id=? AND status IN ?", run.ID, run.EntryID, effectStates).Count(&effects).Error; err != nil {
		return errors.Join(cause, err)
	}
	if ownerLost || effects > 0 || errors.Is(cause, ErrUnknownResult) {
		status = "unknown"
	}
	var summary map[string]any
	_ = json.Unmarshal([]byte(run.Summary), &summary)
	summary["phase"], summary["operationRepeated"] = "execution", false
	recordExecutionFailure(summary, cause)
	encoded, _ := json.Marshal(summary)
	cause = recordedDiagnostics(cause, string(encoded))
	var elapsed int64
	if run.CreatedAt > 0 {
		elapsed = max(0, time.Now().UnixMilli()-run.CreatedAt)
	}
	if errors.Is(cause, repo.ErrStreamDependencyDeleted) {
		if err := r.FailProgramV2DependencyDeleted(finishCtx, run.StreamID, run.VersionID, run.ID, status, string(encoded), elapsed); err != nil {
			return errors.Join(cause, err)
		}
		if status == "unknown" {
			return recordedProgramFailure{cause: cause, unknown: true}
		}
		return recordedProgramFailure{cause: cause}
	}
	if err := r.FinishRun(finishCtx, run.ID, status, string(encoded), elapsed); err != nil {
		if errors.Is(err, repo.ErrConflict) {
			stored, readErr := r.Run(finishCtx, run.ID)
			if readErr == nil && stored.StreamID == run.StreamID && stored.VersionID == run.VersionID && stored.EntryID == run.EntryID && stored.SourceID == run.SourceID && stored.Model == run.Model &&
				(stored.Status == "unknown" || stored.Status == "failed") {
				// Retirement/disable can finalize first. Preserve its durable
				// reason and report that result, not a misleading conflict.
				return recordedProgramFailure{cause: cause, unknown: stored.Status == "unknown"}
			}
			return errors.Join(cause, err, readErr)
		}
		return errors.Join(cause, err)
	}
	if status == "unknown" {
		return recordedProgramFailure{cause: cause, unknown: true}
	}
	if !errors.Is(cause, context.Canceled) {
		s.observeStreamAlarm(collectionalarm.KindStreamExecution, run, true, executionFailureCode(cause))
	}
	return recordedProgramFailure{cause: cause}
}

// Preserve the original cause for callers while marking only a durably
// recorded failure terminal. A failed finalization remains retryable.
type recordedProgramFailure struct {
	cause   error
	unknown bool
}

func (e recordedProgramFailure) Error() string {
	if e.unknown {
		return ErrUnknownResult.Error()
	}
	return ErrExecutionFailed.Error()
}
func (e recordedProgramFailure) Unwrap() error { return e.cause }
func (e recordedProgramFailure) Is(target error) bool {
	if e.unknown {
		return target == ErrUnknownResult
	}
	return target == ErrExecutionFailed
}

func validateProgramV2Outputs(manifest streamexec.ProgramManifest, result streamexec.ProgramResult) error {
	allowed := make(map[string]streamexec.ProgramTopic, len(manifest.Topics))
	for _, topic := range manifest.Topics {
		allowed[topic.Key()] = topic
	}
	return validateProgramV2OutputsWithAllowed(manifest, result, allowed)
}

func validateProgramV2OutputsWithAllowed(manifest streamexec.ProgramManifest, result streamexec.ProgramResult, allowed map[string]streamexec.ProgramTopic) error {
	if len(result.Outputs) > 1000 {
		return repo.ErrInvalidArgument
	}
	canonical, legacy := false, false
	for _, output := range result.Outputs {
		declared, ok := allowed[programOutputKey(output)]
		if !output.UNSReference().ValidIdentity() || !ok || !declared.Writable() || declared.Canonical() != output.UNSReference().Canonical() || declared.TopicID != output.TopicID || declared.CollectionID != output.CollectionID || declared.Location != output.Location || len(output.Data) == 0 || !json.Valid(output.Data) {
			return repo.ErrInvalidArgument
		}
		canonical = canonical || declared.Canonical()
		legacy = legacy || !declared.Canonical()
	}
	if canonical && legacy {
		return repo.ErrInvalidArgument
	}
	return nil
}

func (s *Service) processProgramV2Raw(ctx context.Context, raw RawInput, ref ExecutionRef, sink StreamSink, version repo.StreamVersion) error {
	if version.StreamID != ref.StreamID || version.ID != ref.VersionID {
		return repo.ErrInvalidArgument
	}
	var manifest streamexec.ProgramManifest
	if plan := rawSourcePlan(ctx, version); plan != nil {
		manifest = plan.manifest
	} else {
		var err error
		manifest, err = version.ProgramV2Manifest()
		if err != nil {
			return err
		}
	}
	matched := false
	for _, entry := range manifest.Entries {
		if entry.ID != ref.EntryID {
			continue
		}
		switch entry.Kind {
		case "source-event":
			plan := ExecutionPlan{ExecutionRef: ref, Entry: &entry}
			matched = (raw.Trigger == SourceTrigger || raw.Trigger == "") && plan.MatchesSourceInput(raw.SourceID, raw.Input.ResourceRef)
		case "interval":
			matched = raw.Trigger == IntervalTrigger && raw.SourceID == 0 && raw.Input.ResourceRef == "interval"
		case "uns-event":
			inputTopicID := strconv.FormatInt(raw.TopicID, 10)
			if raw.MetadataTopicID != "" {
				inputTopicID = raw.MetadataTopicID
			}
			for _, topic := range entry.TopicIDs {
				metadata := raw.MetadataTopicID != "" || raw.CollectionID != ""
				matched = matched || (raw.Trigger == UNSTrigger && raw.SourceID == 0 && manifest.MatchesTopicReference(topic, inputTopicID, metadata))
			}
		}
	}
	if !matched {
		return repo.ErrInvalidArgument
	}
	for _, id := range raw.Lineage {
		if id == ref.StreamID {
			return nil
		}
	}
	if handled, err := s.processPureSourceEvent(ctx, raw, ref, version); handled {
		if errors.Is(err, repo.ErrProgramSourceCommitted) {
			return nil
		}
		return err
	}
	if samples, _ := ctx.Value(rawSourceSampleKey{}).(*rawSourceSamples); samples != nil && samples.probeOnly {
		return errRawSampleProbe
	}
	task, _, err := s.prepareProgramV2TaskVersion(ctx, raw.MessageID, ref, raw.Input.Data, raw.Input.ReceivedAt, raw.Input.ResourceRef, raw.TopicID, false, raw.Lineage, &version, raw.Input.Message, true, raw.MetadataTopicID, raw.CollectionID)
	if errors.Is(err, repo.ErrProgramSourceCommitted) {
		return nil
	}
	if err != nil {
		return err
	}
	if task.Status == "succeeded" {
		return nil
	}
	_, err = s.commitProgramV2Task(ctx, task, raw.Lineage, sink, true)
	return err
}

// Output ordinal is part of the durable receipt, preserving repeated writes to
// the same Topic and allowing recovery without re-evaluating the script.
func (s *Service) commitProgramV2Task(ctx context.Context, task repo.StreamTask, lineage []int64, sink StreamSink, usesNATS bool) (streamexec.ProgramResult, error) {
	var result streamexec.ProgramResult
	if task.Model != "program" || json.Unmarshal([]byte(task.Output), &result) != nil {
		return result, repo.ErrInvalidArgument
	}
	var snapshot repo.ProgramCommitSnapshot
	var version repo.StreamVersion
	var err error
	if task.Status == "succeeded" {
		version, err = repo.NewSourceStreamRepo(ctx).Version(ctx, task.StreamID, task.VersionID)
	} else {
		snapshot, err = repo.NewSourceStreamRepo(ctx).ProgramCommitSnapshot(ctx, task.ID, task.StreamID, task.VersionID)
		version = snapshot.Version
	}
	if err != nil {
		return result, err
	}
	ctx, err = s.withRequestAuthority(ctx, version, task.EntryID, task.Status != "succeeded")
	if err != nil {
		return result, err
	}
	if task.Status == "succeeded" {
		return result, nil
	}
	storedLineage, owned, err := snapshot.RunLineage()
	if err != nil {
		return result, err
	}
	if owned {
		lineage = storedLineage
	}
	manifest, err := version.ProgramV2Manifest()
	if err != nil {
		return result, err
	}
	if err := manifest.ValidateRequestEffects(task.EntryID, result); err != nil {
		return result, err
	}
	if err := validateProgramV2Outputs(manifest, result); err != nil {
		return result, err
	}
	bindings, err := version.ProgramV2Bindings()
	if err != nil {
		return result, err
	}
	canonical := len(result.Outputs) > 0 && result.Outputs[0].UNSReference().Canonical()
	if canonical || result.Checkpoint != nil && len(result.Outputs) == 0 && len(bindings) > 0 {
		return s.commitProgramV2MetadataTask(ctx, task, result, lineage, usesNATS, manifest, bindings, snapshot.Run)
	}
	if sink == nil && len(result.Outputs) > 0 {
		return result, ErrUnavailable
	}
	if result.Checkpoint != nil {
		return s.commitProgramV2CheckpointTask(ctx, task, result, lineage, sink, usesNATS)
	}
	var failures []error
	targets := []map[string]any{}
	blockedTopics := map[string]bool{}
	for ordinal, output := range result.Outputs {
		if blockedTopics[output.TopicID] {
			targets = append(targets, map[string]any{"topicId": output.TopicID, "ordinal": ordinal, "status": "pending"})
			continue
		}
		id, err := strconv.ParseInt(output.TopicID, 10, 64)
		if err != nil || id <= 0 || strconv.FormatInt(id, 10) != output.TopicID {
			return result, repo.ErrInvalidArgument
		}
		node, err := repo.NewUnsRepo(ctx).GetUnsNode(ctx, id, false)
		if err == nil && node.Type != 2 {
			err = repo.ErrInvalidArgument
		}
		var data any
		if err == nil {
			err = json.Unmarshal(output.Data, &data)
		}
		if err == nil {
			err = checkRequestExecution(ctx)
		}
		if err == nil {
			event := dataingest.StreamEvent{MessageID: repo.ProgramOutputIdentity(task.ID, ordinal, id), SourceID: task.SourceID, StreamID: task.StreamID,
				VersionID: task.VersionID, TopicID: id, Data: data, ReceivedAt: time.UnixMilli(task.ReceivedAt), Lineage: append(append([]int64{}, lineage...), task.StreamID)}
			_, err = sink.CommitStreamEvent(ctx, node, event)
		}
		status := "succeeded"
		if err != nil {
			status = "failed"
			failures = append(failures, err)
		}
		targets = append(targets, map[string]any{"topicId": output.TopicID, "ordinal": ordinal, "status": status})
		// Preserve per-Topic order while letting other Topics finish independently.
		blockedTopics[output.TopicID] = err != nil
	}
	r := repo.NewSourceStreamRepo(ctx)
	run, err := r.Run(ctx, task.ID)
	if err != nil {
		return result, errors.Join(errors.Join(failures...), err)
	}
	var summary map[string]any
	if json.Unmarshal([]byte(run.Summary), &summary) != nil {
		return result, repo.ErrInvalidArgument
	}
	summary["phase"], summary["targets"], summary["usesNATS"], summary["operationRepeated"] = "uns-commit", targets, usesNATS, false
	addRunLogs(summary, result.Logs)
	recordCommitError(summary, errors.Join(failures...))
	encoded, _ := json.Marshal(summary)
	status := "succeeded"
	if len(failures) > 0 {
		status = "partial-failure"
	}
	if err := r.FinishProgramV2Task(ctx, task.ID, status, string(encoded), result.DurationMs); err != nil {
		failures = append(failures, err)
	}
	return result, errors.Join(failures...)
}
