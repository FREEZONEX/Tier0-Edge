package samplestream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type AuthorizeFunc func(context.Context, Definition) error

type StreamHandler struct {
	Hub                      *Hub
	Registry                 *Registry
	Authorize                AuthorizeFunc
	AuthorizationUnavailable func(error) bool
	AcceptSample             func(context.Context, Sample) (bool, error)
	Reject                   func(http.ResponseWriter, *http.Request, int, error)
	Slots                    chan struct{}
	Heartbeat                time.Duration
	ReauthorizeEvery         time.Duration
	Lifetime                 time.Duration
	WriteTimeout             time.Duration
	FreshnessWindow          time.Duration
	Throttle                 time.Duration
}

type SampleFrame struct {
	Point
	Data        json.RawMessage `json:"data"`
	Time        int64           `json:"time"`
	ReceivedAt  int64           `json:"receivedAt"`
	Quality     string          `json:"quality"`
	Freshness   string          `json:"freshness"`
	StreamEpoch string          `json:"streamEpoch"`
	Sequence    string          `json:"sequence"`
}

func sampleFrame(sample Sample, window time.Duration, now time.Time) SampleFrame {
	freshness := "unknown"
	if age := now.Sub(time.UnixMilli(sample.ReceivedAt)); window > 0 && age >= 0 {
		freshness = "fresh"
		if age > window {
			freshness = "stale"
		}
	}
	return SampleFrame{Point: sample.Point, Data: sample.Data, Time: sample.Time, ReceivedAt: sample.ReceivedAt, Quality: sample.Quality, Freshness: freshness, StreamEpoch: sample.StreamEpoch, Sequence: strconv.FormatUint(sample.Sequence, 10)}
}

func AcceptsEventStream(headers http.Header) bool {
	for _, value := range headers.Values("Accept") {
		for _, part := range strings.Split(value, ",") {
			mediaType, params, err := mime.ParseMediaType(strings.TrimSpace(part))
			if err != nil || mediaType != "text/event-stream" {
				continue
			}
			if q, ok := params["q"]; ok {
				weight, err := strconv.ParseFloat(q, 64)
				if err != nil || !(weight > 0 && weight <= 1) {
					continue
				}
			}
			return true
		}
	}
	return false
}

func (h *StreamHandler) Serve(w http.ResponseWriter, req *http.Request, owner, id string, includeSnapshot bool) {
	reject := func(status int, err error) {
		if h.Reject != nil {
			h.Reject(w, req, status, err)
			return
		}
		http.Error(w, http.StatusText(status), status)
	}
	if h.Hub == nil || h.Registry == nil || h.Authorize == nil || h.Heartbeat <= 0 || h.ReauthorizeEvery <= 0 || h.Lifetime <= 0 || h.WriteTimeout <= 0 || h.Throttle < 0 {
		reject(http.StatusServiceUnavailable, ErrInvalid)
		return
	}
	if req.Method != http.MethodGet || !AcceptsEventStream(req.Header) {
		reject(http.StatusBadRequest, ErrInvalid)
		return
	}
	if h.Slots != nil {
		select {
		case h.Slots <- struct{}{}:
			defer func() { <-h.Slots }()
		default:
			reject(http.StatusTooManyRequests, ErrCapacity)
			return
		}
	}
	definition, err := h.Registry.Get(owner, id)
	if err != nil {
		reject(http.StatusNotFound, err)
		return
	}
	if err = h.Authorize(req.Context(), definition); err != nil {
		reject(http.StatusForbidden, err)
		return
	}
	opened, session, changed, release, err := h.Registry.openDynamic(owner, id)
	if err != nil {
		if errors.Is(err, ErrConflict) {
			reject(http.StatusConflict, err)
		} else {
			reject(http.StatusBadRequest, err)
		}
		return
	}
	defer release()
	if definition.Version != opened.Version {
		reject(http.StatusConflict, ErrConflict)
		return
	}
	points := make([]Point, len(opened.RecordIDs))
	allowed := make(map[Point]struct{}, len(opened.RecordIDs))
	for i, record := range opened.RecordIDs {
		points[i] = Point{CollectionID: opened.CollectionID, RecordID: record}
		allowed[points[i]] = struct{}{}
	}
	sub, snapshot, err := h.Hub.Subscribe(points)
	if err != nil {
		reject(http.StatusServiceUnavailable, err)
		return
	}
	defer sub.Close()
	controller := http.NewResponseController(w)
	if err := controller.SetWriteDeadline(time.Now().Add(h.WriteTimeout)); err != nil {
		reject(http.StatusServiceUnavailable, err)
		return
	}
	select {
	case <-changed:
		reject(http.StatusConflict, ErrConflict)
		return
	default:
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	reset := func(reason string, retryable bool) {
		if req.Context().Err() != nil || controller.SetWriteDeadline(time.Now().Add(h.WriteTimeout)) != nil {
			return
		}
		raw, _ := json.Marshal(struct {
			Reason    string `json:"reason"`
			Retryable bool   `json:"retryable"`
		}{Reason: reason, Retryable: retryable})
		if _, err := fmt.Fprintf(w, "event: reset\ndata: %s\n\n", raw); err == nil {
			_ = controller.Flush()
		}
	}
	frame := func(event string, point *Point, data any) error {
		raw, err := json.Marshal(data)
		if err != nil {
			return err
		}
		err = h.Registry.writeDynamic(owner, id, opened.Version, session, func() error {
			if err := controller.SetWriteDeadline(time.Now().Add(h.WriteTimeout)); err != nil {
				return err
			}
			if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, raw); err != nil {
				return err
			}
			return controller.Flush()
		})
		if errors.Is(err, ErrNotFound) {
			reset("SUBSCRIPTION_CHANGED", false)
		}
		return err
	}
	frameBatch := func(samples []Sample) error {
		var body bytes.Buffer
		for _, sample := range samples {
			raw, err := json.Marshal(sampleFrame(sample, h.FreshnessWindow, time.Now()))
			if err != nil {
				return err
			}
			if _, err := fmt.Fprintf(&body, "event: change\ndata: %s\n\n", raw); err != nil {
				return err
			}
		}
		err := h.Registry.writeDynamic(owner, id, opened.Version, session, func() error {
			if err := controller.SetWriteDeadline(time.Now().Add(h.WriteTimeout)); err != nil {
				return err
			}
			if _, err := w.Write(body.Bytes()); err != nil {
				return err
			}
			return controller.Flush()
		})
		if errors.Is(err, ErrNotFound) {
			reset("SUBSCRIPTION_CHANGED", false)
		}
		return err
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
		if err := h.Authorize(req.Context(), opened); err != nil {
			authorizationFailed(err)
			return false
		}
		lastAuth = time.Now()
		return true
	}
	checkAuth := func() bool {
		return time.Since(lastAuth) < h.ReauthorizeEvery || reauthorize()
	}
	sendSnapshots := func(points []Point, snapshot map[Point]Sample) error {
		for _, point := range points {
			if !checkAuth() {
				return ErrClosed
			}
			sample, ok := snapshot[point]
			if ok && h.AcceptSample != nil {
				var err error
				ok, err = h.AcceptSample(req.Context(), sample)
				if err != nil {
					authorizationFailed(err)
					return ErrClosed
				}
			}
			if ok {
				payload := struct {
					State string `json:"state"`
					SampleFrame
				}{State: "present", SampleFrame: sampleFrame(sample, h.FreshnessWindow, time.Now())}
				if err := frame("snapshot", &point, payload); err != nil {
					return err
				}
			} else {
				payload := struct {
					Point
					State     string `json:"state"`
					Freshness string `json:"freshness"`
				}{Point: point, State: "missing", Freshness: "unknown"}
				if err := frame("snapshot", &point, payload); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if includeSnapshot {
		if err := sendSnapshots(points, snapshot); err != nil && !errors.Is(err, ErrConflict) {
			return
		}
	} else if controller.Flush() != nil {
		return
	}
	heartbeat := time.NewTicker(h.Heartbeat)
	defer heartbeat.Stop()
	auth := time.NewTicker(h.ReauthorizeEvery)
	defer auth.Stop()
	lifetime := time.NewTimer(h.Lifetime)
	defer lifetime.Stop()
	var batchTimer *time.Timer
	var batchTick <-chan time.Time
	notify := sub.Notify()
	defer func() {
		if batchTimer != nil {
			batchTimer.Stop()
		}
	}()
	for {
		select {
		case <-req.Context().Done():
			return
		case <-changed:
			current, nextChanged, err := h.Registry.refreshDynamic(owner, id, session)
			if err != nil {
				reset("SUBSCRIPTION_CHANGED", false)
				return
			}
			if err := h.Authorize(req.Context(), current); err != nil {
				authorizationFailed(err)
				return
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
				return
			}
			opened, changed, allowed = current, nextChanged, nextAllowed
			lastAuth = time.Now()
			if includeSnapshot {
				if err := sendSnapshots(added, nextSnapshot); err != nil && !errors.Is(err, ErrConflict) {
					return
				}
			}
		case <-lifetime.C:
			reset("STREAM_EXPIRED", true)
			return
		case <-auth.C:
			if !reauthorize() {
				return
			}
		case <-heartbeat.C:
			if !checkAuth() {
				return
			}
			if err := frame("heartbeat", nil, map[string]int64{"at": time.Now().UnixMilli()}); err != nil {
				if errors.Is(err, ErrConflict) {
					continue
				}
				return
			}
		case <-notify:
			if batchTimer == nil {
				batchTimer = time.NewTimer(h.Throttle)
			} else {
				batchTimer.Reset(h.Throttle)
			}
			batchTick, notify = batchTimer.C, nil
		case <-batchTick:
			batchTick, notify = nil, sub.Notify()
			changes, err := sub.Drain()
			if err != nil {
				return
			}
			acceptedSamples := changes[:0]
			for _, sample := range changes {
				if !checkAuth() {
					return
				}
				if _, ok := allowed[sample.Point]; !ok {
					return
				}
				if h.AcceptSample != nil {
					accepted, err := h.AcceptSample(req.Context(), sample)
					if err != nil {
						authorizationFailed(err)
						return
					}
					if !accepted {
						continue
					}
				}
				acceptedSamples = append(acceptedSamples, sample)
			}
			if h.AcceptSample != nil {
				valid := acceptedSamples[:0]
				for _, sample := range acceptedSamples {
					ok, err := h.AcceptSample(req.Context(), sample)
					if err != nil {
						authorizationFailed(err)
						return
					}
					if ok {
						valid = append(valid, sample)
					}
				}
				acceptedSamples = valid
			}
			if len(acceptedSamples) > 0 {
				if err := frameBatch(acceptedSamples); err != nil {
					if errors.Is(err, ErrConflict) {
						continue
					}
					return
				}
			}
		}
	}
}
