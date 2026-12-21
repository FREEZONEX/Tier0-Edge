package sourcestream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"hash/fnv"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"backend/internal/repo"
	"backend/internal/streamexec"
	"github.com/zeromicro/go-zero/core/logx"
)

const deferredMQTTQueueMaxItems = 131072
const deferredMQTTQueueMaxBytes = 32 << 20
const deferredMQTTQueueLanes = 16

type deferredMQTTJob struct {
	authority                          context.Context
	streamID, versionID, inputSourceID int64
	entryID, orderKey                  string
	call                               streamexec.ProgramCall
	calls                              []streamexec.ProgramCall
	claim                              *repo.ProgramSourceSampleClaim
	point                              *pointMQTTBatch
}

func (job deferredMQTTJob) count() int {
	if len(job.calls) > 0 {
		return len(job.calls)
	}
	return 1
}

func (job deferredMQTTJob) size() int {
	size := len(job.entryID) + len(job.orderKey)
	if job.point != nil {
		size += len(job.point.alias) + len(job.point.owner) + len(job.point.ref.RolloutBindingIdentity)
		for _, key := range job.point.cold {
			size += len(key.CollectionID) + len(key.RecordID) + 16
		}
		for _, resource := range job.point.resources {
			size += len(resource)
		}
	}
	calls := job.calls
	if len(calls) == 0 {
		calls = []streamexec.ProgramCall{job.call}
	}
	for _, call := range calls {
		size += len(call.SourceID) + len(call.SourceAlias) + len(call.ResourceRef) + len(call.Kind) + len(call.Input) + len(call.Options)
	}
	return size
}

type deferredMQTTPartialError struct{ failed int }

func (e deferredMQTTPartialError) Error() string { return "SourceStream.deferredMQTTPartialFailure" }

type deferredMQTTQueue struct {
	mu              sync.Mutex
	lanes           []chan *deferredMQTTJob
	maxItems        int
	cancel          context.CancelFunc
	done            chan struct{}
	closed          bool
	pending         int
	bytes           int
	maxBytes        int
	peakItems       int
	peakBytes       int
	rejectedItems   uint64
	rejectedBytes   uint64
	rejectedClosed  uint64
	rejectedLane    uint64
	accepted        atomic.Uint64
	dropped         atomic.Uint64
	rejected        atomic.Uint64
	shutdownDropped atomic.Uint64
	capturedDrop    atomic.Uint64
	failed          atomic.Uint64
}

func newDeferredMQTTQueue(parent context.Context, maxItems, maxBytes int, send func(context.Context, deferredMQTTJob) error) *deferredMQTTQueue {
	if parent == nil || maxItems <= 0 || maxBytes <= 0 || send == nil {
		return nil
	}
	ctx, cancel := context.WithCancel(parent)
	count := min(deferredMQTTQueueLanes, maxItems)
	q := &deferredMQTTQueue{lanes: make([]chan *deferredMQTTJob, count), maxItems: maxItems, cancel: cancel, done: make(chan struct{}), maxBytes: maxBytes}
	var workers sync.WaitGroup
	for i := range q.lanes {
		q.lanes[i] = make(chan *deferredMQTTJob, maxItems)
		workers.Add(1)
		go func(lane <-chan *deferredMQTTJob) {
			defer workers.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case job := <-lane:
					if ctx.Err() != nil {
						q.dropped.Add(uint64(job.count()))
						q.shutdownDropped.Add(uint64(job.count()))
					} else if err := send(ctx, *job); err != nil {
						failed := job.count()
						var partial deferredMQTTPartialError
						if errors.As(err, &partial) && partial.failed > 0 && partial.failed <= failed {
							failed = partial.failed
						}
						q.failed.Add(uint64(failed))
					}
					q.mu.Lock()
					q.pending -= job.count()
					q.bytes -= job.size()
					q.mu.Unlock()
				}
			}
		}(q.lanes[i])
	}
	go func() {
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				q.logSummary()
			case <-ctx.Done():
				q.mu.Lock()
				q.closed = true
				q.mu.Unlock()
				workers.Wait()
				q.mu.Lock()
				for _, lane := range q.lanes {
					for len(lane) > 0 {
						job := <-lane
						q.pending -= job.count()
						q.bytes -= job.size()
						q.dropped.Add(uint64(job.count()))
						q.shutdownDropped.Add(uint64(job.count()))
					}
				}
				q.mu.Unlock()
				q.logSummary()
				close(q.done)
				return
			}
		}
	}()
	return q
}

func (q *deferredMQTTQueue) logSummary() {
	q.mu.Lock()
	pending, size := q.pending, q.bytes
	peakItems, peakBytes := q.peakItems, q.peakBytes
	rejectedItems, rejectedBytes, rejectedClosed, rejectedLane := q.rejectedItems, q.rejectedBytes, q.rejectedClosed, q.rejectedLane
	q.mu.Unlock()
	logx.Infow("Stream deferred MQTT publication summary", logx.Field("accepted", q.accepted.Load()),
		logx.Field("dropped", q.dropped.Load()), logx.Field("rejected", q.rejected.Load()), logx.Field("shutdown_dropped", q.shutdownDropped.Load()), logx.Field("capture_dropped", q.capturedDrop.Load()),
		logx.Field("failed", q.failed.Load()), logx.Field("pending", pending), logx.Field("pending_bytes", size),
		logx.Field("peak_pending", peakItems), logx.Field("peak_pending_bytes", peakBytes),
		logx.Field("rejected_item_limit", rejectedItems), logx.Field("rejected_byte_limit", rejectedBytes),
		logx.Field("rejected_closed", rejectedClosed), logx.Field("rejected_lane", rejectedLane))
}

func (q *deferredMQTTQueue) lane(job deferredMQTTJob) chan *deferredMQTTJob {
	hash := fnv.New64a()
	_, _ = hash.Write([]byte(strconv.FormatInt(job.inputSourceID, 10)))
	_, _ = hash.Write([]byte{0})
	_, _ = hash.Write([]byte(job.orderKey))
	return q.lanes[hash.Sum64()%uint64(len(q.lanes))]
}

func (q *deferredMQTTQueue) offer(job deferredMQTTJob) bool {
	return q.offerWithRejection(job, true)
}

func (q *deferredMQTTQueue) offerWithRejection(job deferredMQTTJob, recordRejection bool) bool {
	if q == nil {
		return false
	}
	size, count := job.size(), job.count()
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed || count > q.maxItems-q.pending || size > q.maxBytes-q.bytes {
		if recordRejection {
			q.dropped.Add(uint64(count))
			q.rejected.Add(uint64(count))
			switch {
			case q.closed:
				q.rejectedClosed += uint64(count)
			case count > q.maxItems-q.pending:
				q.rejectedItems += uint64(count)
			default:
				q.rejectedBytes += uint64(count)
			}
		}
		return false
	}
	job.call.Input = bytes.Clone(job.call.Input)
	job.call.Options = bytes.Clone(job.call.Options)
	if job.claim != nil {
		claim := *job.claim
		job.claim = &claim
	}
	if len(job.calls) > 0 {
		job.calls = append([]streamexec.ProgramCall(nil), job.calls...)
		for i := range job.calls {
			job.calls[i].Input = bytes.Clone(job.calls[i].Input)
			job.calls[i].Options = bytes.Clone(job.calls[i].Options)
		}
	}
	select {
	case q.lane(job) <- &job:
		q.pending += count
		q.bytes += size
		q.peakItems = max(q.peakItems, q.pending)
		q.peakBytes = max(q.peakBytes, q.bytes)
		q.accepted.Add(uint64(count))
		return true
	default:
		if recordRejection {
			q.dropped.Add(uint64(count))
			q.rejected.Add(uint64(count))
			q.rejectedLane += uint64(count)
		}
		return false
	}
}

func (s *Service) deferredMQTTQueueLocked() *deferredMQTTQueue {
	if s.deferredMQTTClosed {
		return nil
	}
	if s.deferredMQTT == nil {
		s.deferredMQTT = newDeferredMQTTQueue(context.Background(), deferredMQTTQueueMaxItems, deferredMQTTQueueMaxBytes, s.sendDeferredMQTT)
	}
	return s.deferredMQTT
}

func (s *Service) recordDeferredMQTTCaptureDrops(count int) {
	if s == nil || count <= 0 {
		return
	}
	s.deferredMQTTMu.Lock()
	q := s.deferredMQTTQueueLocked()
	if q != nil {
		q.capturedDrop.Add(uint64(count))
	}
	s.deferredMQTTMu.Unlock()
}

func (s *Service) enqueueDeferredMQTT(ctx context.Context, job deferredMQTTJob) bool {
	if s == nil || ctx == nil || ctx.Err() != nil || job.streamID <= 0 || job.versionID <= 0 || job.inputSourceID <= 0 || job.entryID == "" {
		return false
	}
	job.authority = context.WithoutCancel(ctx)
	s.deferredMQTTMu.Lock()
	defer s.deferredMQTTMu.Unlock()
	q := s.deferredMQTTQueueLocked()
	return q.offer(job)
}

func (s *Service) sendDeferredMQTT(ctx context.Context, job deferredMQTTJob) error {
	if job.authority == nil {
		return ErrForbidden
	}
	attempt, cancel := context.WithTimeout(job.authority, 10*time.Second)
	stop := context.AfterFunc(ctx, cancel)
	defer func() { stop(); cancel() }()
	if job.point != nil {
		return s.sendPointMQTT(attempt, job)
	}
	if len(job.calls) > 0 {
		return s.sendDeferredMQTTGroup(attempt, job)
	}
	started := time.Now()
	dispatch, err := s.prepareDeferredMQTTDispatch(attempt, job.streamID, job.versionID, job.inputSourceID, job.entryID, job.call)
	streamexec.ObservePhase(attempt, "deferred-mqtt-authorize", started, 1)
	if err != nil {
		return err
	}
	if err := checkControlExecution(attempt); err != nil {
		return err
	}
	attempt = context.WithValue(attempt, watchConfigRevisionKey{}, dispatch.revision)
	started = time.Now()
	result, err := s.runtime.Invoke(attempt, dispatch.sourceID, dispatch.def, dispatch.credential, dispatch.resource, dispatch.input)
	streamexec.ObservePhase(attempt, "deferred-mqtt-enqueue", started, 1)
	if err != nil {
		return err
	}
	receipt, ok := result.(map[string]any)
	if !ok || receipt["receipt"] != "accepted" {
		return ErrUnavailable
	}
	return nil
}

func (s *Service) sendDeferredMQTTGroup(ctx context.Context, job deferredMQTTJob) error {
	if job.claim == nil || len(job.calls) == 0 || job.claim.Run.StreamID != job.streamID || job.claim.Run.VersionID != job.versionID ||
		job.claim.Run.SourceID != job.inputSourceID || job.claim.Run.EntryID != job.entryID {
		return ErrForbidden
	}
	first := job.calls[0]
	inputs := make([]any, len(job.calls))
	for i, call := range job.calls {
		if call.ID <= 0 || call.Kind != "source.publish" || call.SourceID != first.SourceID || call.SourceAlias != first.SourceAlias ||
			call.ResourceRef != first.ResourceRef || len(call.Options) != 0 || len(call.Input) == 0 || len(call.Input) > streamexec.MaxProgramDataBytes {
			return streamexec.ErrSourceDenied
		}
		if job.point != nil {
			// Retain integer precision when passing the original JSON to MQTT.
			if !json.Valid(call.Input) {
				return streamexec.ErrSourceDenied
			}
			inputs[i] = call.Input
		} else if json.Unmarshal(call.Input, &inputs[i]) != nil {
			return streamexec.ErrSourceDenied
		}
	}
	failed, attempted := 0, 0
	started := time.Now()
	err := repo.WithProgramSourceDispatchFence(ctx, *job.claim, func(fenced context.Context) error {
		phaseStarted := time.Now()
		dispatch, err := s.prepareFencedDeferredMQTTDispatch(fenced, job.streamID, job.versionID, job.inputSourceID, job.entryID, first, &job.claim.Version, job.point)
		streamexec.ObservePhase(fenced, "deferred-mqtt-prepare", phaseStarted, len(inputs))
		if err != nil {
			return err
		}
		fenced = context.WithValue(fenced, watchConfigRevisionKey{}, dispatch.revision)
		phaseStarted = time.Now()
		defer streamexec.ObservePhase(fenced, "deferred-mqtt-dispatch", phaseStarted, len(inputs))
		for i, input := range inputs {
			if job.point == nil && checkControlExecution(fenced) != nil {
				failed += len(inputs) - i
				break
			}
			attempted++
			result, err := s.runtime.Invoke(fenced, dispatch.sourceID, dispatch.def, dispatch.credential, dispatch.resource, input)
			receipt, ok := result.(map[string]any)
			if err != nil || !ok || receipt["receipt"] != "accepted" {
				failed++
			}
		}
		return nil
	})
	streamexec.ObservePhase(ctx, "deferred-mqtt-group", started, len(job.calls))
	if err != nil {
		if attempted == 0 {
			return err
		}
		logx.Error("Stream deferred MQTT authority fence failed after local dispatch")
		failed += len(inputs) - attempted
	}
	if failed > 0 {
		return deferredMQTTPartialError{failed: failed}
	}
	return nil
}

func (s *Service) closeDeferredMQTT() {
	if s == nil {
		return
	}
	s.deferredMQTTMu.Lock()
	s.deferredMQTTClosed = true
	q := s.deferredMQTT
	s.deferredMQTTMu.Unlock()
	q.close()
}

func (q *deferredMQTTQueue) close() {
	if q == nil {
		return
	}
	q.mu.Lock()
	if !q.closed {
		q.closed = true
		q.cancel()
	}
	q.mu.Unlock()
	<-q.done
}
