package samplestream

import (
	"context"
	"time"
)

type CollectedEvent struct {
	Name string `json:"event"`
	Data any    `json:"data"`
}

type snapshotPresent struct {
	State string `json:"state"`
	SampleFrame
}

type snapshotMissing struct {
	Point
	State     string `json:"state"`
	Freshness string `json:"freshness"`
}

// Collect consumes one bounded portion of an existing Sample subscription.
// It uses the same authorization, snapshot/change frames, coalescing and reset
// semantics as Serve, then closes the connection when maxEvents, timeout,
// lifetime, cancellation or a subscription/authorization change ends the call.
func (h *StreamHandler) Collect(ctx context.Context, owner, id string, includeSnapshot bool, maxEvents int, timeout time.Duration) ([]CollectedEvent, error) {
	if h.Hub == nil || h.Registry == nil || h.Authorize == nil || maxEvents <= 0 || timeout <= 0 {
		return nil, ErrInvalid
	}
	if h.Slots != nil {
		select {
		case h.Slots <- struct{}{}:
			defer func() { <-h.Slots }()
		default:
			return nil, ErrCapacity
		}
	}
	definition, err := h.Registry.Get(owner, id)
	if err != nil {
		return nil, err
	}
	if err = h.Authorize(ctx, definition); err != nil {
		return nil, err
	}
	opened, session, changed, release, err := h.Registry.openDynamic(owner, id)
	if err != nil {
		return nil, err
	}
	defer release()
	if definition.Version != opened.Version {
		return nil, ErrConflict
	}
	points := make([]Point, len(opened.RecordIDs))
	allowed := make(map[Point]struct{}, len(opened.RecordIDs))
	for i, record := range opened.RecordIDs {
		points[i] = Point{CollectionID: opened.CollectionID, RecordID: record}
		allowed[points[i]] = struct{}{}
	}
	sub, snapshot, err := h.Hub.Subscribe(points)
	if err != nil {
		return nil, err
	}
	defer sub.Close()

	capacity := maxEvents
	if capacity > len(points)+8 {
		capacity = len(points) + 8
	}
	events := make([]CollectedEvent, 0, capacity)
	appendEvent := func(name string, data any) bool {
		if len(events) >= maxEvents {
			return false
		}
		events = append(events, CollectedEvent{Name: name, Data: data})
		return true
	}
	reset := func(reason string, retryable bool) {
		appendEvent("reset", map[string]any{"reason": reason, "retryable": retryable})
	}
	lastAuth := time.Now()
	authorizationFailed := func(err error) {
		if h.AuthorizationUnavailable != nil && h.AuthorizationUnavailable(err) {
			reset("AUTHORIZATION_UNAVAILABLE", true)
		} else {
			reset("AUTHORIZATION_LOST", false)
		}
	}
	reauthorize := func() bool {
		if err := h.Authorize(ctx, opened); err != nil {
			authorizationFailed(err)
			return false
		}
		lastAuth = time.Now()
		return true
	}
	checkAuth := func() bool {
		return h.ReauthorizeEvery <= 0 || time.Since(lastAuth) < h.ReauthorizeEvery || reauthorize()
	}
	sendSnapshots := func(targets []Point, snapshot map[Point]Sample) bool {
		for _, point := range targets {
			if len(events) >= maxEvents {
				return false
			}
			if !checkAuth() {
				return false
			}
			sample, ok := snapshot[point]
			if ok && h.AcceptSample != nil {
				accepted, err := h.AcceptSample(ctx, sample)
				if err != nil {
					authorizationFailed(err)
					return false
				}
				ok = accepted
			}
			if ok {
				if !appendEvent("snapshot", snapshotPresent{State: "present", SampleFrame: sampleFrame(sample, h.FreshnessWindow, time.Now())}) {
					return false
				}
			} else if !appendEvent("snapshot", snapshotMissing{Point: point, State: "missing", Freshness: "unknown"}) {
				return false
			}
		}
		return true
	}
	if includeSnapshot && !sendSnapshots(points, snapshot) {
		return events, nil
	}

	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	var lifetime <-chan time.Time
	if h.Lifetime > 0 {
		timer := time.NewTimer(h.Lifetime)
		defer timer.Stop()
		lifetime = timer.C
	}
	var authTick <-chan time.Time
	if h.ReauthorizeEvery > 0 {
		ticker := time.NewTicker(h.ReauthorizeEvery)
		defer ticker.Stop()
		authTick = ticker.C
	}
	throttle := h.Throttle
	if throttle < 0 {
		throttle = 0
	}
	var batchTimer *time.Timer
	var batchTick <-chan time.Time
	defer func() {
		if batchTimer != nil {
			batchTimer.Stop()
		}
	}()
	notify := sub.Notify()
	for len(events) < maxEvents {
		select {
		case <-ctx.Done():
			return events, nil
		case <-deadline.C:
			return events, nil
		case <-lifetime:
			reset("STREAM_EXPIRED", true)
			return events, nil
		case <-changed:
			current, nextChanged, err := h.Registry.refreshDynamic(owner, id, session)
			if err != nil {
				reset("SUBSCRIPTION_CHANGED", false)
				return events, nil
			}
			if err := h.Authorize(ctx, current); err != nil {
				authorizationFailed(err)
				return events, nil
			}
			nextPoints := make([]Point, len(current.RecordIDs))
			nextAllowed := make(map[Point]struct{}, len(current.RecordIDs))
			var added []Point
			for i, record := range current.RecordIDs {
				point := Point{CollectionID: current.CollectionID, RecordID: record}
				nextPoints[i] = point
				nextAllowed[point] = struct{}{}
				if _, exists := allowed[point]; !exists {
					added = append(added, point)
				}
			}
			nextSnapshot, err := sub.Replace(nextPoints)
			if err != nil {
				reset("STREAM_UNAVAILABLE", true)
				return events, nil
			}
			opened, changed, allowed = current, nextChanged, nextAllowed
			lastAuth = time.Now()
			if includeSnapshot && !sendSnapshots(added, nextSnapshot) {
				return events, nil
			}
		case <-authTick:
			if !reauthorize() {
				return events, nil
			}
		case <-notify:
			if batchTimer == nil {
				batchTimer = time.NewTimer(throttle)
			} else {
				batchTimer.Reset(throttle)
			}
			batchTick, notify = batchTimer.C, nil
		case <-batchTick:
			batchTick, notify = nil, sub.Notify()
			changes, err := sub.Drain()
			if err != nil {
				return events, nil
			}
			for _, sample := range changes {
				if len(events) >= maxEvents {
					return events, nil
				}
				if !checkAuth() {
					return events, nil
				}
				if _, ok := allowed[sample.Point]; !ok {
					return events, nil
				}
				if h.AcceptSample != nil {
					accepted, err := h.AcceptSample(ctx, sample)
					if err != nil {
						authorizationFailed(err)
						return events, nil
					}
					if !accepted {
						continue
					}
				}
				if !appendEvent("change", sampleFrame(sample, h.FreshnessWindow, time.Now())) {
					return events, nil
				}
			}
		}
	}
	return events, nil
}
