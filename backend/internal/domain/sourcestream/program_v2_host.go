package sourcestream

import (
	"backend/internal/kafkaread"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"backend/internal/contextx"
	"backend/internal/domain/audit"
	"backend/internal/domain/collectionalarm"
	domainmqtt "backend/internal/domain/mqtt"
	"backend/internal/infra/loglimit"
	"backend/internal/repo"
	"backend/internal/streamexec"
)

var (
	programSDKCallLog = loglimit.New("source_stream.sdk_call")
)

type programPreviewDefKey struct{}

func withProgramPreviewDefinition(ctx context.Context, def StreamDefinition) context.Context {
	return context.WithValue(ctx, programPreviewDefKey{}, def)
}

// ProgramV2Host is a private domain broker, not an API accepting arbitrary
// manifests. Live authority comes from an admitted run's immutable version;
// interactive previews use declared samples and the caller's existing rights.
func (s *Service) ProgramV2Host(ctx context.Context, manifest streamexec.ProgramManifest, snapshots []repo.StreamSourceSnapshot, runID, entryID string, reader func(context.Context, int64) (json.RawMessage, error), dryRun bool, sourceSamples map[string]map[string]json.RawMessage, topicSamples map[string]json.RawMessage) (streamexec.ProgramHost, error) {
	return s.programV2Host(ctx, manifest, snapshots, runID, entryID, reader, dryRun, sourceSamples, topicSamples, repo.StreamRun{})
}

func (s *Service) programV2Host(ctx context.Context, manifest streamexec.ProgramManifest, snapshots []repo.StreamSourceSnapshot, runID, entryID string, reader func(context.Context, int64) (json.RawMessage, error), dryRun bool, sourceSamples map[string]map[string]json.RawMessage, topicSamples map[string]json.RawMessage, admittedRun repo.StreamRun) (streamexec.ProgramHost, error) {
	fetch, _ := ctx.Value(programFetchPreviewKey{}).(bool)
	if fetch {
		subject, ok := contextx.SubjectFrom(ctx)
		if !dryRun || !ok || !contextx.HasResource(subject, "uns.stream.execute") {
			return nil, ErrForbidden
		}
	}
	if subject, ok := contextx.SubjectFrom(ctx); dryRun && ok {
		if !contextx.HasResource(subject, "uns.stream.manage") || len(manifest.Sources) > 0 && (!contextx.HasResource(subject, "uns.source") || !contextx.HasResource(subject, "uns.read")) {
			return nil, ErrForbidden
		}
	} else if dryRun {
		return nil, ErrForbidden
	}
	raw, err := json.Marshal(manifest)
	if err != nil {
		return nil, repo.ErrInvalidArgument
	}
	manifest, err = (repo.StreamVersion{ProgramManifest: string(raw)}).ProgramV2Manifest()
	if err != nil {
		return nil, err
	}
	bindings := []repo.ProgramUNSBinding{}
	var executionVersion repo.StreamVersion
	var initialSnapshot repo.ProgramExecutionSnapshot
	if dryRun {
		bindings, err = repo.FreezeProgramV2Bindings(ctx, manifest)
	} else {
		snapshot, snapshotErr := repo.NewSourceStreamRepo(ctx).ProgramExecutionSnapshot(ctx, runID)
		if snapshotErr != nil {
			return nil, errInactivePlan
		}
		version := snapshot.Version
		initialSnapshot = snapshot
		bindings, err = version.ProgramV2Bindings()
		executionVersion = version
	}
	if err != nil {
		return nil, err
	}
	// Copy every mutable authority/sample value before exposing the closure.
	var frozen []repo.StreamSourceSnapshot
	if raw, err = json.Marshal(snapshots); err != nil || json.Unmarshal(raw, &frozen) != nil || frozen == nil || len(frozen) != len(manifest.Sources) {
		return nil, repo.ErrInvalidArgument
	}
	byID := map[string]repo.StreamSourceSnapshot{}
	for i, source := range manifest.Sources {
		item := frozen[i]
		if strconv.FormatInt(item.SourceID, 10) != source.ID || item.Alias != source.Key() || item.ConfigRevision <= 0 || !reflect.DeepEqual(item.Resources, source.Resources) {
			return nil, repo.ErrInvalidArgument
		}
		byID[source.Key()] = item
	}
	var copiedSources map[string]map[string]json.RawMessage
	if raw, err = json.Marshal(sourceSamples); err != nil || json.Unmarshal(raw, &copiedSources) != nil {
		return nil, repo.ErrInvalidArgument
	}
	var copiedTopics map[string]json.RawMessage
	if raw, err = json.Marshal(topicSamples); err != nil || json.Unmarshal(raw, &copiedTopics) != nil {
		return nil, repo.ErrInvalidArgument
	}
	checkRun := func(callCtx context.Context, snapshot *repo.ProgramExecutionSnapshot) error {
		if err := checkControlExecution(callCtx); err != nil {
			return err
		}
		if dryRun {
			return nil
		}
		if snapshot == nil {
			current, err := repo.NewSourceStreamRepo(callCtx).ProgramExecutionSnapshot(callCtx, runID)
			if err != nil {
				return errInactivePlan
			}
			snapshot = &current
		}
		run, stream, version := snapshot.Run, snapshot.Stream, snapshot.Version
		if run.Model != "program" || run.Status != "processing" || run.EntryID != entryID {
			return errInactivePlan
		}
		if stream.Model != "program" || stream.Status != "enabled" {
			return errInactivePlan
		}
		if version.ActivatedAt <= 0 {
			return errInactivePlan
		}
		stored, err := version.ProgramV2Manifest()
		refs, refsErr := version.Sources()
		if err != nil || refsErr != nil || !reflect.DeepEqual(stored, manifest) || !reflect.DeepEqual(refs, frozen) {
			return errInactivePlan
		}
		storedBindings, err := version.ProgramV2Bindings()
		if err != nil || !reflect.DeepEqual(storedBindings, bindings) {
			return errInactivePlan
		}
		return repo.ValidateProgramV2Bindings(callCtx, manifest, bindings)
	}
	// Creation already read this complete statement snapshot for the bindings.
	// Host calls below always request a fresh snapshot, never this initial one.
	if err := checkRun(ctx, &initialSnapshot); err != nil {
		return nil, err
	}
	checkpoint, _ := ctx.Value(programCheckpointKey{}).(*programCheckpointBuffer)
	if checkpoint == nil {
		checkpoint = &programCheckpointBuffer{}
	}
	var periodicEntry collectionalarm.Binding
	// The live snapshot only carries execution guards. Keep the timer's
	// provenance from this run's admission without reading it again.
	if !dryRun && s.collectionAlarms != nil && s.collectionAlarms.HasPeriodicRules() && admittedRun.ID == initialSnapshot.Run.ID {
		periodicEntry = scheduledAlarmEntry(admittedRun, manifest)
	}
	passive := executionVersion.EngineerAcquisition()
	if passive {
		for _, entry := range manifest.Entries {
			if entry.ID == entryID && entry.Kind == "request" {
				passive = false
			}
		}
	}
	// A live OPC UA test may poll only the single point of its selected trigger.
	var pointEntry streamexec.ProgramEntry
	if fetch {
		for _, entry := range manifest.Entries {
			if entry.ID == entryID && entry.Kind == "source-event" && len(entry.ResourceRefs) == 1 && strings.HasPrefix(entry.ResourceRefs[0], "opcua:") {
				pointEntry = entry
			}
		}
	}
	var polled atomic.Bool
	return func(callCtx context.Context, call streamexec.ProgramCall) (data json.RawMessage, callErr error) {
		// Automatic acquisition may read registers or UA attributes. Effects
		// and request/reply protocols require an explicitly invoked request.
		if passive && strings.HasPrefix(call.Kind, "source.") && call.Kind != "source.read" {
			return nil, ErrForbidden
		}
		started := time.Now()
		defer func() {
			guard, _ := ctx.Value(programSecretGuardKey{}).(*ProgramSecretGuard)
			guard.observeData(call.Options)
			if callErr == nil {
				guard.observeData(data)
				return
			}
			sourceID := "0"
			if id, err := strconv.ParseInt(call.SourceID, 10, 64); err == nil && id > 0 && strconv.FormatInt(id, 10) == call.SourceID {
				sourceID = call.SourceID
			}
			kind := "invalid"
			switch call.Kind {
			case "source.read", "source.write", "source.invoke", "source.publish", "source.parameters", "source.secrets", "source.request", "uns.read", "uns.query", "checkpoint.get", "checkpoint.set":
				kind = call.Kind
			}
			// Keep the bounded category for grouping. Quote the sanitized reason so
			// multiline driver messages cannot create additional log records.
			reason := guard.diagnosticRedactor(call.Input)(NativeErrorInfo(callErr).Message)
			programSDKCallLog.Errorf(callCtx, "Stream SDK call failed: runId=%s sourceId=%s callId=%d kind=%s code=%s durationMs=%d sourceConfigRevision=%d reason=%q",
				runID, sourceID, call.ID, kind, programV2CallCode(callErr), time.Since(started).Milliseconds(), byID[call.SourceKey()].ConfigRevision, reason)
		}()
		if subject, ok := contextx.SubjectFrom(ctx); ok {
			if (call.Kind == "uns.read" || call.Kind == "uns.query") && !contextx.HasResource(subject, "uns.read") || !dryRun && call.Kind != "source.read" && call.Kind != "uns.read" && call.Kind != "uns.query" && !hasRequestExecutionGuard(ctx) && !contextx.HasResource(subject, "uns.stream.execute") {
				return nil, ErrForbidden
			}
		}
		if !streamexec.AllowsProgramCall(manifest, call) {
			return nil, streamexec.ErrSourceDenied
		}
		if !dryRun {
			if err := s.checkAppRequestCall(callCtx, executionVersion, entryID, call); err != nil {
				return nil, err
			}
		}
		if manifest.ReadOnlyRequest(entryID) && !streamexec.ReadOnlyProgramCall(call) {
			return nil, streamexec.ErrSourceDenied
		}
		// A native vendor read is authorized again against its code-owned operation
		// below. Scripts cannot turn an arbitrary HTTP POST into a preview read.
		vendorFetch := fetch && call.Kind == "source.read" && strings.HasPrefix(call.ResourceRef, "vendor:")
		nativeFetch := fetch && call.Kind == "source.read" && strings.HasPrefix(call.ResourceRef, "sql:")
		previewDef, _ := ctx.Value(programPreviewDefKey{}).(StreamDefinition)
		if previewDef.programSourceBinding(call.SourceID, call.SourceAlias).Target != nil {
			return nil, streamexec.ErrSourceDenied
		}
		pointFetch := pointEntry.ID != "" && call.Kind == "source.read" && call.SourceKey() == pointEntry.SourceKey() && call.ResourceRef == pointEntry.ResourceRefs[0]
		if fetch && call.Kind != "source.request" && !vendorFetch && !nativeFetch && !pointFetch {
			return nil, streamexec.ErrSourceDenied
		}
		timeout := streamexec.MaxProgramSourceTimeoutMs
		var err error
		canonicalRead := (call.Kind == "uns.read" || call.Kind == "uns.query") && call.UNSReference().Canonical()
		if call.Kind != "source.request" && !canonicalRead && !strings.HasPrefix(call.ResourceRef, "vendor:") && !programNativePageRef(call.ResourceRef) {
			if strings.HasPrefix(call.ResourceRef, "kafka:") {
				o, e := kafkaread.ParseOptions(call.Options)
				if e != nil {
					return nil, streamexec.ErrSourceDenied
				}
				if o.TimeoutMs > 0 {
					timeout = o.TimeoutMs
				}
			} else {
				timeout, err = programV2Timeout(call.Options)
			}
		}
		if err != nil {
			return nil, err
		}
		operationCtx, cancel := context.WithTimeout(callCtx, time.Duration(timeout)*time.Millisecond)
		defer cancel()
		if err := checkRun(operationCtx, nil); err != nil {
			return nil, err
		}
		if call.Kind == "checkpoint.get" || call.Kind == "checkpoint.set" {
			return checkpoint.call(operationCtx, call, runID, entryID, dryRun)
		}
		if call.Kind == "uns.query" {
			if !canonicalRead {
				return nil, streamexec.ErrSourceDenied
			}
			for _, binding := range bindings {
				if binding.Reference.Key() == call.UNSReference().Key() && binding.Reference.Readable() {
					return queryProgramMetadata(operationCtx, call, binding, dryRun, copiedTopics[binding.Reference.Key()])
				}
			}
			return nil, streamexec.ErrSourceDenied
		}
		if call.Kind == "uns.read" {
			if dryRun {
				return programV2Sample(copiedTopics[call.UNSReference().Key()])
			}
			if canonicalRead {
				binding := repo.ProgramUNSBinding{}
				for _, item := range bindings {
					if item.Reference.Key() == call.UNSReference().Key() {
						binding = item
						break
					}
				}
				if binding.Reference.Key() == "" {
					return nil, streamexec.ErrSourceDenied
				}
				return readProgramMetadata(operationCtx, call, binding.TopicBindingHash)
			}
			if reader == nil {
				return nil, ErrUnavailable
			}
			id, _ := strconv.ParseInt(call.TopicID, 10, 64)
			data, err := reader(operationCtx, id)
			if err != nil {
				return nil, streamexec.ErrSourceCall
			}
			return programV2Sample(data)
		}
		frozen := byID[call.SourceKey()]
		if pointFetch {
			if polled.Swap(true) {
				return nil, streamexec.ErrSourceDenied
			}
			return s.fetchOPCUATriggerPoint(operationCtx, frozen, previewDef.programSourceBinding(call.SourceID, call.SourceAlias), call.ResourceRef)
		}
		r := repo.NewSourceStreamRepo(operationCtx)
		var source repo.Source
		if dryRun {
			source, err = r.Source(operationCtx, frozen.SourceID)
		} else {
			source, err = r.ExecutionSource(operationCtx, frozen.SourceID)
		}
		if errors.Is(err, repo.ErrNotFound) {
			return nil, errors.Join(repo.ErrStreamDependencyDeleted, repo.ErrNotFound)
		}
		if err != nil || source.ConfigRevision != frozen.ConfigRevision {
			return nil, repo.ErrConflict
		}
		if !dryRun {
			if err := executionVersion.ValidateProgramExecutionSource(source); err != nil {
				return nil, err
			}
		}
		var def SourceDefinition
		var resources []NativeResource
		if json.Unmarshal([]byte(source.Document), &def) != nil || def.Validate() != nil || source.Protocol != string(def.Protocol) || source.DecodeProgramResources(&resources) != nil {
			return nil, streamexec.ErrSourceDenied
		}
		boundRef := call.ResourceRef
		var selected *NativeResource
		if boundRef == mqttPublishResource {
			if !slices.Contains(frozen.DeclaredResources, boundRef) {
				return nil, streamexec.ErrSourceDenied
			}
			call, err = s.resolveMQTTPublish(operationCtx, source, def, call)
			if err != nil {
				return nil, err
			}
			selected = synthesizedDirectResource(def, call.ResourceRef)
		}
		localPublishTopic := ""
		if source.Builtin == repo.LocalBrokerSource {
			topic, ok := strings.CutPrefix(call.ResourceRef, "mqtt:")
			if call.Kind != "source.publish" || !ok || !domainmqtt.LocalBrokerPublishTopic(topic) {
				return nil, streamexec.ErrSourceDenied
			}
			localPublishTopic = topic
		}
		if passive && def.Protocol != OPCUA && def.Protocol != ModbusTCP {
			return nil, ErrForbidden
		}
		streamDefinition := func() (StreamDefinition, bool) {
			var document StreamDefinition
			if executionVersion.Document != "" {
				err := decodeStoredProgram([]byte(executionVersion.Document), &document)
				return document, err == nil
			}
			document, ok := ctx.Value(programPreviewDefKey{}).(StreamDefinition)
			return document, ok
		}
		if supportsExtendedPage(def) && programNativePageRef(call.ResourceRef) || programBusinessPageRef(def, call.ResourceRef) {
			declared := false
			for _, resource := range declaredResources(def, source) {
				declared = declared || resource.ResourceRef == call.ResourceRef
			}
			if def.connectionOnlySQL() && slices.Contains(frozen.DeclaredResources, call.ResourceRef) {
				document, ok := streamDefinition()
				if !ok {
					return nil, streamexec.ErrSourceDenied
				}
				binding := document.programSourceBinding(call.SourceID, call.SourceAlias)
				def, err = programAcquiredSource(def, frozen.Resources, binding.Acquisition)
				if err != nil {
					return nil, err
				}
				name, ok := strings.CutPrefix(call.ResourceRef, "sql:")
				declared = ok && def.streamQueries[name] != ""
			}
			if !declared || call.Kind != "source.read" {
				return nil, streamexec.ErrSourceDenied
			}
			if dryRun && !nativeFetch && !vendorFetch {
				return programV2Sample(copiedSources[call.SourceKey()][call.ResourceRef])
			}
			caller, hasCaller := contextx.SubjectFrom(ctx)
			if hasCaller && !canReadNativePage(caller) {
				return nil, ErrForbidden
			}
			if potentiallyWritingSQL(def) {
				if dryRun || manifest.ReadOnlyRequest(entryID) {
					return nil, streamexec.ErrSourceDenied
				}
				return s.programV2SQLCall(operationCtx, source, def, call, runID, entryID)
			}
			return s.programNativePage(operationCtx, source, def, call, !dryRun && !hasCaller)
		}
		if selected == nil && slices.Contains(frozen.DeclaredResources, call.ResourceRef) {
			streamDef, hasStreamDef := streamDefinition()
			if hasStreamDef {
				binding := streamDef.programSourceBinding(call.SourceID, call.SourceAlias)
				if len(binding.Acquisition) > 0 {
					if effective, acqErr := programAcquiredSource(def, frozen.Resources, binding.Acquisition); acqErr == nil {
						for _, item := range programAcquiredNativeResources(def, effective) {
							if item.ID == call.ResourceRef {
								copyItem := item
								selected = &copyItem
								break
							}
						}
					}
				}
			}
			if selected == nil {
				selected = sqlConfiguredResource(def, call.ResourceRef)
			}
			if selected == nil {
				direct, directErr := s.configuredProgramDirectResource(operationCtx, source, def, call.ResourceRef)
				if directErr != nil || !direct {
					return nil, streamexec.ErrSourceDenied
				}
				selected = synthesizedDirectResource(def, call.ResourceRef)
				if selected == nil {
					return nil, streamexec.ErrSourceDenied
				}
			}
		}
		resources = programDeclaredResources(def, source, resources)
		if vendorFetch && def.SourceType == "" {
			return nil, streamexec.ErrSourceDenied
		}
		if call.Kind == "source.parameters" || call.Kind == "source.secrets" || call.Kind == "source.request" {
			if def.HTTP == nil || (def.Protocol != HTTP && def.Protocol != OAuth) {
				return nil, streamexec.ErrSourceDenied
			}
			if call.Kind == "source.request" {
				options, err := parseHTTPRequest(call.Options)
				if err != nil || def.ConnectionRole() != ClientRole {
					return nil, streamexec.ErrSourceDenied
				}
				if _, err := httpRequestURL(def.Endpoint, options); err != nil {
					return nil, streamexec.ErrSourceDenied
				}
			}
			if dryRun {
				// 显式 fetch 仅开放 GET/HEAD；普通样本预览不打开凭据、不请求外部系统。
				if fetch {
					options, err := parseHTTPRequest(call.Options)
					if err != nil || (options.Method != "GET" && options.Method != "HEAD") {
						return nil, streamexec.ErrSourceDenied
					}
					return s.HTTPProgramCall(operationCtx, source, def, call)
				}
				return programV2Sample(copiedSources[call.SourceKey()][strings.TrimPrefix(call.Kind, "source.")])
			}
			data, httpErr := s.programV2HTTPCall(operationCtx, source, def, call, runID, entryID)
			if call.Kind == "source.request" {
				if options, parseErr := parseHTTPRequest(call.Options); parseErr == nil && options.Method != "GET" && options.Method != "HEAD" && options.Method != "OPTIONS" {
					status := "completed"
					if httpErr != nil {
						status = "unknown"
					}
					httpAuditCall := call
					httpAuditCall.ResourceRef = options.Method + " " + options.Path
					auditCtx, auditCancel := context.WithTimeout(context.WithoutCancel(callCtx), time.Second)
					recordWritebackAudit(auditCtx, ctx, initialSnapshot.Stream, source, def.Protocol, httpAuditCall, runID, entryID, status, nil, httpErr)
					auditCancel()
				}
			}
			return data, httpErr
		}
		if selected == nil {
			for i := range resources {
				if resources[i].ID == call.ResourceRef {
					selected = &resources[i]
					break
				}
			}
		}
		if def.SourceType != "" {
			if selected == nil {
				return nil, streamexec.ErrSourceDenied
			}
			if _, err := vendorNativeRequest(def, call); err != nil {
				return nil, err
			}
			if dryRun {
				if call.Kind == "source.read" {
					if vendorFetch {
						// vendorNativeRequest only admits registered read-only operations,
						// including query POSTs; credentials and session stay Source-owned.
						return s.vendorNativeCall(operationCtx, source, def, call, "", entryID)
					}
					return programV2Sample(copiedSources[call.SourceKey()][call.ResourceRef])
				}
				return json.Marshal(map[string]any{"status": "planned", "dryRun": true, "dispatched": false, "sourceId": call.SourceID, "resourceRef": call.ResourceRef})
			}
			return s.vendorNativeCall(operationCtx, source, def, call, runID, entryID)
		}
		def, err = programV2ResourceDefinition(def, selected)
		if err != nil {
			return nil, err
		}
		// The dynamic envelope was authorized and unwrapped above. Preserve the
		// original JSON value, including the precision of numbers sent on the wire.
		var input any = call.Input
		if boundRef == mqttPublishResource {
			if !slices.Contains(programV2NativeActions(def, selected), call.Kind) {
				return nil, streamexec.ErrSourceDenied
			}
		} else {
			input, err = programV2Operation(def, selected, call)
			if err != nil {
				return nil, err
			}
		}
		if dryRun {
			if call.Kind == "source.read" {
				return programV2Sample(copiedSources[call.SourceKey()][call.ResourceRef])
			}
			return json.Marshal(map[string]any{"status": "planned", "dryRun": true, "dispatched": false, "deviceExecuted": false, "sourceId": call.SourceID, "resourceRef": call.ResourceRef, "operation": call.Kind})
		}
		if s.runtime == nil && !(def.Protocol == EdgeSQL && !def.IsODBC() && call.Kind == "source.write") {
			return nil, ErrUnavailable
		}
		connection, credential, _, err := s.connectionForStoredSource(operationCtx, source)
		if err != nil {
			return nil, WithNativeError(errors.Join(ErrCredential, err), NativeErrorInfo(err))
		}
		if def.Protocol == MQTT {
			// Dispatch with the resolved Source trust store used by the connection probe.
			if localPublishTopic != "" && !connection.LocalBroker {
				return nil, streamexec.ErrSourceDenied
			}
			def = connection
			def.LocalBrokerPublishTopic = localPublishTopic
		}
		// Credential and TLS resolution can yield to a concurrent Source edit or
		// deletion. Re-read the live Source before dispatch so the frozen revision
		// and resource checks cannot compare the initial snapshot with itself.
		current, err := r.ExecutionSource(operationCtx, source.ID)
		if err != nil || current.ConfigRevision != frozen.ConfigRevision || current.Revision != source.Revision {
			return nil, repo.ErrConflict
		}
		// Explicit dynamic authority and declared Local Broker targets are independent of topic discovery.
		if current.Resources != source.Resources && boundRef != mqttPublishResource && (localPublishTopic == "" || !slices.Contains(frozen.DeclaredResources, boundRef)) {
			return nil, repo.ErrConflict
		}
		operationCtx = context.WithValue(operationCtx, watchConfigRevisionKey{}, frozen.ConfigRevision)
		dispatch := func() (json.RawMessage, error) {
			if err := checkControlExecution(operationCtx); err != nil {
				return nil, err
			}
			var value any
			var err error
			if def.Protocol == EdgeSQL && !def.IsODBC() && strings.HasPrefix(call.ResourceRef, "sql-insert:") {
				target, ok := def.SQL.InsertTargets[strings.TrimPrefix(call.ResourceRef, "sql-insert:")]
				if !ok {
					return nil, streamexec.ErrSourceDenied
				}
				value, err = insertSQLRow(operationCtx, def, credential, target, call.Input)
			} else {
				value, err = s.runtime.Invoke(operationCtx, source.ID, def, credential, call.ResourceRef, input)
			}
			if periodicEntry.StreamID != 0 && call.Kind == "source.read" && def.ConnectionRole() == ClientRole {
				s.observePeriodicSourceRead(operationCtx, source.ID, periodicEntry, admittedRun.InputReceivedAt, def.Protocol, err)
			}
			if err != nil {
				return nil, WithNativeError(errors.Join(streamexec.ErrSourceCall, err), NativeErrorInfo(err))
			}
			if def.usesIndustrialDriver() && call.Kind == "source.read" {
				value = map[string]any{"resourceRef": call.ResourceRef, "value": value}
			}
			raw, err := json.Marshal(value)
			limit := streamexec.MaxJSONBytes // Device effect receipts retain their journal budget.
			if call.Kind == "source.read" {
				limit = streamexec.MaxProgramDataBytes
			}
			if err != nil || len(raw) > limit {
				return nil, streamexec.ErrSourceCall
			}
			return raw, nil
		}
		if call.Kind == "source.read" {
			return dispatch()
		}
		// Include frozen configuration in the hash, never credential material.
		connectionConfig := def
		connectionConfig.Name, connectionConfig.Description = "", ""
		request, _ := json.Marshal(struct {
			Call           streamexec.ProgramCall
			ConfigRevision int64
			Definition     SourceDefinition
		}{call, frozen.ConfigRevision, connectionConfig})
		hash := sha256.Sum256(request)
		opHash := sha256.Sum256([]byte(call.SourceKey() + "\x00" + call.ResourceRef + "\x00" + call.Kind))
		effect := repo.StreamProgramEffect{RunID: runID, EntryID: entryID, CallID: strconv.Itoa(call.ID), OpID: call.Kind + ":" + hex.EncodeToString(opHash[:]), RequestHash: hex.EncodeToString(hash[:])}
		stored, claimed, err := r.ReserveAndClaimProgramEffect(operationCtx, effect)
		if err != nil {
			return nil, programV2EffectError(err)
		}
		if !claimed {
			if stored.Status == "completed" {
				return programV2Sample(json.RawMessage(stored.Result))
			}
			return nil, ErrUnknownResult
		}
		data, dispatchErr := dispatch()
		status, result := "completed", string(data)
		if dispatchErr != nil {
			status, result = "unknown", `{"status":"unknown"}`
		}
		// Persist even after a caller deadline. Failure leaves dispatching intact
		// and must never cause a second device operation on replay.
		finishCtx, finishCancel := context.WithTimeout(context.WithoutCancel(callCtx), time.Second)
		defer finishCancel()
		finishErr := repo.NewSourceStreamRepo(finishCtx).FinishProgramEffect(finishCtx, runID, entryID, effect.CallID, effect.RequestHash, status, result)
		recordWritebackAudit(finishCtx, ctx, initialSnapshot.Stream, source, def.Protocol, call, runID, entryID, status, data, dispatchErr)
		if finishErr != nil || dispatchErr != nil {
			return nil, programEffectFailure(dispatchErr, finishErr)
		}
		return data, nil
	}, nil
}

// 投递或落账失败均保持未知结果，诊断优先保留实际调用的原始错误。
func programEffectFailure(dispatchErr, finishErr error) error {
	detail := NativeErrorInfo(dispatchErr)
	if detail == nil {
		detail = NativeErrorInfo(finishErr)
	}
	return WithNativeError(errors.Join(ErrUnknownResult, dispatchErr, finishErr), detail)
}

func programV2CallCode(err error) string {
	switch {
	case errors.Is(err, ErrUnknownResult):
		return "result-unknown"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, streamexec.ErrTimeout):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, errInactivePlan):
		return "inactive-reference"
	case errors.Is(err, ErrForbidden), errors.Is(err, streamexec.ErrSourceDenied):
		return "denied"
	case errors.Is(err, ErrCredential):
		return "credential-unavailable"
	case errors.Is(err, repo.ErrConflict):
		return "configuration-conflict"
	case errors.Is(err, repo.ErrInvalidArgument):
		return "invalid-request"
	case errors.Is(err, ErrUnavailable):
		return "unavailable"
	default:
		return "source-call-failed"
	}
}

// Never send driver/database errors containing endpoints or credentials to JS.
func programV2EffectError(err error) error {
	if errors.Is(err, repo.ErrConflict) {
		return repo.ErrConflict
	}
	if errors.Is(err, repo.ErrInvalidArgument) {
		return repo.ErrInvalidArgument
	}
	return ErrUnavailable
}

func programV2Sample(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 || len(raw) > streamexec.MaxProgramDataBytes || !json.Valid(raw) {
		return nil, streamexec.ErrSourceCall
	}
	return append(json.RawMessage(nil), raw...), nil
}

// HTTP effects record only replay identity and a receipt. Header/body/response
// values may contain authorized secrets and must never enter the effect journal.
func (s *Service) programV2HTTPCall(ctx context.Context, source repo.Source, def SourceDefinition, call streamexec.ProgramCall, runID, entryID string) (json.RawMessage, error) {
	if call.Kind != "source.request" {
		return s.HTTPProgramCall(ctx, source, def, call)
	}
	options, err := parseHTTPRequest(call.Options)
	if err != nil {
		return nil, err
	}
	if options.Method == "GET" || options.Method == "HEAD" || options.Method == "OPTIONS" {
		return s.HTTPProgramCall(ctx, source, def, call)
	}
	configuration := def
	configuration.Name, configuration.Description = "", ""
	raw, err := json.Marshal(struct {
		Call           streamexec.ProgramCall
		ConfigRevision int64
		Definition     SourceDefinition
	}{call, source.ConfigRevision, configuration})
	if err != nil {
		return nil, streamexec.ErrSourceDenied
	}
	hash := sha256.Sum256(raw)
	opHash := sha256.Sum256([]byte(call.SourceKey() + "\x00" + options.Method + "\x00" + options.Path))
	effect := repo.StreamProgramEffect{RunID: runID, EntryID: entryID, CallID: strconv.Itoa(call.ID), OpID: "source.request:" + hex.EncodeToString(opHash[:]), RequestHash: hex.EncodeToString(hash[:])}
	r := repo.NewSourceStreamRepo(ctx)
	stored, err := r.ReserveProgramEffect(ctx, effect)
	if err != nil {
		return nil, programV2EffectError(err)
	}
	if stored.Status == "completed" {
		return programV2Sample(json.RawMessage(stored.Result))
	}
	stored, claimed, err := r.ClaimProgramEffect(ctx, runID, entryID, effect.CallID, effect.RequestHash)
	if err != nil {
		return nil, programV2EffectError(err)
	}
	if !claimed {
		if stored.Status == "completed" {
			return programV2Sample(json.RawMessage(stored.Result))
		}
		return nil, ErrUnknownResult
	}
	if err := checkControlExecution(ctx); err != nil {
		return nil, err
	}
	data, dispatchErr := s.HTTPProgramCall(ctx, source, def, call)
	status, receipt := "unknown", `{"status":"unknown","responseAvailable":false}`
	if dispatchErr == nil {
		var response HTTPResponse
		if json.Unmarshal(data, &response) != nil {
			return nil, ErrUnknownResult
		}
		// No response hash: even a digest can reveal low-entropy secret data.
		safe, _ := json.Marshal(map[string]any{"status": response.Status, "headers": map[string]any{}, "data": nil, "replayed": true, "responseAvailable": false})
		status, receipt = "completed", string(safe)
	}
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	finishErr := repo.NewSourceStreamRepo(finishCtx).FinishProgramEffect(finishCtx, runID, entryID, effect.CallID, effect.RequestHash, status, receipt)
	if finishErr != nil || dispatchErr != nil {
		return nil, programEffectFailure(dispatchErr, finishErr)
	}
	return data, nil
}

func programV2Timeout(raw json.RawMessage) (int, error) {
	if len(raw) == 0 {
		return int(streamexec.DefaultSourceCallTimeout / time.Millisecond), nil
	}
	var options map[string]json.RawMessage
	if json.Unmarshal(raw, &options) != nil || options == nil || len(options) > 1 {
		return 0, streamexec.ErrSourceDenied
	}
	timeout := int(streamexec.DefaultSourceCallTimeout / time.Millisecond)
	for key, value := range options {
		if key != "timeoutMs" || json.Unmarshal(value, &timeout) != nil || timeout < 1 || timeout > streamexec.MaxProgramSourceTimeoutMs {
			return 0, streamexec.ErrSourceDenied
		}
	}
	return timeout, nil
}

func programV2Operation(def SourceDefinition, resource *NativeResource, call streamexec.ProgramCall) (any, error) {
	if resource == nil || call.ResourceRef != resource.ID || !slices.Contains(programV2NativeActions(def, resource), call.Kind) {
		return nil, streamexec.ErrSourceDenied
	}
	var payload map[string]json.RawMessage
	decodeObject := func(keys ...string) bool {
		if json.Unmarshal(call.Input, &payload) != nil || payload == nil || len(payload) != len(keys) {
			return false
		}
		for _, key := range keys {
			if _, ok := payload[key]; !ok {
				return false
			}
		}
		return true
	}
	if def.usesIndustrialDriver() {
		if call.Kind == "source.read" {
			return map[string]any{"operation": "read"}, nil
		}
		if call.Kind == "source.write" && decodeObject("value") {
			return map[string]any{"operation": "write", "value": payload["value"]}, nil
		}
	}
	switch def.Protocol {
	case MQTT:
		if call.Kind == "source.publish" {
			var value any
			if json.Unmarshal(call.Input, &value) == nil {
				return value, nil
			}
		}
		if call.Kind == "source.invoke" {
			var value map[string]any
			if json.Unmarshal(call.Input, &value) == nil && value != nil {
				return value, nil
			}
		}
	case OPCDA:
		if call.Kind == "source.read" {
			return map[string]any{"operation": "read"}, nil
		}
		if call.Kind == "source.write" {
			var writePayload map[string]json.RawMessage
			if json.Unmarshal(call.Input, &writePayload) != nil || writePayload == nil || len(writePayload) > 2 {
				return nil, streamexec.ErrSourceDenied
			}
			value, ok := writePayload["value"]
			if !ok {
				return nil, streamexec.ErrSourceDenied
			}
			request := map[string]any{"operation": "write", "value": value}
			if rawHint, present := writePayload["valueType"]; present {
				if len(writePayload) != 2 {
					return nil, streamexec.ErrSourceDenied
				}
				var hint string
				if json.Unmarshal(rawHint, &hint) != nil || hint == "" {
					return nil, streamexec.ErrSourceDenied
				}
				request["valueType"] = hint
			} else if len(writePayload) != 1 {
				return nil, streamexec.ErrSourceDenied
			}
			return request, nil
		}
	case OPCUA:
		if call.Kind == "source.read" {
			return map[string]any{"operation": "read"}, nil
		}
		if call.Kind == "source.write" && decodeObject("value") {
			return map[string]any{"operation": "write", "value": payload["value"]}, nil
		}
		if call.Kind == "source.invoke" && decodeObject("arguments") {
			var args []json.RawMessage
			if json.Unmarshal(payload["arguments"], &args) == nil && args != nil && len(args) <= 64 {
				return map[string]any{"operation": "call", "arguments": args}, nil
			}
		}
	case ModbusTCP:
		if call.Kind == "source.read" {
			return map[string]any{"operation": "read"}, nil
		}
		if call.Kind == "source.write" && decodeObject("values") {
			for _, selected := range def.Modbus.Ranges {
				if call.ResourceRef != "modbus:"+selected.ID {
					continue
				}
				if selected.Table == "holding-register" {
					var values []uint16
					if json.Unmarshal(payload["values"], &values) == nil && len(values) == selected.Quantity {
						return map[string]any{"operation": "write", "values": values}, nil
					}
				}
				if selected.Table == "coil" {
					var values []bool
					if json.Unmarshal(payload["values"], &values) == nil && len(values) == selected.Quantity {
						return map[string]any{"operation": "write", "values": values}, nil
					}
				}
			}
		}
	case Kafka:
		if call.Kind == "source.publish" && json.Valid(call.Input) {
			return map[string]any{"operation": "publish", "record": call.Input}, nil
		}
		if call.Kind == "source.read" {
			opts, e := kafkaread.ParseOptions(call.Options)
			if e == nil {
				return opts, nil
			}
		}
	case EdgeSQL:
		if def.IsODBC() {
			if op, ok := def.odbcTarget(call.ResourceRef); ok && call.Kind == "source.write" {
				op.Input = call.Input
				if _, err := op.Arguments(); err == nil {
					return op, nil
				}
			}
			return nil, streamexec.ErrSourceDenied
		}
		if def.SQL != nil && call.Kind == "source.write" && strings.HasPrefix(call.ResourceRef, "sql-insert:") {
			t, ok := def.SQL.InsertTargets[strings.TrimPrefix(call.ResourceRef, "sql-insert:")]
			if ok {
				u, err := url.Parse(def.Endpoint)
				if err == nil {
					_, _, err = t.Query(u.Scheme, call.Input)
				}
				if err == nil {
					return []byte(call.Input), nil
				}
			}
		}
	case SNMP:
		if call.Kind == "source.write" && decodeObject("value") {
			return map[string]any{"operation": "write", "value": payload["value"]}, nil
		}
		if call.Kind == "source.read" {
			return map[string]any{"operation": "read"}, nil
		}
	case S7, KNXnet, BACnet:
		if call.Kind == "source.read" {
			return map[string]any{"operation": "read"}, nil
		}
		if call.Kind == "source.write" && decodeObject("value") {
			return map[string]any{"operation": "write", "value": payload["value"]}, nil
		}
	}
	return nil, streamexec.ErrSourceDenied
}

func recordWritebackAudit(auditCtx, callerCtx context.Context, stream repo.Stream, source repo.Source, protocol Protocol, call streamexec.ProgramCall, runID, entryID, status string, receipt json.RawMessage, dispatchErr error) {
	if stream.ID <= 0 {
		return
	}
	var operator *audit.Operator
	if subject, ok := contextx.SubjectFrom(callerCtx); ok {
		name := strings.TrimSpace(subject.UserName)
		if subject.AuthType == "apiKey" && strings.TrimSpace(subject.APIKeyName) != "" {
			name = strings.TrimSpace(subject.APIKeyName)
		}
		operator = &audit.Operator{
			ID:    strconv.FormatInt(subject.UserID, 10),
			Name:  name,
			Email: subject.Email,
		}
	}
	detail := map[string]any{
		"operation":   "streamDeviceWriteback",
		"streamId":    stream.ID,
		"streamName":  stream.Name,
		"runId":       runID,
		"entryId":     entryID,
		"callKind":    call.Kind,
		"sourceId":    source.ID,
		"sourceName":  source.Name,
		"protocol":    string(protocol),
		"resourceRef": call.ResourceRef,
		"status":      status,
	}
	if len(receipt) > 0 {
		var parsed map[string]any
		if json.Unmarshal(receipt, &parsed) == nil {
			if code, ok := parsed["statusCode"].(string); ok && code != "" {
				detail["statusCode"] = code
			}
			if r, ok := parsed["receipt"].(string); ok && r != "" {
				detail["receipt"] = r
			}
		}
	}
	code := 200
	if dispatchErr != nil || status != "completed" {
		code = 500
		detail["errorCode"] = programV2CallCode(dispatchErr)
	}
	audit.New(auditCtx).RecordDirect(operator, audit.RecordInput{
		ScopeType:    audit.ScopeTypePlatform,
		ResType:      audit.ResTypeUNS,
		ResID:        strconv.FormatInt(stream.ID, 10),
		ResName:      stream.Name,
		BusinessType: audit.BizUpdate,
		Code:         code,
		Detail:       detail,
	})
}
