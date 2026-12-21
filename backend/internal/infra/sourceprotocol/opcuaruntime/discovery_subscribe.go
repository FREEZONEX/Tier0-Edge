package opcuaruntime

import (
	"context"
	"errors"
	"math"
	"net/http"
	"time"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/id"
	"github.com/gopcua/opcua/ua"
)

// UA servers may omit this capability. Match the collector's default per-subscription ceiling.
const maxDiscoveryItemsPerSubscription = 5000

type discoveryPool struct {
	sub   subscription
	count int
}

type monitoredDiscoveryPoint struct {
	point    *discoveredPoint
	pool     *discoveryPool
	handle   uint32 // client handle in Publish
	serverID uint32 // monitored item ID in DeleteMonitoredItems
}

type discoveryMonitors struct {
	watch            *watchLease
	session          session
	notify           chan *opcua.PublishNotificationData
	sampling         time.Duration
	perPool, perCall int
	pools            []*discoveryPool
	byNode           map[string]*monitoredDiscoveryPoint
	byHandle         map[uint32]*monitoredDiscoveryPoint
	nextHandle       uint32
}

// operationLimit uses the smaller positive client and server limits.
// Zero means neither side specified a limit for this operation.
func operationLimit(ctx context.Context, s session, node uint32, requested int) (int, error) {
	values, err := s.Read(ctx, &ua.ReadValueID{NodeID: ua.NewNumericNodeID(0, node), AttributeID: ua.AttributeIDValue})
	if err != nil {
		return 0, err
	}
	if len(values) != 1 || values[0] == nil {
		return 0, fail(codeProtocolFailed)
	}
	// A missing optional capability or a zero value advertises no limit.
	limit, ok := numericOf(values[0])
	if values[0].Status == ua.StatusOK && ok && limit > 0 {
		if requested > 0 {
			limit = min(limit, int64(requested))
		}
		return int(min(limit, int64(math.MaxInt))), nil
	}
	return requested, nil
}

func subscribeDiscovery(ctx context.Context, s session, body Request, approved map[string]bool, valueTypes []ua.TypeID, w http.ResponseWriter) error {
	perPool, err := operationLimit(ctx, s, id.Server_ServerCapabilities_MaxMonitoredItemsPerSubscription, maxDiscoveryItemsPerSubscription)
	if err != nil {
		return err
	}
	perCall, err := operationLimit(ctx, s, id.Server_ServerCapabilities_OperationLimits_MaxMonitoredItemsPerCall, discoveryBatchSize)
	if err != nil {
		return err
	}
	m := discoveryMonitors{
		watch:    body.watch,
		session:  s,
		notify:   make(chan *opcua.PublishNotificationData),
		sampling: time.Duration(body.Definition.OPCUA.SamplingIntervalMs) * time.Millisecond,
		perPool:  perPool,
		perCall:  perCall,
		byNode:   make(map[string]*monitoredDiscoveryPoint),
		byHandle: make(map[uint32]*monitoredDiscoveryPoint),
	}
	// OPC UA Publish can deliver initial values before CreateMonitoredItems returns.
	// Keep receiving while the writer scans or initializes another batch.
	runCtx, cancel := context.WithCancelCause(ctx)
	pending := make(chan *ua.MonitoredItemNotification, 2*maxDiscoveryRuleNodes)
	stop := make(chan struct{})
	done := make(chan struct{})
	type scanResult struct {
		points []*discoveredPoint
		err    error
	}
	scanDone := make(chan scanResult, 1)
	scanning := false
	publishing, _ := s.(discoveryPublishingController)
	go pumpDiscoveryChanges(runCtx, publishing, m.notify, pending, cancel, stop, done)
	defer func() {
		cancel(nil)
		if scanning {
			<-scanDone
		}
		closeCtx, closeCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer closeCancel()
		for _, pool := range m.pools {
			_ = pool.sub.Cancel(closeCtx)
		}
		close(stop)
		<-done
	}()
	rule := body.Discovery
	scan := func() scanResult {
		points, err := scanDiscoveryPoints(runCtx, s, body.SourceID, rule, body.PointSchema, valueTypes, approved)
		return scanResult{points: points, err: err}
	}
	first := scan()
	err = first.err
	if err == nil {
		err = m.reconcile(runCtx, first.points)
	}
	if ctx.Err() != nil {
		return nil
	}
	if cause := context.Cause(runCtx); cause != nil {
		return cause
	}
	if err != nil {
		return err
	}

	writeWatchReady(w)
	flusher, _ := w.(http.Flusher)
	interval := time.Duration(rule.IntervalMs) * time.Millisecond
	timer := time.NewTimer(interval)
	defer timer.Stop()
	write := func(point *discoveredPoint, value *ua.DataValue) error {
		line := encodeSubscribedDiscoveryEvent(point, value, body.PointSchema, "opcua:"+rule.Root)
		if len(line) > maxWireBody {
			return failWith(codeProtocolFailed, errSampleTooLarge)
		}
		if _, err := w.Write(append(line, '\n')); err != nil {
			return errStreamClosed
		}
		return nil
	}
	for err == nil && runCtx.Err() == nil {
		select {
		case <-runCtx.Done():
		case <-timer.C:
			// Keep delivering changes from the last complete scan while browsing.
			// The timer is rearmed only after the new set has been applied.
			scanning = true
			go func() { scanDone <- scan() }()
		case result := <-scanDone:
			scanning = false
			err = result.err
			if err == nil {
				err = m.reconcile(runCtx, result.points)
			}
			timer.Reset(interval)
		case change := <-pending:
			// Drain only notifications already queued. Sparse changes flush immediately
			// and a continuous burst regularly yields to cancellation and rescans.
			queued := min(len(pending), discoveryBatchSize-1)
			for {
				if entry := m.byHandle[change.ClientHandle]; entry != nil {
					err = write(entry.point, change.Value)
				}
				if err != nil || queued == 0 {
					break
				}
				change = <-pending
				queued--
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
	}
	// Withdraw the snapshot before writing offline notifications or draining the session.
	if body.watch != nil {
		body.watch.snapshot.Store(nil)
	}
	if ctx.Err() != nil || errors.Is(err, errStreamClosed) {
		return nil
	}
	if cause := context.Cause(runCtx); cause != nil {
		err = cause
		if !errors.Is(cause, errDiscoveryOverflow) {
			offline := &ua.DataValue{Status: ua.StatusBadCommunicationError, SourceTimestamp: time.Now(), EncodingMask: ua.DataValueStatusCode | ua.DataValueSourceTimestamp}
			for _, entry := range m.byNode {
				if ctx.Err() != nil || errors.Is(write(entry.point, offline), errStreamClosed) {
					return nil
				}
			}
		}
	}
	return finishWatchError(w, err)
}

var errStreamClosed = errors.New("watch response closed")
var errDiscoveryOverflow = errors.New("OPC UA notification queue overflow")

// A paused subscription still samples monitored items into their negotiated
// device queues. Only this watch's subscription IDs are ever paused.
type discoveryPublishingController interface {
	setPublishingMode(ctx context.Context, subscriptionID uint32, enabled bool) error
}

func pumpDiscoveryChanges(ctx context.Context, publishing discoveryPublishingController, notify <-chan *opcua.PublishNotificationData, pending chan<- *ua.MonitoredItemNotification, cancel context.CancelCauseFunc, stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	paused := make(map[uint32]bool)
	const resumeInterval = 250 * time.Millisecond
	check := time.NewTicker(resumeInterval)
	check.Stop() // Arm only while the device is retaining notifications.
	defer check.Stop()
	for {
		select {
		case <-stop:
			go drainNotifications(notify)
			return
		case <-check.C:
			if len(pending) <= cap(pending)/2 && ctx.Err() == nil {
				for id := range paused {
					if err := publishing.setPublishingMode(ctx, id, true); err != nil {
						cancel(failWith(codeProtocolFailed, err))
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
				cancel(fail(codeProtocolFailed))
				return
			}
			if data == nil || ctx.Err() != nil {
				continue
			}
			if data.Error != nil {
				cancel(failWith(codeProtocolFailed, data.Error))
				continue
			}
			switch notice := data.Value.(type) {
			case *ua.DataChangeNotification:
				if publishing != nil && !paused[data.SubscriptionID] && len(pending) >= 3*cap(pending)/4 {
					err := publishing.setPublishingMode(ctx, data.SubscriptionID, false)
					switch {
					case err == nil:
						if len(paused) == 0 {
							check.Reset(resumeInterval)
						}
						paused[data.SubscriptionID] = true
					case len(paused) == 0 && (errors.Is(err, ua.StatusBadServiceUnsupported) || errors.Is(err, ua.StatusBadNotSupported)):
						publishing = nil
					default:
						cancel(failWith(codeProtocolFailed, err))
						continue
					}
				}
				if err := queueDiscoveryChanges(ctx, pending, notice.MonitoredItems); err != nil {
					cancel(failWith(codeProtocolFailed, err))
				}
			case *ua.StatusChangeNotification:
				cancel(failWith(codeProtocolFailed, statusFailure(notice.Status)))
			}
		}
	}
}

// When an in-flight Publish reaches a full queue, allow the reader to drain.
// If no slot opens for a full second, stop blocking the shared publish loop.
// A server Overflow flag describes an earlier discarded sample. The delivered
// DataValue and the rest of this Publish still belong in the queue.
func queueDiscoveryChanges(ctx context.Context, pending chan<- *ua.MonitoredItemNotification, changes []*ua.MonitoredItemNotification) error {
	var timer *time.Timer
	for _, change := range changes {
		if change == nil || change.Value == nil {
			continue
		}
		select {
		case pending <- change:
			continue
		default:
		}
		if timer == nil {
			timer = time.NewTimer(time.Second)
			defer timer.Stop()
		} else {
			timer.Reset(time.Second)
		}
		select {
		case pending <- change:
		case <-timer.C:
			return errDiscoveryOverflow
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// Populate free server slots before creating another subscription. A client handle
// is never reused, so late notifications from deleted items cannot hit a new point.
func (m *discoveryMonitors) reconcile(ctx context.Context, points []*discoveredPoint) error {
	keep := make(map[string]bool, len(points))
	var additions []*discoveredPoint
	for _, point := range points {
		node := point.resource.ID
		entry := m.byNode[node]
		if entry == nil || entry.point.identity.key != point.identity.key {
			additions = append(additions, point)
			continue
		}
		entry.point = point
		keep[node] = true
	}
	removed := make(map[*discoveryPool][]uint32)
	for node, entry := range m.byNode {
		if !keep[node] {
			removed[entry.pool] = append(removed[entry.pool], entry.serverID)
			delete(m.byNode, node)
			delete(m.byHandle, entry.handle)
		}
	}
	var available []*discoveryPool
	for _, pool := range m.pools {
		ids := removed[pool]
		for len(ids) > 0 {
			count := min(len(ids), m.perCall)
			res, err := pool.sub.Unmonitor(ctx, ids[:count]...)
			if err != nil {
				return err
			}
			if res == nil || len(res.Results) != count {
				return fail(codeProtocolFailed)
			}
			for _, status := range res.Results {
				if err := statusFailure(status); err != nil {
					return err
				}
			}
			pool.count -= count
			ids = ids[count:]
		}
		if pool.count < m.perPool {
			available = append(available, pool)
		}
	}
	for len(additions) > 0 {
		if len(available) == 0 {
			sub, err := m.session.Subscribe(ctx, watchSubscriptionParameters(m.sampling), m.notify)
			if err != nil {
				return err
			}
			pool := &discoveryPool{sub: sub}
			m.pools = append(m.pools, pool)
			available = append(available, pool)
		}
		pool := available[0]
		count := min(len(additions), m.perCall, m.perPool-pool.count)
		if err := m.add(ctx, pool, additions[:count]); err != nil {
			return err
		}
		additions = additions[count:]
		if pool.count == m.perPool {
			available = available[1:]
		}
	}
	m.watch.publishDiscovery(ctx, points)
	return nil
}

func (m *discoveryMonitors) add(ctx context.Context, pool *discoveryPool, points []*discoveredPoint) error {
	reqs := make([]*ua.MonitoredItemCreateRequest, len(points))
	for i, point := range points {
		node, err := parseNodeID(metadataText(point.resource.Metadata, "nodeId"))
		if err != nil {
			return err
		}
		m.nextHandle++
		if m.nextHandle == 0 {
			return fail(codeProtocolFailed)
		}
		reqs[i] = monitorRequest(node, m.nextHandle, m.sampling)
	}
	monitorCtx, cancel := context.WithTimeout(ctx, watchInitialization)
	defer cancel()
	res, err := pool.sub.Monitor(monitorCtx, reqs...)
	if err != nil {
		return err
	}
	if res == nil || len(res.Results) != len(reqs) {
		return fail(codeProtocolFailed)
	}
	for i, result := range res.Results {
		if result == nil {
			return fail(codeProtocolFailed)
		}
		if err := statusFailure(result.StatusCode); err != nil {
			return err
		}
		if result.MonitoredItemID == 0 {
			return fail(codeProtocolFailed)
		}
		point := points[i]
		entry := &monitoredDiscoveryPoint{point: point, pool: pool, handle: reqs[i].RequestedParameters.ClientHandle, serverID: result.MonitoredItemID}
		m.byNode[point.resource.ID] = entry
		m.byHandle[entry.handle] = entry
	}
	pool.count += len(points)
	return nil
}
