package opcuaruntime

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"time"

	"backend/internal/domain/sourcestream"
	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/id"
	"github.com/gopcua/opcua/ua"
	"github.com/zeromicro/go-zero/core/logx"
)

// Timing and queue limits mirror the Node adapter's watch constants.
const (
	watchInitialization = 10 * time.Second
	maxPendingEvents    = 1000
	maxPendingBytes     = 64 << 20
	monitoredQueueSize  = 32768
)

type watchRevisedTiming struct {
	sampled                  int
	samplingMin, samplingMax float64
	queueMin, queueMax       uint32
}

func (t *watchRevisedTiming) observe(result *ua.MonitoredItemCreateResult) {
	if result == nil {
		return
	}
	if interval := result.RevisedSamplingInterval; interval > 0 {
		if t.sampled == 0 || interval < t.samplingMin {
			t.samplingMin = interval
		}
		if t.sampled == 0 || interval > t.samplingMax {
			t.samplingMax = interval
		}
		t.sampled++
	}
	if queue := result.RevisedQueueSize; queue > 0 {
		if t.queueMin == 0 || queue < t.queueMin {
			t.queueMin = queue
		}
		if queue > t.queueMax {
			t.queueMax = queue
		}
	}
}

func logWatchSubscription(sourceID int64, params *opcua.SubscriptionParameters, sub subscription) {
	fields := []logx.LogField{
		logx.Field("sourceId", sourceID),
		logx.Field("requestedIntervalMs", params.Interval.Milliseconds()),
		logx.Field("maxNotificationsPerPublish", params.MaxNotificationsPerPublish),
	}
	if timed, ok := sub.(interface{ RevisedPublishingInterval() time.Duration }); ok {
		fields = append(fields, logx.Field("revisedIntervalMs", timed.RevisedPublishingInterval().Milliseconds()))
	}
	logx.Infow("OPC UA watch subscription opened", fields...)
}

// watch streams value changes of the Source's nodes as ndjson. It writes the
// response head itself once every monitored item is initialized. Until then a
// failure is returned so the caller still owns the response; after the head a
// mid-stream failure ends the body with one {"error":...} line and nil is
// returned, the way server.mjs swallowed errors its headers could no longer
// carry. A canceled request ends the stream without an error line.
func watch(ctx context.Context, s session, definition *sourcestream.SourceDefinition, body Request, w http.ResponseWriter) error {
	if definition == nil || definition.OPCUA == nil || len(definition.OPCUA.NodeIDs) == 0 {
		return fail(codeProtocolFailed)
	}
	namespaces, err := s.NamespaceArray(ctx)
	if err != nil {
		return failWith(codeProtocolFailed, err)
	}
	config := definition.OPCUA
	perSubscription, err := operationLimit(ctx, s, id.Server_ServerCapabilities_MaxMonitoredItemsPerSubscription, 0)
	if err != nil {
		return failWith(codeProtocolFailed, err)
	}
	if perSubscription == 0 {
		perSubscription = maxDiscoveryItemsPerSubscription
	}
	publishing, _ := s.(discoveryPublishingController)
	s = &metadataReadSession{session: s}
	sampling := time.Duration(config.SamplingIntervalMs) * time.Millisecond
	typed := body.PointSchema == true
	var resolve typeResolver
	if typed {
		resolve = newTypeResolver(s)
	}

	notify := make(chan *opcua.PublishNotificationData)
	params := bulkWatchSubscriptionParameters(sampling, len(config.NodeIDs))
	sub, params, err := subscribeWatch(ctx, s, params, sampling, notify)
	if err != nil {
		return failWith(codeProtocolFailed, err)
	}
	logWatchSubscription(body.SourceID, params, sub)
	// The subscription is always terminated, even on a canceled request, and
	// the notification channel keeps a reader until the termination settled:
	// gopcua's publish loop blocks on the channel.
	state := &watchState{wake: make(chan struct{}, 1), failed: make(chan struct{}), byHandle: map[uint32]*watchItem{},
		pendingLimit: max(maxPendingEvents, 32*len(config.NodeIDs))}
	subscriptions := []subscription{sub}
	pumpStop := make(chan struct{})
	pumpDone := make(chan struct{})
	go pumpNotifications(ctx, publishing, notify, state, pumpStop, pumpDone)
	defer func() {
		for _, opened := range subscriptions {
			terminateSubscription(ctx, opened)
		}
		close(pumpStop)
		<-pumpDone
	}()

	// The SDK bounds each metadata request separately. Bound each monitor
	// request as well, without timing an entire folder's initialization.
	initTimeout := max(watchInitialization, time.Duration(config.RequestTimeoutMs)*time.Millisecond)
	monitorCtx, cancelMonitor := context.WithCancel(ctx)
	defer cancelMonitor()
	stopFailureWatch := make(chan struct{})
	defer close(stopFailureWatch)
	go func() {
		select {
		case <-state.failed:
		case <-stopFailureWatch:
		}
		cancelMonitor()
	}()

	type preparedItem struct {
		nodeID *ua.NodeID
		item   *watchItem
	}
	prepared := make([]preparedItem, 0, len(config.NodeIDs))
	for _, id := range config.NodeIDs {
		if ctx.Err() != nil {
			return fail(codeProtocolFailed)
		}
		if err := state.err(); err != nil {
			return err
		}
		nodeID, err := parseNodeID(id)
		if err != nil {
			return failWith(codeProtocolFailed, err)
		}
		nodeID, err = fixedNodeID(nodeID, namespaces, body)
		if err != nil {
			return err
		}
		resource, err := describe(monitorCtx, s, nodeID, namespaces, resolve)
		if err != nil {
			if initErr := state.err(); initErr != nil {
				return initErr
			}
			if ctx.Err() != nil {
				return fail(codeProtocolFailed)
			}
			return failWith(codeProtocolFailed, err)
		}
		if !hasModel(resource.Models, sourcestream.Publish) {
			continue
		}
		if typed && !hasSampleSchema(resource.Metadata) {
			return fail(codeProtocolFailed)
		}
		var identity *pointIdentityResult
		if body.PointIdentity {
			identity = pointIdentity(body.SourceID, resource)
		}
		// The pump dispatches by client handle, so the item must be known
		// before the monitor request can deliver its first value.
		item := &watchItem{resource: resource, identity: identity, typed: typed}
		if body.NamespaceURIs != nil {
			item.resource.ID = "opcua:" + id
		}
		prepared = append(prepared, preparedItem{nodeID: nodeID, item: item})
	}
	if len(prepared) >= 1000 && perSubscription > 100 {
		fixed := true
		for _, entry := range prepared {
			if !fixedSizeNumericPoint(entry.item.resource) {
				fixed = false
				break
			}
		}
		if modifier, ok := sub.(interface {
			modify(context.Context, opcua.SubscriptionParameters) error
		}); fixed && ok {
			candidate := *params
			candidate.MaxNotificationsPerPublish = uint32(min(1000, perSubscription))
			modifyCtx, cancel := context.WithTimeout(monitorCtx, initTimeout)
			err := modifier.modify(modifyCtx, candidate)
			cancel()
			if err == nil {
				params = &candidate
			} else if !errors.Is(err, ua.StatusBadServiceUnsupported) && !errors.Is(err, ua.StatusBadNotSupported) && !errors.Is(err, ua.StatusBadNotImplemented) && !errors.Is(err, ua.StatusBadOutOfRange) && !errors.Is(err, ua.StatusBadInvalidArgument) {
				return failWith(codeProtocolFailed, err)
			}
		}
	}
	perCall, err := operationLimit(monitorCtx, s, id.Server_ServerCapabilities_OperationLimits_MaxMonitoredItemsPerCall, discoveryBatchSize)
	if err != nil {
		return failWith(codeProtocolFailed, err)
	}
	timing := watchRevisedTiming{}
	for offset := 0; offset < len(prepared); {
		if offset > 0 && offset%perSubscription == 0 {
			sub, params, err = subscribeWatch(monitorCtx, s, params, sampling, notify)
			if err != nil {
				return failWith(codeProtocolFailed, err)
			}
			subscriptions = append(subscriptions, sub)
			logWatchSubscription(body.SourceID, params, sub)
		}
		count := min(len(prepared)-offset, perCall, perSubscription-offset%perSubscription)
		requests := make([]*ua.MonitoredItemCreateRequest, count)
		for i := range requests {
			entry := prepared[offset+i]
			handle := uint32(offset + i + 1)
			state.register(handle, entry.item)
			requests[i] = monitorRequest(entry.nodeID, handle, sampling)
		}
		itemCtx, cancelItem := context.WithTimeout(monitorCtx, initTimeout)
		response, err := sub.Monitor(itemCtx, requests...)
		cancelItem()
		if err != nil {
			if initErr := state.err(); initErr != nil {
				return initErr
			}
			return failWith(codeProtocolFailed, err)
		}
		if response == nil || len(response.Results) != count {
			return fail(codeProtocolFailed)
		}
		for _, result := range response.Results {
			timing.observe(result)
			if result == nil || result.StatusCode != ua.StatusOK {
				if result == nil {
					return fail(codeProtocolFailed)
				}
				return failWith(codeProtocolFailed, statusFailure(result.StatusCode))
			}
		}
		offset += count
	}
	if len(state.byHandle) == 0 {
		return fail(codeProtocolFailed)
	}
	logx.Infow("OPC UA watch timing negotiated",
		logx.Field("sourceId", body.SourceID),
		logx.Field("preparedPoints", len(prepared)),
		logx.Field("requestedSamplingMs", sampling.Milliseconds()),
		logx.Field("revisedSamplingItems", timing.sampled),
		logx.Field("revisedSamplingMinMs", int64(timing.samplingMin)),
		logx.Field("revisedSamplingMaxMs", int64(timing.samplingMax)),
		logx.Field("revisedQueueMin", timing.queueMin),
		logx.Field("revisedQueueMax", timing.queueMax),
	)
	if ctx.Err() != nil {
		return fail(codeProtocolFailed)
	}
	if err := state.beginSending(); err != nil {
		return err
	}

	writeWatchReady(w)

	const flushThreshold = 32 * 1024
	buffer := bufio.NewWriterSize(w, 2*flushThreshold)
	flush := func() error {
		if err := buffer.Flush(); err != nil {
			return err
		}
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		return nil
	}
	for ctx.Err() == nil {
		if err := state.err(); err != nil {
			if flush() != nil {
				return nil
			}
			return finishWatchError(w, err)
		}
		line, ok := state.nextBatch(watchBatchSize, maxWireBody)
		if !ok {
			if buffer.Buffered() > 0 && flush() != nil {
				return nil
			}
			select {
			case <-ctx.Done():
				return nil
			case <-state.wake:
			}
			continue
		}
		if len(line) > maxWireBody {
			state.fail(watchLocalFailure(sourcestream.OPCUAWatchEventTooLarge))
			continue
		}
		if _, err := buffer.Write(append(line, '\n')); err != nil {
			return nil
		}
		if (buffer.Buffered() >= flushThreshold || len(line) >= flushThreshold) && flush() != nil {
			return nil
		}
	}
	if buffer.Buffered() > 0 {
		_ = flush()
	}
	return nil
}

func fixedSizeNumericPoint(resource *sourcestream.NativeResource) bool {
	if resource == nil || resource.Metadata["valueRank"] != int32(-1) {
		return false
	}
	text, _ := resource.Metadata["dataType"].(string)
	typeID, err := parseNodeID(text)
	if err != nil || typeID == nil || typeID.Namespace() != 0 || !isNumericNodeID(typeID) {
		return false
	}
	switch ua.TypeID(typeID.IntID()) {
	case ua.TypeIDBoolean, ua.TypeIDSByte, ua.TypeIDByte, ua.TypeIDInt16, ua.TypeIDUint16,
		ua.TypeIDInt32, ua.TypeIDUint32, ua.TypeIDInt64, ua.TypeIDUint64, ua.TypeIDFloat, ua.TypeIDDouble:
		return true
	default:
		return false
	}
}

func bulkWatchSubscriptionParameters(sampling time.Duration, points int) *opcua.SubscriptionParameters {
	params := watchSubscriptionParameters(sampling)
	if points < 1000 || sampling <= 250*time.Millisecond {
		return params
	}
	interval := max(250*time.Millisecond, sampling/4)
	ratio := uint32((sampling + interval - 1) / interval)
	params.Interval = interval
	params.LifetimeCount *= ratio
	params.MaxKeepAliveCount *= ratio
	return params
}

func subscribeWatch(ctx context.Context, s session, params *opcua.SubscriptionParameters, sampling time.Duration, notify chan<- *opcua.PublishNotificationData) (subscription, *opcua.SubscriptionParameters, error) {
	sub, err := s.Subscribe(ctx, params, notify)
	if err == nil || params.Interval >= sampling || !(errors.Is(err, ua.StatusBadServiceUnsupported) || errors.Is(err, ua.StatusBadNotSupported) || errors.Is(err, ua.StatusBadNotImplemented) || errors.Is(err, ua.StatusBadOutOfRange) || errors.Is(err, ua.StatusBadInvalidArgument)) {
		return sub, params, err
	}
	fallback := *params
	fallback.Interval = sampling
	fallback.LifetimeCount = 100
	fallback.MaxKeepAliveCount = 10
	sub, err = s.Subscribe(ctx, &fallback, notify)
	return sub, &fallback, err
}

func watchSubscriptionParameters(sampling time.Duration) *opcua.SubscriptionParameters {
	return &opcua.SubscriptionParameters{
		Interval:                   sampling,
		LifetimeCount:              100,
		MaxKeepAliveCount:          10,
		MaxNotificationsPerPublish: 100,
		Priority:                   1,
	}
}

func writeWatchReady(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Tier0-Watch-Ready", "1")
	w.Header().Set("X-Tier0-Watch-Batch", strconv.Itoa(watchBatchSize))
	w.WriteHeader(http.StatusOK)
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}

// maxWireBody is MAX_BODY of server.mjs: a watch line beyond it fails the
// stream instead of starving the consumer.
const maxWireBody = 1024 * 1024

// watchBatchSize bounds one encoded array. The runtime takes whatever is
// already queued, so batching adds no timer or latency to sparse traffic.
const watchBatchSize = 256

// watchItem carries what one monitored value needs to become an event.
type watchItem struct {
	resource *sourcestream.NativeResource
	identity *pointIdentityResult
	typed    bool
}

// watchState is the pending event queue shared with the notification pump.
type watchState struct {
	mu                sync.Mutex
	wake              chan struct{}
	failed            chan struct{}
	pending           []json.RawMessage
	pendingLimit      int
	pendingBytes      int
	pendingBytesLimit int
	failure           error
	sending           bool
	byHandle          map[uint32]*watchItem
}

func (state *watchState) byteLimit() int {
	if state.pendingBytesLimit > 0 {
		return state.pendingBytesLimit
	}
	return maxPendingBytes
}

func (state *watchState) register(handle uint32, item *watchItem) {
	state.mu.Lock()
	defer state.mu.Unlock()
	state.byHandle[handle] = item
}

func watchLocalFailure(code string) error {
	return sourcestream.WithNativeError(errors.New(code), &sourcestream.NativeErrorDetail{Code: code, Message: code})
}

// fail records the watch failure once and wakes the sender.
func (state *watchState) fail(cause error) {
	state.mu.Lock()
	if state.failure == nil {
		if cause == nil {
			state.failure = fail(codeProtocolFailed)
		} else {
			state.failure = failWith(codeProtocolFailed, cause)
		}
		select {
		case <-state.failed:
		default:
			close(state.failed)
		}
	}
	state.mu.Unlock()
	select {
	case state.wake <- struct{}{}:
	default:
	}
}

func (state *watchState) beginSending() error {
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.failure != nil {
		return state.failure
	}
	state.sending = true
	return nil
}

func (state *watchState) err() error {
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.failure
}

func (state *watchState) pendingCount() int {
	state.mu.Lock()
	defer state.mu.Unlock()
	return len(state.pending)
}

func (state *watchState) pendingStats() (int, int) {
	state.mu.Lock()
	defer state.mu.Unlock()
	return len(state.pending), state.pendingBytes
}

// next removes the oldest queued event, if any.
func (state *watchState) next() (json.RawMessage, bool) {
	state.mu.Lock()
	defer state.mu.Unlock()
	if len(state.pending) == 0 {
		return nil, false
	}
	line := state.pending[0]
	state.dropPendingLocked(1)
	return line, true
}

func (state *watchState) dropPendingLocked(n int) {
	for _, line := range state.pending[:n] {
		state.pendingBytes -= len(line)
	}
	clear(state.pending[:n])
	state.pending = state.pending[n:]
	if len(state.pending) == 0 {
		state.pending = nil
	}
}

// nextBatch removes up to limit queued events as one JSON array. Keeping the
// array on a single NDJSON line lets the worker decode a whole notification
// burst with one HTTP/JSON operation while remaining compatible with the
// previous one-object-per-line protocol.
func (state *watchState) nextBatch(limit, maxBytes int) (json.RawMessage, bool) {
	state.mu.Lock()
	defer state.mu.Unlock()
	if len(state.pending) == 0 {
		return nil, false
	}
	n := min(limit, len(state.pending))
	size := 2 + n - 1
	for i := 0; i < n; i++ {
		if i > 0 && size+len(state.pending[i]) > maxBytes {
			n = i
			break
		}
		size += len(state.pending[i])
	}
	batch := make([]byte, 0, size)
	batch = append(batch, '[')
	for i := 0; i < n; i++ {
		if i > 0 {
			batch = append(batch, ',')
		}
		batch = append(batch, state.pending[i]...)
	}
	batch = append(batch, ']')
	state.dropPendingLocked(n)
	return batch, true
}

func (state *watchState) wakeUp() {
	select {
	case state.wake <- struct{}{}:
	default:
	}
}

// pumpNotifications drains the subscription channel for as long as the watch
// runs. gopcua's publish loop blocks on this channel, so it must never be
// left unread while the subscription exists.
func pumpNotifications(ctx context.Context, publishing discoveryPublishingController, notify <-chan *opcua.PublishNotificationData, state *watchState, stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	paused := make(map[uint32]bool)
	check := time.NewTicker(250 * time.Millisecond)
	check.Stop()
	defer check.Stop()
	for {
		select {
		case <-stop:
			go drainNotifications(notify)
			return
		case <-check.C:
			pendingCount, pendingBytes := state.pendingStats()
			if pendingCount <= state.pendingLimit/4 && pendingBytes <= state.byteLimit()/2 && ctx.Err() == nil {
				for id := range paused {
					if err := publishing.setPublishingMode(ctx, id, true); err != nil {
						state.fail(err)
						break
					}
					delete(paused, id)
				}
				if len(paused) == 0 {
					check.Stop()
				}
			}
		case data, ok := <-notify:
			if !ok {
				return
			}
			pendingCount, pendingBytes := state.pendingStats()
			if data != nil && data.Error == nil && publishing != nil && !paused[data.SubscriptionID] &&
				(pendingCount >= state.pendingLimit/2 || pendingBytes >= 3*state.byteLimit()/4) {
				if _, ok := data.Value.(*ua.DataChangeNotification); ok {
					err := publishing.setPublishingMode(ctx, data.SubscriptionID, false)
					switch {
					case err == nil:
						if len(paused) == 0 {
							check.Reset(250 * time.Millisecond)
						}
						paused[data.SubscriptionID] = true
					case len(paused) == 0 && (errors.Is(err, ua.StatusBadServiceUnsupported) || errors.Is(err, ua.StatusBadNotSupported)):
						publishing = nil
					default:
						state.fail(err)
						continue
					}
				}
			}
			state.deliver(data)
		}
	}
}

// drainNotifications absorbs late sends until the sender gives up. Two
// seconds bound the helper; afterwards the library's own context releases it.
func drainNotifications(notify <-chan *opcua.PublishNotificationData) {
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-timer.C:
			return
		case _, ok := <-notify:
			if !ok {
				return
			}
		}
	}
}

// deliver turns one publish notification into queue pushes or a failure,
// mirroring the changed/error/terminated handlers of the Node adapter.
func (state *watchState) deliver(data *opcua.PublishNotificationData) {
	if data == nil {
		return
	}
	if data.Error != nil {
		state.fail(data.Error)
		return
	}
	switch notification := data.Value.(type) {
	case *ua.DataChangeNotification:
		for _, change := range notification.MonitoredItems {
			if change == nil {
				continue
			}
			state.mu.Lock()
			item := state.byHandle[change.ClientHandle]
			state.mu.Unlock()
			if item != nil {
				state.changed(item, change.Value)
			}
		}
	case *ua.StatusChangeNotification:
		// The server ended the subscription; failing here reproduces the
		// Node adapter's terminated handler when the request was not aborted.
		state.fail(statusFailure(notification.Status))
	default:
		// EventNotificationList and unknown payloads have no handler in the
		// Node adapter either.
	}
}

// Keep server-reported quality on each value. Only a full local queue prevents
// admitting a new notification.
func (state *watchState) changed(item *watchItem, value *ua.DataValue) {
	if value == nil {
		return
	}
	state.mu.Lock()
	if state.failure != nil {
		state.mu.Unlock()
		return
	}
	if len(state.pending) >= state.pendingLimit {
		code := sourcestream.OPCUAWatchQueueFull
		if !state.sending {
			code = sourcestream.OPCUAWatchInitQueueFull
		}
		state.mu.Unlock()
		state.fail(watchLocalFailure(code))
		return
	}
	state.mu.Unlock()
	line := encodeWatchEvent(item, value)
	// A single event must fit inside the JSON array emitted by nextBatch.
	if len(line)+2 > maxWireBody {
		state.fail(watchLocalFailure(sourcestream.OPCUAWatchEventTooLarge))
		return
	}
	state.mu.Lock()
	if state.failure != nil {
		state.mu.Unlock()
		return
	}
	if len(state.pending) >= state.pendingLimit || state.pendingBytes+len(line) > state.byteLimit() {
		code := sourcestream.OPCUAWatchQueueFull
		if !state.sending {
			code = sourcestream.OPCUAWatchInitQueueFull
		}
		state.mu.Unlock()
		state.fail(watchLocalFailure(code))
		return
	}
	state.pending = append(state.pending, line)
	state.pendingBytes += len(line)
	state.mu.Unlock()
	state.wakeUp()
}

func monitorRequest(nodeID *ua.NodeID, handle uint32, sampling time.Duration) *ua.MonitoredItemCreateRequest {
	return &ua.MonitoredItemCreateRequest{
		ItemToMonitor: &ua.ReadValueID{
			NodeID:       nodeID,
			AttributeID:  ua.AttributeIDValue,
			DataEncoding: &ua.QualifiedName{},
		},
		MonitoringMode: ua.MonitoringModeReporting,
		RequestedParameters: &ua.MonitoringParameters{
			ClientHandle:     handle,
			SamplingInterval: float64(sampling / time.Millisecond),
			DiscardOldest:    false,
			QueueSize:        monitoredQueueSize,
		},
	}
}

// encodeWatchEvent assembles one ndjson line with the key order the object
// spread produced: an optional record identity first, then the raw value and
// the quality fields, then the declared conversion, whose value replaces the
// raw one in place while its fields follow the unit.
func encodeWatchEvent(item *watchItem, value *ua.DataValue) json.RawMessage {
	if (item.typed || item.identity != nil) && isScalarInt64Point(item.resource) {
		point := &discoveredPoint{resource: item.resource, identity: item.identity}
		return encodeQualityEvent(point, value, item.typed, item.resource.ID, watchSampleTime(value))
	}
	metadata := item.resource.Metadata
	data := make([]byte, 0, 256)
	data = append(data, '{')
	if item.identity != nil {
		data = append(data, `"recordId":`...)
		data = appendJSONString(data, item.identity.recordID)
		data = append(data, `,"sampleTime":`...)
		data = strconv.AppendInt(data, watchSampleTime(value), 10)
		data = append(data, `,"nodeId":`...)
		data = appendJSONString(data, metadataText(metadata, "nodeId"))
		data = append(data, ',')
	}
	data = append(data, `"value":`...)
	converted, _ := jsonValue(value.Value).(json.RawMessage)
	good := goodDataValueStatus(value.Status)
	var extra json.RawMessage
	if item.typed {
		if !good && hasSampleSchema(metadata) {
			// The point declaration still applies to status-only notifications.
			extra = sampleExtra(item.resource, []byte("{}"))
		} else if sample, ok := declaredSample(item.resource, value.Value); ok {
			converted = bareSampleValue(metadata, sample.Value)
			extra = sample.Extra
		} else {
			extra = json.RawMessage(`{"sampleSchemaStatus":"incompatibleValue"}`)
		}
	}
	data = append(data, converted...)
	data = append(data, `,"sourceTimestamp":`...)
	data = appendWireJSON(data, wireTime(value.SourceTimestamp, value.Has(ua.DataValueSourceTimestamp)))
	data = append(data, `,"serverTimestamp":`...)
	data = appendWireJSON(data, wireTime(value.ServerTimestamp, value.Has(ua.DataValueServerTimestamp)))
	data = append(data, `,"statusCode":`...)
	data = appendJSONString(data, statusName(value.Status))
	data = append(data, `,"statusMessage":`...)
	data = appendJSONString(data, statusDescription(value.Status))
	data = append(data, `,"good":`...)
	data = strconv.AppendBool(data, good)
	data = append(data, `,"namespaceUri":`...)
	data = appendWireJSON(data, watchMetadataJSON(metadata, "namespaceUri"))
	data = append(data, `,"engineeringUnit":`...)
	data = appendWireJSON(data, watchMetadataJSON(metadata, "engineeringUnit"))
	if extra != nil {
		data = append(data, ',')
		data = append(data, sampleExtraFields(extra)...)
	}
	data = append(data, '}')
	event := watchEvent{ResourceRef: item.resource.ID, Data: json.RawMessage(data), ReceivedAt: time.Now().UnixMilli()}
	return mustJSON(event)
}

// bareSampleValue unwraps the Sample value object for scalar and array
// plans. The typedSample carries {"value":...} for those kinds, while the
// Node adapter put the bare conversion into data.value; a structure plan
// starts directly at the Sample root and passes through unchanged.
func bareSampleValue(metadata map[string]any, value json.RawMessage) json.RawMessage {
	if kind, _ := metadata["sampleKind"].(string); kind == "structure" {
		return value
	}
	const prefix = `{"value":`
	if len(value) > len(prefix)+1 && string(value[:len(prefix)]) == prefix && value[len(value)-1] == '}' {
		return value[len(prefix) : len(value)-1]
	}
	return value
}

// sampleExtraFields strips the braces a typedSample's Extra carries, so the
// declaration fields can be spliced inside the assembled event object.
func sampleExtraFields(extra json.RawMessage) json.RawMessage {
	if len(extra) >= 2 && extra[0] == '{' && extra[len(extra)-1] == '}' {
		return extra[1 : len(extra)-1]
	}
	return extra
}

// watchSampleTime mirrors (sourceTimestamp || serverTimestamp)?.getTime() ??
// Date.now(): an absent field is null in node-opcua and falls through.
func watchSampleTime(value *ua.DataValue) int64 {
	if value.Has(ua.DataValueSourceTimestamp) && !value.SourceTimestamp.IsZero() {
		return value.SourceTimestamp.UnixMilli()
	}
	if value.Has(ua.DataValueServerTimestamp) && !value.ServerTimestamp.IsZero() {
		return value.ServerTimestamp.UnixMilli()
	}
	return time.Now().UnixMilli()
}

// appendWireJSON writes a jsonValue/wireTime result: pre-encoded JSON, an
// ISO timestamp string, or a Go nil for the null node-opcua produced.
func appendWireJSON(dst []byte, value any) []byte {
	switch raw := value.(type) {
	case json.RawMessage:
		return append(dst, raw...)
	case string:
		return appendJSONString(dst, raw)
	}
	return append(dst, "null"...)
}

func metadataText(metadata map[string]any, key string) string {
	if text, ok := metadata[key].(string); ok {
		return text
	}
	return ""
}

// watchMetadataJSON returns a pre-encoded metadata entry; a missing entry stays Go
// nil so the caller emits JSON null, the way stringify emitted null for the
// absent Node property.
func watchMetadataJSON(metadata map[string]any, key string) any {
	value, ok := metadata[key]
	if !ok || value == nil {
		return nil
	}
	if raw, ok := value.(json.RawMessage); ok {
		return raw
	}
	return mustJSON(value)
}

// hasSampleSchema reports whether the type description produced a schema. A
// schema that failed to resolve is absent, matching the falsy check.
func hasSampleSchema(metadata map[string]any) bool {
	value, ok := metadata["sampleSchema"]
	if !ok || value == nil {
		return false
	}
	if raw, ok := value.(json.RawMessage); ok {
		return len(raw) > 0 && string(raw) != "null"
	}
	return true
}

// terminateSubscription mirrors terminate().catch(() => {}): the subscription
// is always deleted, even for a canceled request, with a short fresh deadline
// so cleanup is not aborted with the stream.
func terminateSubscription(ctx context.Context, sub subscription) {
	cancelCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = sub.Cancel(cancelCtx)
}

// finishWatchError ends a started stream with the error line the Node server
// wrote from its catch branch once the headers had moved.
func finishWatchError(w http.ResponseWriter, err error) error {
	failure, ok := err.(*Error)
	if !ok {
		failure = failWith(codeProtocolFailed, err)
	}
	line := mustJSON(watchErrorWire{Error: failure.Code, Diagnostic: failure.Diagnostic})
	_, _ = w.Write(append(line, '\n'))
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
	return nil
}

// watchErrorWire is the final error line of a started stream.
type watchErrorWire struct {
	Error      string                          `json:"error"`
	Diagnostic *sourcestream.NativeErrorDetail `json:"diagnostic"`
}
