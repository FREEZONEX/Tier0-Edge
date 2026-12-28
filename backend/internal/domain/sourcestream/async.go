package sourcestream

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"backend/internal/contextx"
	"backend/internal/domain/dataingest"
	"backend/internal/domain/unsmeta"
	"backend/internal/infra/loglimit"
	"backend/internal/kafkaread"
	"backend/internal/repo"
	"backend/internal/streamexec"

	"gorm.io/gorm"
)

var (
	collectionWatchHealthLog = loglimit.New("source_stream.collection_watch_health")
	watchReadinessHealthLog  = loglimit.New("source_stream.watch_readiness_health")
)

type SourceMessage struct {
	Topic  string `json:"topic"`
	QoS    int    `json:"qos"`
	Retain bool   `json:"retain"`
}

// Valid reports whether message metadata fits the protocol-neutral RAW contract.
func (m SourceMessage) Valid() bool {
	if m.Topic == "" || len(m.Topic) > 1024 || m.QoS < 0 || m.QoS > 2 || !utf8.ValidString(m.Topic) {
		return false
	}
	for _, r := range m.Topic {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

type SourceInput struct {
	// Device timestamp for point outputs. ReceivedAt remains the local delivery clock.
	PointSampleTime int64 `json:"-"`
	// PointStatus is consumed by the point output policy before RAW serialization.
	PointStatus string `json:"-"`
	// DeliveryID is private transport identity for durable replay deduplication.
	DeliveryID      string          `json:"deliveryId,omitempty"`
	ResourceRef     string          `json:"resourceRef"`
	Data            any             `json:"data"`
	ReceivedAt      int64           `json:"receivedAt"`
	Message         *SourceMessage  `json:"message,omitempty"`
	DeliveryContext context.Context `json:"-"`
	// DeferMQTTAcceptance schedules durable acceptance in MQTT delivery order.
	// A Source watch may call it once after preparing a message without effects.
	DeferMQTTAcceptance func(func(context.Context) error) `json:"-"`
	// DeferOrderedMQTTAcceptance pipelines independent publish round trips while
	// preserving the order in which the broker can acknowledge this delivery.
	DeferOrderedMQTTAcceptance func(OrderedMQTTAcceptance) `json:"-"`
	// SynchronizeMQTTAcceptance drains preceding work before synchronous fan-out.
	SynchronizeMQTTAcceptance func() error `json:"-"`
}

// OrderedMQTTAcceptance starts a durable write conditional on its predecessor.
type OrderedMQTTAcceptance struct {
	ID      string
	Persist func(context.Context) error
	Start   func(context.Context, string) (await func(context.Context) error, err error)
}

type deferredMQTTAcceptanceKey struct{}

func WithDeferredMQTTAcceptance(ctx context.Context) context.Context {
	return context.WithValue(ctx, deferredMQTTAcceptanceKey{}, true)
}

func DeferredMQTTAcceptanceEnabled(ctx context.Context) bool {
	enabled, _ := ctx.Value(deferredMQTTAcceptanceKey{}).(bool)
	return enabled
}

type ExecutionRef struct {
	EntryID   string `json:"entryId,omitempty"`
	SourceID  int64  `json:"sourceId"`
	StreamID  int64  `json:"streamId"`
	VersionID int64  `json:"versionId"`
	// Pins the connection configuration, not the Source editing revision.
	SourceRevision int64 `json:"sourceRevision"`
	// Frozen before an input is queued so a same-version rollback cannot
	// assign a pending RAW envelope to the latest release.
	RolloutBindingIdentity string `json:"rolloutBindingIdentity,omitempty"`
	// Frozen per durable delivery. Redelivery writes only, even if the MQTT
	// enqueue was rejected or the worker has since restarted.
	DetachedPointMQTT bool `json:"detachedPointMqtt,omitempty"`
}

type ExecutionPlan struct {
	ExecutionRef
	Definition    StreamDefinition
	Manifest      *streamexec.ProgramManifest
	Entry         *streamexec.ProgramEntry
	Candidate     bool
	resourceIndex *sourceResourceIndex
	pointMQTT     *pointMQTTSubscription
}

type RawInput struct {
	MessageID       string         `json:"messageId"`
	SourceID        int64          `json:"sourceId"`
	Input           SourceInput    `json:"input"`
	Plans           []ExecutionRef `json:"plans"`
	Trigger         TriggerKind    `json:"trigger,omitempty"`
	TopicID         int64          `json:"topicId,omitempty"`
	MetadataTopicID string         `json:"metadataTopicId,omitempty"`
	CollectionID    string         `json:"collectionId,omitempty"`
	Lineage         []int64        `json:"lineage,omitempty"`
}

type StreamSink interface {
	CommitStreamEvent(context.Context, repo.UnsNode, dataingest.StreamEvent) (bool, error)
}

var errInactivePlan = errors.New("SourceStream.inactiveReference")

func (s *Service) Plans(ctx context.Context) ([]ExecutionPlan, error) {
	items, err := repo.NewSourceStreamRepo(ctx).ActiveExecutions(ctx)
	if err != nil {
		return nil, err
	}
	bindings, err := repo.NewSourceStreamRepo(ctx).ActiveStreamRolloutBindings(ctx)
	if err != nil {
		return nil, err
	}
	result := make([]ExecutionPlan, 0, len(items))
	for _, item := range items {
		if item.Stream.Model != string(ProgramAccess) {
			return nil, repo.ErrInvalidArgument
		}
		plans, err := programV2Plans(item, false)
		if errors.Is(err, errInactivePlan) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if binding, ok := bindings[item.Stream.ID]; ok && binding.VersionID == item.Version.ID {
			for i := range plans {
				if plans[i].SourceID == binding.SourceID && plans[i].EntryID == binding.EntryID {
					plans[i].RolloutBindingIdentity = binding.Identity
				}
			}
		}
		// Reuse the live sources already read by ActiveExecutions. Only
		// keep the published plan, never credentials or a permission grant.
		for i := range plans {
			plan := &plans[i]
			if program := plan.compilePointMQTT(); program != nil &&
				len(deferredMQTTBatchCandidateUsingDefinition(item.Version, plan.SourceID, item.ProgramSources, &plan.Definition, nil)) == 1 &&
				item.Version.ValidateProgramExecutionSources(item.ProgramSources) == nil {
				pin, err := repo.NewSourceStreamRepo(ctx).PinCollectorDeployment(ctx, plan.SourceID, plan.StreamID, plan.VersionID)
				if err != nil {
					return nil, err
				}
				plan.pointMQTT = &pointMQTTSubscription{program: program, partitioned: CanPartitionCollectorPlan(*plan), openedAt: time.Now().UnixMilli(),
					pin: pin, version: item.Version, definition: plan.Definition, manifest: plan.Manifest,
					stream: repo.Stream{ID: item.Stream.ID, Model: item.Stream.Model, Status: item.Stream.Status, ActiveVersion: item.Stream.ActiveVersion}}
			}
		}
		result = append(result, plans...)
	}
	s.indexActiveSourcePlans(result)
	return result, nil
}

func (s *Service) loadPlan(ctx context.Context, ref ExecutionRef) (StreamDefinition, error) {
	definition, _, err := s.loadPlanVersion(ctx, ref)
	return definition, err
}

func (s *Service) loadPlanVersion(ctx context.Context, ref ExecutionRef) (StreamDefinition, repo.StreamVersion, error) {
	r := repo.NewSourceStreamRepo(ctx)
	stream, err := r.Stream(ctx, ref.StreamID)
	if err != nil {
		return StreamDefinition{}, repo.StreamVersion{}, err
	}
	if stream.Model != string(ProgramAccess) || stream.SourceID != 0 {
		return StreamDefinition{}, repo.StreamVersion{}, errInactivePlan
	}
	version, err := r.Version(ctx, ref.StreamID, ref.VersionID)
	if err != nil {
		return StreamDefinition{}, repo.StreamVersion{}, err
	}
	definition, err := s.loadProgramV2Plan(ctx, stream, version, ref)
	return definition, version, err
}

func (s *Service) WatchMappedInputs(ctx context.Context, id, revision int64, plans []ExecutionPlan, emit func(SourceInput) error) error {
	if len(plans) == 0 {
		return invalid("collection", "required")
	}
	ctx = context.WithValue(ctx, watchConfigRevisionKey{}, revision)
	runtime, ok := s.runtime.(interface {
		Watch(context.Context, int64, RuntimeSource, Credential, func(SourceInput) error) error
	})
	if !ok {
		return ErrUnavailable
	}
	source, err := repo.NewSourceStreamRepo(ctx).Source(ctx, id)
	if err != nil {
		return err
	}
	if source.ConfigRevision != revision {
		return repo.ErrConflict
	}
	targets := make([]ExecutionRef, 0, len(plans))
	for _, plan := range plans {
		targets = append(targets, plan.ExecutionRef)
	}
	if source.Protocol == string(CenterEdgeSource) {
		return ErrForbidden
	}
	def, credential, actual, err := s.connection(ctx, id, nil)
	if err != nil {
		return err
	}
	if actual != source.Revision {
		return repo.ErrConflict
	}
	var assembled RuntimeSource
	for i, plan := range plans {
		var next RuntimeSource
		var e error
		if plan.Entry != nil {
			next, e = plan.programWatchSource(def)
		} else {
			next, e = plan.Definition.EffectiveSource(def)
		}
		if e != nil {
			return e
		}
		if i == 0 {
			assembled = next
		} else if assembled.Protocol == MQTT {
			for filter, qos := range next.MQTT.Subscriptions {
				assembled.MQTT.Subscriptions[filter] = max(assembled.MQTT.Subscriptions[filter], qos)
			}
		}
	}
	if assembled.WatchDiscovery != nil {
		ctx = context.WithValue(ctx, discoveryKey{}, discoveryScope{s, targets})
	}
	ctx, stopDiagnostics := recordOPCUAWatch(ctx, id, revision, assembled, targets)
	defer stopDiagnostics()
	observedCtx := WithWatchObserver(ctx, func(ready bool) {
		ReportWatchReady(ctx, ready)
		if ready {
			s.observeAlarmWatch(id, true, "")
			observeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			if err := repo.NewSourceStreamRepo(observeCtx).ObserveSourceWatch(observeCtx, id, revision); err != nil {
				ReportWatchReady(ctx, false)
				collectionWatchHealthLog.Errorf(observeCtx, "SourceStream collection watch health observation failed")
			}
		}
	})
	err = s.runObservedWatch(ctx, id, targets, emit, func(observe func(SourceInput) error) error {
		return runtime.Watch(observedCtx, id, assembled, credential, observe)
	})
	if err != nil && ctx.Err() == nil {
		observeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		_ = repo.NewSourceStreamRepo(observeCtx).ObserveSource(observeCtx, id, actual, "unhealthy", "SourceStream.protocolFailed", nil)
	}
	return err
}

func discardReference(ctx context.Context, messageID string, ref ExecutionRef, model AccessModel) error {
	return repo.NewSourceStreamRepo(ctx).DiscardQueuedExecution(ctx, droppedReference(messageID, ref, model))
}

func droppedReference(messageID string, ref ExecutionRef, model AccessModel) repo.StreamRun {
	id := taskIdentity(messageID, ref)
	if ref.EntryID != "" {
		id, model = repo.ProgramRunIdentity(messageID, ref.StreamID, ref.VersionID, ref.EntryID), ProgramAccess
	}
	return repo.StreamRun{
		ID: id, EntryID: ref.EntryID, SourceID: ref.SourceID, StreamID: ref.StreamID,
		VersionID: ref.VersionID, Model: string(model), Status: "dropped", MessageID: messageID,
		Summary:   `{"phase":"reference-validation","reason":"inactiveReference","usesNATS":true,"operationRepeated":false}`,
		CreatedAt: time.Now().UnixMilli(),
	}
}

func (s *Service) Watch(ctx context.Context, id, revision int64, emit func(SourceInput) error) error {
	return s.watchInputs(ctx, id, revision, nil, 0, nil, emit, true)
}

func (s *Service) WatchInputs(ctx context.Context, id, revision int64, refs []string, qos int, emit func(SourceInput) error, targets ...ExecutionRef) error {
	if len(refs) == 0 || !streamexec.ValidResourceCount(refs) || !distinctResourceRefs(refs) || qos < 0 || qos > 2 {
		return repo.ErrInvalidArgument
	}
	return s.watchInputs(ctx, id, revision, refs, qos, nil, emit, true, targets...)
}

func (s *Service) watchInputs(ctx context.Context, id, revision int64, refs []string, qos int, collection *CollectionDefinition, emit func(SourceInput) error, observeHealth bool, targets ...ExecutionRef) error {
	ctx = context.WithValue(ctx, watchConfigRevisionKey{}, revision)
	runtime, ok := s.runtime.(interface {
		Watch(context.Context, int64, RuntimeSource, Credential, func(SourceInput) error) error
	})
	if !ok {
		return ErrUnavailable
	}
	source, err := repo.NewSourceStreamRepo(ctx).Source(ctx, id)
	if err != nil {
		return err
	}
	if source.ConfigRevision != revision {
		return repo.ErrConflict
	}
	def, credential, actual, err := s.connection(ctx, id, nil)
	if err != nil {
		return err
	}
	if actual != source.Revision {
		return repo.ErrConflict
	}
	knownMQTTFilters := []string{}
	if def.Protocol == MQTT {
		knownMQTTFilters = append(knownMQTTFilters, def.MQTT.TopicFilters...)
		var resources []NativeResource
		if source.Resources != "" && json.Unmarshal([]byte(source.Resources), &resources) != nil {
			return repo.ErrInvalidArgument
		}
		for _, resource := range resources {
			if strings.HasPrefix(resource.ID, "mqtt:") {
				knownMQTTFilters = append(knownMQTTFilters, strings.TrimPrefix(resource.ID, "mqtt:"))
			}
		}
	}
	if len(refs) > 0 && def.usesIndustrialDriver() {
		// Source-owned industrial points are configured on the Source. Only
		// the selected, declared resources may reach the shared protocol watch.
		def, err = filterIndustrialWatchPoints(def, refs)
		if err != nil {
			return repo.ErrInvalidArgument
		}
	} else if len(refs) > 0 {
		switch def.Protocol {
		case Kafka:
			if def.Kafka == nil {
				return repo.ErrInvalidArgument
			}
			reader, err := kafkaread.New(def.Endpoint, *def.Kafka)
			if err != nil {
				return err
			}
			selected, err := reader.Select(refs)
			if err != nil {
				return err
			}
			def.Kafka = &selected.Options
		case RTSP:
			if len(refs) != 1 || refs[0] != CameraEventsResource || qos != 0 {
				return repo.ErrInvalidArgument
			}
		case USBHID:
			if len(refs) != 1 || refs[0] != HIDTextResource {
				return repo.ErrInvalidArgument
			}
		case TCP:
			if len(refs) != 1 || refs[0] != TCPFramesResource {
				return repo.ErrInvalidArgument
			}
		case MQTT:
			def.MQTT.TopicFilters = nil
			def.MQTT.QoS = qos
			for _, ref := range refs {
				if !strings.HasPrefix(ref, "mqtt:") {
					return repo.ErrInvalidArgument
				}
				def.MQTT.TopicFilters = append(def.MQTT.TopicFilters, strings.TrimPrefix(ref, "mqtt:"))
			}
		case OPCUA:
			def.OPCUA.NodeIDs = nil
			for _, ref := range refs {
				if !strings.HasPrefix(ref, "opcua:") {
					return repo.ErrInvalidArgument
				}
				def.OPCUA.NodeIDs = append(def.OPCUA.NodeIDs, strings.TrimPrefix(ref, "opcua:"))
			}
		case SNMP, OPCDA:
			def, err = programAcquiredSource(def, refs, nil)
			if err != nil {
				return err
			}
		case ModbusTCP:
			ranges := []ModbusRange{}
			for _, item := range def.Modbus.Ranges {
				for _, ref := range refs {
					if ref == "modbus:"+item.ID {
						ranges = append(ranges, item)
						break
					}
				}
			}
			if len(ranges) != len(refs) {
				return repo.ErrInvalidArgument
			}
			def.Modbus.Ranges = ranges
		case S7:
			if def.S7 == nil {
				return repo.ErrInvalidArgument
			}
			selected := []S7Point{}
			for _, item := range def.S7.Points {
				for _, ref := range refs {
					if ref == "s7:"+item.ID {
						selected = append(selected, item)
						break
					}
				}
			}
			if len(selected) != len(refs) {
				return repo.ErrInvalidArgument
			}
			def.S7.Points = selected
		case KNXnet:
			if def.KNX == nil {
				return repo.ErrInvalidArgument
			}
			selected := []KNXPoint{}
			for _, item := range def.KNX.Points {
				for _, ref := range refs {
					if ref == "knx:"+item.ID {
						selected = append(selected, item)
						break
					}
				}
			}
			if len(selected) != len(refs) {
				return repo.ErrInvalidArgument
			}
			def.KNX.Points = selected
		case BACnet:
			if def.BACnet == nil {
				return repo.ErrInvalidArgument
			}
			selected := []BACnetPoint{}
			for _, item := range def.BACnet.Points {
				for _, ref := range refs {
					if ref == "bacnet:"+item.ID {
						selected = append(selected, item)
						break
					}
				}
			}
			if len(selected) != len(refs) {
				return repo.ErrInvalidArgument
			}
			def.BACnet.Points = selected
		default:
			return repo.ErrInvalidArgument
		}
	}
	if collection != nil {
		def, err = (StreamDefinition{Model: Publish, NativeResourceRefs: refs, Collection: collection}).EffectiveSource(def)
		if err != nil {
			return err
		}
	}
	if observeHealth {
		var stopDiagnostics func()
		ctx, stopDiagnostics = recordOPCUAWatch(ctx, id, revision, def, targets)
		defer stopDiagnostics()
	}
	observedCtx := WithWatchObserver(ctx, func(ready bool) {
		// Publish the protocol observation before the DB health write, so a
		// concurrent disconnect cannot be overwritten by a delayed ready update.
		ReportWatchReady(ctx, ready)
		if ready && observeHealth {
			if len(refs) > 0 {
				s.observeAlarmWatch(id, true, "")
			}
			observeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			if err := repo.NewSourceStreamRepo(observeCtx).ObserveSourceWatch(observeCtx, id, revision); err != nil {
				staleConfig := errors.Is(err, repo.ErrConflict)
				// Keep the protocol observation while this configuration and watch remain valid.
				if staleConfig || ctx.Err() != nil {
					ReportWatchReady(ctx, false)
				}
				timedOut := errors.Is(err, context.DeadlineExceeded) || errors.Is(observeCtx.Err(), context.DeadlineExceeded)
				watchReadinessHealthLog.Errorf(observeCtx, "SourceStream watch readiness health observation failed: sourceId=%d configRevision=%d staleConfig=%t timedOut=%t", id, revision, staleConfig, timedOut)
			}
		}
	})
	watch := func(observe func(SourceInput) error) error {
		if scoped, ok := s.runtime.(interface {
			WatchWithKnownSubscriptions(context.Context, int64, SourceDefinition, Credential, []string, func(SourceInput) error) error
		}); ok && def.Protocol == MQTT {
			return scoped.WatchWithKnownSubscriptions(observedCtx, id, def, credential, knownMQTTFilters, observe)
		}
		return runtime.Watch(observedCtx, id, def, credential, observe)
	}
	if observeHealth && len(refs) > 0 && def.Protocol == RTSP {
		// Stream membership can change without restarting this camera.
		err = s.observeWatch(ctx, id, emit, watch, func(ctx context.Context) ([]ExecutionRef, error) {
			return s.NewSourceInputMatcher().Match(ctx, id, revision, CameraEventsResource)
		})
	} else if observeHealth && len(refs) > 0 {
		err = s.runObservedWatch(ctx, id, targets, emit, watch)
	} else {
		err = watch(emit)
	}
	if err != nil && ctx.Err() == nil && observeHealth {
		observeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		_ = repo.NewSourceStreamRepo(observeCtx).ObserveSource(observeCtx, id, actual, "unhealthy", "SourceStream.protocolFailed", nil)
	}
	return err
}

func taskIdentity(messageID string, ref ExecutionRef) string {
	hash := sha256.Sum256([]byte(fmt.Sprintf("event:%s:%d:%d", messageID, ref.StreamID, ref.VersionID)))
	return hex.EncodeToString(hash[:])
}

func (s *Service) prepareTask(ctx context.Context, messageID string, ref ExecutionRef, def StreamDefinition, input any, receivedAt int64, resourceRef string, topicID int64) (repo.StreamTask, error) {
	r := repo.NewSourceStreamRepo(ctx)
	id := taskIdentity(messageID, ref)
	if existing, err := r.Task(ctx, id); err == nil {
		return existing, nil
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return repo.StreamTask{}, err
	}
	if s.executor == nil || messageID == "" || len(messageID) > 128 || receivedAt <= 0 {
		return repo.StreamTask{}, repo.ErrInvalidArgument
	}
	raw, err := json.Marshal(input)
	if err != nil || len(raw) > 1024*1024 {
		return repo.StreamTask{}, invalid("input", "invalidOrTooLarge")
	}
	metadata := map[string]any{"sourceId": ref.SourceID, "streamId": ref.StreamID, "versionId": ref.VersionID, "runId": id, "resourceRef": resourceRef, "topicId": topicID, "model": def.Model, "dryRun": false}
	ctx, _ = WithProgramSecretGuard(ctx)
	var result ScriptResult
	if def.Program != nil {
		metadata["trigger"] = def.Program.Trigger.Kind
		grants, host, hostErr := s.deployedProgramHost(ctx, ref.StreamID, ref.VersionID)
		err = hostErr
		if err == nil {
			result, err = s.transformProgram(ctx, def.Script, input, metadata, grants, host)
		}
	} else {
		result, err = s.executor.Transform(ctx, def.Script, input, metadata)
	}
	redactExecution(ctx, raw, result.Logs, err)
	if err == nil {
		_, err = def.OutputTargets(result)
	}
	if err != nil {
		fields := map[string]any{"phase": "transform", "input": dataSummary(raw), "usesNATS": true}
		addRunLogs(fields, result.Logs)
		recordExecutionFailure(fields, err)
		summary, _ := json.Marshal(fields)
		_, recordErr := r.ReserveRun(ctx, repo.StreamRun{ID: id, SourceID: ref.SourceID, StreamID: ref.StreamID, VersionID: ref.VersionID, Model: string(def.Model), Status: "failed", MessageID: messageID, Summary: string(summary), CreatedAt: time.Now().UnixMilli()})
		return repo.StreamTask{}, errors.Join(err, recordErr)
	}
	output, err := json.Marshal(result)
	if err != nil || len(output) > 1024*1024 {
		return repo.StreamTask{}, invalid("output", "invalidOrTooLarge")
	}
	summary, _ := json.Marshal(map[string]any{"phase": "transformed", "input": dataSummary(raw), "output": dataSummary(output), "transport": "nats", "usesNATS": true})
	task := repo.StreamTask{ID: id, SourceID: ref.SourceID, StreamID: ref.StreamID, VersionID: ref.VersionID, SourceRevision: ref.SourceRevision, Model: string(def.Model), Output: string(output), ReceivedAt: receivedAt}
	run := repo.StreamRun{ID: id, SourceID: ref.SourceID, StreamID: ref.StreamID, VersionID: ref.VersionID, Model: string(def.Model), Status: "processing", MessageID: messageID, Summary: string(summary), CreatedAt: time.Now().UnixMilli()}
	if def.Program != nil {
		return r.PutProgramTask(ctx, task, run)
	}
	return r.PutTask(ctx, task, run)
}

// Each reference is frozen at RAW ingress. Paths/targets complete independently;
// successful target receipts survive a retry of the remaining failed target.
func (s *Service) ProcessRaw(ctx context.Context, raw RawInput, sink StreamSink) error {
	if deadline := repo.StreamRawExpiry(raw.MessageID); deadline > 0 && time.Now().UnixMilli() >= deadline {
		return nil
	}
	ctx, samples := collectRawSourceSamples(ctx, raw, false)
	err := s.processRaw(ctx, raw, sink, samples)
	return errors.Join(err, samples.flush(ctx, s))
}

func (s *Service) processRaw(ctx context.Context, raw RawInput, sink StreamSink, samples *rawSourceSamples) error {
	if err := validateRaw(raw, sink); err != nil {
		return err
	}
	prepared := samples.prepare(ctx, raw)
	return dispatchRawStreams(ctx, raw.Plans, s.rawExecutionSlots(), func(ref ExecutionRef) error {
		return s.processRawRef(ctx, raw, sink, samples, prepared, ref)
	})
}

func validateRaw(raw RawInput, sink StreamSink) error {
	if sink == nil || raw.MessageID == "" || raw.SourceID < 0 || len(raw.Plans) > 1000 || len(raw.Lineage) >= dataingest.MaxStreamLineage ||
		raw.Input.Message != nil && !raw.Input.Message.Valid() {
		return repo.ErrInvalidArgument
	}
	return nil
}

func (s *Service) rawExecutionSlots() int {
	if executor, ok := s.executor.(interface{ ExecutionSlots() int }); ok {
		return executor.ExecutionSlots()
	}
	return 1
}

func (s *Service) processRawRef(ctx context.Context, raw RawInput, sink StreamSink, samples *rawSourceSamples, prepared map[ExecutionRef]rawSourcePreparation, ref ExecutionRef) error {
	var failures []error
	if ref.SourceID != raw.SourceID {
		failures = append(failures, repo.ErrInvalidArgument)
		return errors.Join(failures...)
	}
	ready, frozen := prepared[ref]
	if frozen {
		if ready.stored.Committed || ready.stored.Err != nil {
			return ready.stored.Err
		}
		ctx = context.WithValue(ctx, rawSourcePreparationKey{}, ready)
	} else if ref.EntryID != "" && raw.SourceID > 0 && (raw.Trigger == "" || raw.Trigger == SourceTrigger) {
		_, fingerprint, err := programSourceFingerprint(raw, ref)
		if err != nil {
			return err
		}
		runID := repo.ProgramRunIdentity(raw.MessageID, ref.StreamID, ref.VersionID, ref.EntryID)
		if committed, err := repo.ProgramSourceCommitted(ctx, runID, fingerprint); err != nil || committed {
			return err
		}
	}
	var def StreamDefinition
	var version repo.StreamVersion
	var err error
	if frozen {
		execution := ready.stored.Execution
		version = execution.Version
		if ready.plan != nil {
			def = ready.plan.definition
		} else {
			def, err = resolveFrozenProgramV2Plan(execution.Stream, version, ref)
		}
	} else {
		if samples != nil && samples.probeOnly {
			return errRawSampleProbe
		}
		def, version, err = s.loadPlanVersion(ctx, ref)
	}
	if samples != nil && samples.probeOnly {
		if err != nil || !def.IsCompleteProgram() {
			return errRawSampleProbe
		}
		return s.processProgramV2Raw(ctx, raw, ref, sink, version)
	}
	if errors.Is(err, errInactivePlan) {
		if err := discardReference(ctx, raw.MessageID, ref, Publish); err != nil {
			failures = append(failures, err)
		}
		return errors.Join(failures...)
	}
	if err == nil && def.Model == ScriptMode {
		sub, e := parseSubscription(def.Script.Code)
		if e == nil && sub != nil {
			watch, _ := sub.acquisition(def)
			if ref.SourceID != raw.SourceID || !watch.MatchesResource(raw.Input.ResourceRef) {
				e = repo.ErrInvalidArgument
			} else {
				r := repo.NewSourceStreamRepo(ctx)
				stream, se := r.Stream(ctx, ref.StreamID)
				version, ve := r.Version(ctx, ref.StreamID, ref.VersionID)
				e = errors.Join(se, ve)
				if e == nil {
					runCtx := contextx.WithSubject(ctx, contextx.Subject{ResourceKeys: map[string]struct{}{"uns.source": {}}})
					_, e = s.runScript(runCtx, stream, version, taskIdentity(raw.MessageID, ref), raw.Input.Data, def.Script.TimeoutMs, &raw.Input, ref.SourceID)
				}
			}
		} else if e == nil {
			e = repo.ErrInvalidArgument
		}
		if e != nil {
			failures = append(failures, e)
		}
		return errors.Join(failures...)
	}
	if err == nil && def.IsCompleteProgram() {
		if err := s.processProgramV2Raw(ctx, raw, ref, sink, version); err != nil {
			failures = append(failures, err)
		}
		return errors.Join(failures...)
	}
	if err == nil {
		matched := def.Model == Publish && def.MatchesResource(raw.Input.ResourceRef)
		if def.Program != nil {
			matched = false
			switch def.Program.Trigger.Kind {
			case IntervalTrigger:
				matched = raw.Trigger == IntervalTrigger && raw.SourceID == 0 && raw.Input.ResourceRef == "interval"
			case SourceTrigger:
				matched = (raw.Trigger == SourceTrigger || raw.Trigger == "") && def.Program.MatchesInput(raw.SourceID, raw.Input.ResourceRef)
			case UNSTrigger:
				for _, id := range def.Program.Trigger.TopicIDs {
					matched = matched || (raw.Trigger == UNSTrigger && raw.SourceID == 0 && raw.TopicID == id)
				}
			}
		}
		if !matched {
			err = repo.ErrInvalidArgument
		}
	}
	if err != nil {
		failures = append(failures, err)
		return errors.Join(failures...)
	}
	loop := false
	for _, id := range raw.Lineage {
		loop = loop || id == ref.StreamID
	}
	if loop {
		return errors.Join(failures...)
	}
	task, err := s.prepareTask(ctx, raw.MessageID, ref, def, raw.Input.Data, raw.Input.ReceivedAt, raw.Input.ResourceRef, raw.TopicID)
	if err != nil {
		failures = append(failures, err)
		return errors.Join(failures...)
	}
	if task.Status == "succeeded" || task.Status == "dropped" {
		return errors.Join(failures...)
	}
	var output ScriptResult
	if json.Unmarshal([]byte(task.Output), &output) != nil {
		failures = append(failures, repo.ErrInvalidArgument)
		return errors.Join(failures...)
	}
	targets, err := def.OutputTargets(output)
	if err != nil {
		failures = append(failures, err)
		return errors.Join(failures...)
	}
	started := time.Now()
	results := []map[string]any{}
	failed := false
	if def.MetadataTarget != nil && !output.Drop {
		targetErr := unsmeta.CommitMapped(ctx, task.ID, *def.MetadataTarget, output.Data, task.ReceivedAt, task)
		status := "succeeded"
		if targetErr != nil {
			status = "failed"
			failed = true
			failures = append(failures, targetErr)
		}
		results = append(results, map[string]any{"topicId": def.MetadataTarget.TopicID, "collectionId": def.MetadataTarget.CollectionID, "status": status})
	}
	for _, target := range targets {
		topicID := target.TopicID
		node, targetErr := repo.NewUnsRepo(ctx).GetUnsNode(ctx, topicID, false)
		if targetErr == nil {
			lineage := append(append([]int64{}, raw.Lineage...), ref.StreamID)
			event := dataingest.StreamEvent{MessageID: fmt.Sprintf("%s:%d", task.ID, topicID), SourceID: ref.SourceID, StreamID: ref.StreamID, VersionID: ref.VersionID, TopicID: topicID, ReceivedAt: time.UnixMilli(task.ReceivedAt), Data: target.Data, Drop: output.Drop, Lineage: lineage}
			_, targetErr = sink.CommitStreamEvent(ctx, node, event)
		}
		status := "succeeded"
		if output.Drop {
			status = "dropped"
		}
		if targetErr != nil {
			status = "failed"
			failed = true
			failures = append(failures, targetErr)
		}
		results = append(results, map[string]any{"topicId": topicID, "status": status})
	}
	status := "succeeded"
	if output.Drop || (len(targets) == 0 && def.MetadataTarget == nil) {
		status = "dropped"
	}
	if failed {
		status = "partial-failure"
	}
	fields := map[string]any{"phase": "uns-commit", "targets": results, "usesNATS": true, "versionId": ref.VersionID}
	addRunLogs(fields, output.Logs)
	summary, _ := json.Marshal(fields)
	if err := repo.NewSourceStreamRepo(ctx).FinishTask(ctx, task.ID, status, string(summary), time.Since(started).Milliseconds()); err != nil {
		failures = append(failures, err)
	}
	return errors.Join(failures...)
}

// The durable task is the delivery outbox. EVENTS is acknowledged only after
// all matching subscription intents have been persisted.
func (s *Service) MatchEvent(ctx context.Context, event dataingest.StreamEvent) error {
	if event.MessageID == "" || event.TopicID <= 0 || event.ReceivedAt.IsZero() {
		return repo.ErrInvalidArgument
	}
	plans, err := s.Plans(ctx)
	if err != nil {
		return err
	}
	refs := []ExecutionRef{}
	for _, plan := range plans {
		if plan.Definition.Model != Subscribe {
			continue
		}
		matched := false
		for _, topicID := range plan.Definition.TopicIDs {
			matched = matched || topicID == event.TopicID
		}
		if !matched {
			continue
		}
		refs = append(refs, plan.ExecutionRef)
	}
	rawRefs, _ := json.Marshal(refs)
	frozen, err := repo.NewSourceStreamRepo(ctx).BindEventMatch(ctx, event.MessageID, string(rawRefs))
	if err != nil || json.Unmarshal([]byte(frozen), &refs) != nil {
		if err == nil {
			err = repo.ErrInvalidArgument
		}
		return err
	}
	var failures []error
	for _, ref := range refs {
		def, err := s.loadPlan(ctx, ref)
		if errors.Is(err, errInactivePlan) {
			if err := discardReference(ctx, event.MessageID, ref, Subscribe); err != nil {
				failures = append(failures, err)
			}
			continue
		}
		if err != nil {
			failures = append(failures, err)
			continue
		}
		task, err := s.prepareTask(ctx, event.MessageID, ref, def, event.Data, event.ReceivedAt.UnixMilli(), "", event.TopicID)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		var result ScriptResult
		if json.Unmarshal([]byte(task.Output), &result) != nil {
			failures = append(failures, repo.ErrInvalidArgument)
		} else if result.Drop && task.Status == "pending" {
			if err := repo.NewSourceStreamRepo(ctx).FinishTask(ctx, task.ID, "dropped", `{"phase":"subscription-filter","usesNATS":true}`, 0); err != nil {
				failures = append(failures, err)
			}
		}
	}
	return errors.Join(failures...)
}

func (s *Service) Deliver(ctx context.Context, id string) error {
	r := repo.NewSourceStreamRepo(ctx)
	task, err := r.Task(ctx, id)
	if err != nil {
		return err
	}
	if task.Model != string(Subscribe) {
		return repo.ErrInvalidArgument
	}
	if task.Status == "dispatching" {
		// A previous process may have sent the operation before it crashed.
		// Never automatically repeat a side-effecting device command.
		if err := r.FinishTask(ctx, id, "result-unknown", `{"phase":"native-operation","error":"SourceStream.resultUnknown","operationRepeated":false}`, 0); err != nil {
			return err
		}
		return ErrUnknownResult
	}
	if task.Status != "pending" {
		if task.Status == "result-unknown" {
			return ErrUnknownResult
		}
		if task.Status == "failed" {
			return errors.New("SourceStream.protocolFailed")
		}
		return nil
	}
	ref := ExecutionRef{SourceID: task.SourceID, StreamID: task.StreamID, VersionID: task.VersionID, SourceRevision: task.SourceRevision}
	def, err := s.loadPlan(ctx, ref)
	if errors.Is(err, errInactivePlan) {
		return r.DiscardQueuedExecution(ctx, repo.StreamRun{
			ID: id, SourceID: ref.SourceID, StreamID: ref.StreamID, VersionID: ref.VersionID,
			Model: string(Subscribe), Status: "dropped", MessageID: id, CreatedAt: time.Now().UnixMilli(),
			Summary: `{"phase":"reference-validation","reason":"inactiveReference","usesNATS":true,"operationRepeated":false}`,
		})
	}
	if err != nil {
		return err
	}
	source, credential, revision, err := s.connection(ctx, task.SourceID, nil)
	if err != nil {
		return err
	}
	current, err := r.Source(ctx, task.SourceID)
	if err != nil {
		return err
	}
	if current.Revision != revision || current.ConfigRevision != task.SourceRevision {
		return repo.ErrConflict
	}
	var output ScriptResult
	if json.Unmarshal([]byte(task.Output), &output) != nil {
		return repo.ErrInvalidArgument
	}
	claimed, err := r.ClaimDelivery(ctx, task)
	if err != nil || !claimed {
		return err
	}
	started := time.Now()
	opCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	runtimeSource, err := def.EffectiveSource(source)
	if err != nil {
		return err
	}
	receipt, invokeErr := s.runtime.Invoke(opCtx, task.SourceID, runtimeSource, credential, def.NativeResourceRef, output.Data)
	status := "accepted"
	summary := map[string]any{"phase": "native-operation", "deviceExecuted": false, "usesNATS": true}
	if invokeErr != nil {
		status = "failed"
		summary["error"], summary["errorCode"] = "SourceStream.protocolFailed", "NATIVE_OPERATION_FAILED"
		diag := SourceReadDiagnostic(invokeErr)
		var native interface{ SourceError() (string, string) }
		if errors.As(invokeErr, &native) {
			code, message := native.SourceError()
			if message != "" {
				if code == "" {
					code = "SOURCE_ERROR"
				}
				diag = &RunError{Code: code, Stage: "source_operation", Message: message}
			}
		}
		if diag != nil {
			diag.Operation = "source.invoke"
			diag.SourceID = strconv.FormatInt(task.SourceID, 10)
			summary["hostError"] = diag
		}
		if errors.Is(invokeErr, ErrUnknownResult) || opCtx.Err() != nil {
			status = "result-unknown"
			invokeErr = ErrUnknownResult
			summary["error"] = ErrUnknownResult.Error()
		}
	} else if raw, err := json.Marshal(receipt); err == nil {
		summary["receipt"] = dataSummary(raw)
	}
	raw, _ := json.Marshal(summary)
	finishCtx, finishCancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer finishCancel()
	if err := r.FinishTask(finishCtx, id, status, string(raw), time.Since(started).Milliseconds()); err != nil {
		return err
	}
	return invokeErr
}
