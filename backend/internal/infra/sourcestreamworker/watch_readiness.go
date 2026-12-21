package sourcestreamworker

import (
	"context"
	"sync"
	"time"

	"backend/internal/domain/sourcestream"
	"github.com/zeromicro/go-zero/core/logx"
)

type observedWatch struct {
	ctx            context.Context
	spec           sourceWatchSpec
	state          string
	closed         bool
	interruptedAt  time.Time
	failedAttempts int
	countedFailure bool
}

// A watch attempt owns its observation. Delayed callbacks from a canceled
// attempt cannot mark a replacement subscription ready, even at the same revision.
type watchScope struct {
	sourceID int64
	key      string
}
type watchReadiness struct {
	mu      sync.RWMutex
	entries map[watchScope]*observedWatch
}

func (r *watchReadiness) begin(ctx context.Context, id int64, spec sourceWatchSpec) (func(bool), func(string)) {
	return r.beginScope(ctx, id, "program", spec)
}
func (r *watchReadiness) beginScope(ctx context.Context, id int64, key string, spec sourceWatchSpec) (func(bool), func(string)) {
	owner := watchScope{sourceID: id, key: key}
	spec.Refs = append([]string(nil), spec.Refs...)
	entry := &observedWatch{ctx: ctx, spec: spec, state: "starting"}
	r.mu.Lock()
	if r.entries == nil {
		r.entries = make(map[watchScope]*observedWatch)
	}
	if prior := r.entries[owner]; prior != nil && prior.ctx.Err() == nil && prior.spec.Revision == spec.Revision {
		entry.interruptedAt, entry.failedAttempts = prior.interruptedAt, prior.failedAttempts
	}
	r.entries[owner] = entry
	r.mu.Unlock()
	observe := func(ready bool) {
		r.mu.Lock()
		if r.entries[owner] != entry || entry.closed {
			r.mu.Unlock()
			return
		}
		lostReady := entry.state == "ready" && !ready && ctx.Err() == nil
		entry.state = "starting"
		if ready && ctx.Err() == nil {
			entry.state = "ready"
			started, failures := entry.interruptedAt, entry.failedAttempts
			entry.interruptedAt, entry.failedAttempts, entry.countedFailure = time.Time{}, 0, false
			r.mu.Unlock()
			if !started.IsZero() {
				logx.WithContext(ctx).Infow("SourceStream watch recovered", logx.Field("source_id", id),
					logx.Field("revision", spec.Revision), logx.Field("duration_ms", time.Since(started).Milliseconds()), logx.Field("failures", failures))
			}
			return
		}
		first := lostReady && entry.recordFailure()
		r.mu.Unlock()
		if first {
			logx.WithContext(ctx).Errorw("SourceStream watch interrupted", logx.Field("source_id", id), logx.Field("revision", spec.Revision))
		}
	}
	finish := func(state string) {
		r.mu.Lock()
		if r.entries[owner] != entry {
			r.mu.Unlock()
			return
		}
		first := false
		entry.closed = true
		if ctx.Err() != nil {
			delete(r.entries, owner)
		} else {
			entry.state = state
			first = state == "source-watch-failed" && entry.recordFailure()
		}
		r.mu.Unlock()
		if first {
			logx.WithContext(ctx).Errorw("SourceStream watch interrupted", logx.Field("source_id", id), logx.Field("revision", spec.Revision))
		}
	}
	return observe, finish
}

// A lost-ready callback and the return from the same attempt are one failure.
// Carry the incident across retries of this subscription until it is ready.
func (entry *observedWatch) recordFailure() bool {
	if entry.countedFailure {
		return false
	}
	entry.countedFailure = true
	entry.failedAttempts++
	if !entry.interruptedAt.IsZero() {
		return false
	}
	entry.interruptedAt = time.Now()
	return true
}

func (r *watchReadiness) state(query sourcestream.WatchQuery) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if len(query.ResourceRefs) == 0 {
		return "starting"
	}
	for _, ref := range query.ResourceRefs {
		covered := false
		failed := false
		for owner, entry := range r.entries {
			if owner.sourceID != query.SourceID || entry.ctx.Err() != nil || entry.spec.Revision != query.ConfigRevision || entry.spec.QoS < query.QoS || entry.spec.AcquisitionKey != query.AcquisitionKey {
				continue
			}
			for _, watched := range entry.spec.Refs {
				if ref == watched {
					if entry.state == "ready" && !entry.closed {
						covered = true
					}
					if entry.state == "source-watch-failed" {
						failed = true
					}
				}
			}
		}
		if !covered {
			if failed {
				return "source-watch-failed"
			}
			return "starting"
		}
	}
	return "ready"
}
