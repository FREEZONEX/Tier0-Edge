package k3sruntime

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"backend/internal/fleetprotocol"
)

const rolloutTimeout = 105 * time.Second

var operationID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,63}$`)

type restartMarker struct {
	ID         string `json:"id"`
	ResourceID string `json:"resourceId"`
	StartedAt  int64  `json:"startedAt"`
}

func (w *workload) restartMarker() restartMarker {
	var marker restartMarker
	_ = json.Unmarshal([]byte(w.object.Spec.Template.Metadata.Annotations[restartAnnotation]), &marker)
	return marker
}

func (p *Provider) Control(ctx context.Context, req fleetprotocol.RuntimeRequest) (fleetprotocol.RuntimeOperation, error) {
	if !operationID.MatchString(req.OperationID) {
		return fleetprotocol.RuntimeOperation{}, fleetprotocol.ErrRuntimeRequest
	}
	if req.Verb != "restart" {
		return fleetprotocol.RuntimeOperation{}, ErrForbidden
	}
	item, err := p.find(ctx, req.ResourceID)
	if err != nil {
		return fleetprotocol.RuntimeOperation{}, err
	}
	if !item.detail.Restartable {
		return fleetprotocol.RuntimeOperation{}, ErrForbidden
	}

	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	if op, ok := p.operations[req.OperationID]; ok {
		if op.ResourceID != req.ResourceID {
			return fleetprotocol.RuntimeOperation{}, ErrConflict
		}
		return op, nil
	}
	for id, op := range p.operations {
		if op.State == "pending" && workloadKey(op.ResourceID) == workloadKey(req.ResourceID) {
			return fleetprotocol.RuntimeOperation{}, ErrConflict
		}
		if op.State != "pending" && now.Sub(time.UnixMilli(op.UpdatedAt)) > time.Hour {
			delete(p.operations, id)
		}
	}
	if len(p.operations) >= 1024 {
		return fleetprotocol.RuntimeOperation{}, ErrConflict
	}
	op := fleetprotocol.RuntimeOperation{
		ID: req.OperationID, ResourceID: req.ResourceID, Verb: req.Verb,
		State: "pending", UpdatedAt: now.UnixMilli(),
	}
	p.operations[op.ID] = op
	go p.runRestart(op, item.workload)
	return op, nil
}

func workloadKey(resourceID string) string {
	if index := strings.LastIndexByte(resourceID, ':'); index > 0 {
		return resourceID[:index]
	}
	return resourceID
}

func (p *Provider) runRestart(op fleetprotocol.RuntimeOperation, initial *workload) {
	ctx, cancel := context.WithTimeout(context.Background(), rolloutTimeout)
	defer cancel()
	err := p.rollout(ctx, op, initial)
	op.State = "succeeded"
	if err != nil {
		op.State = "failed"
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			err = ErrOperationTimeout
		}
		op.Error = err.Error()
	}
	op.UpdatedAt = time.Now().UnixMilli()
	p.mu.Lock()
	p.operations[op.ID] = op
	p.mu.Unlock()
}

func (p *Provider) Operation(ctx context.Context, id string) (fleetprotocol.RuntimeOperation, error) {
	p.mu.Lock()
	op, ok := p.operations[id]
	p.mu.Unlock()
	if ok {
		return op, nil
	}
	// The workload's most recent restart can be recovered across a Backend
	// restart. The Center retains its own durable history of earlier requests.
	workloads, err := p.inventory(ctx)
	if err != nil {
		return op, err
	}
	for _, w := range workloads {
		marker := w.restartMarker()
		if marker.ID != id || marker.ResourceID == "" || !w.restartable() {
			continue
		}
		op = fleetprotocol.RuntimeOperation{ID: id, ResourceID: marker.ResourceID, Verb: "restart", State: "pending", UpdatedAt: marker.StartedAt}
		if w.rolloutReady(marker) {
			op.State = "succeeded"
		} else if time.Since(time.UnixMilli(marker.StartedAt)) >= rolloutTimeout {
			op.State, op.Error = "failed", ErrOperationTimeout.Error()
		}
		return op, nil
	}
	return op, ErrNotFound
}

func (p *Provider) rollout(ctx context.Context, op fleetprotocol.RuntimeOperation, initial *workload) error {
	marker := restartMarker{ID: op.ID, ResourceID: op.ResourceID, StartedAt: op.UpdatedAt}
	encoded, err := json.Marshal(marker)
	if err != nil {
		return ErrUnavailable
	}
	w := initial
	var submitted bool
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		current := w.restartMarker()
		if current.ID == marker.ID {
			if current.ResourceID != marker.ResourceID {
				return ErrConflict
			}
			if w.rolloutReady(current) {
				return nil
			}
			submitted = true
		} else if !submitted {
			if current.ID != "" && time.Since(time.UnixMilli(current.StartedAt)) < rolloutTimeout && !w.rolloutReady(current) {
				return ErrConflict
			}
			err = p.client.patchRestart(ctx, w, string(encoded))
			if err != nil && !errors.Is(err, ErrConflict) {
				return err
			}
			submitted = err == nil
		} else {
			return ErrConflict
		}

		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-ticker.C:
			}
			item, err := p.find(ctx, op.ResourceID)
			if errors.Is(err, ErrUnavailable) {
				continue
			}
			if err != nil {
				return err
			}
			w = item.workload
			if w.object.Metadata.UID != initial.object.Metadata.UID || !item.detail.Restartable {
				return ErrConflict
			}
			break
		}
	}
}

func (c *client) patchRestart(ctx context.Context, w *workload, annotation string) error {
	meta := w.object.Metadata
	if !c.owned(meta) || !w.restartable() || meta.ResourceVersion == "" {
		return ErrForbidden
	}
	path := c.appsPath(w.kind + "s/" + meta.Name)
	patch, err := json.Marshal(map[string]any{
		"metadata": map[string]string{"resourceVersion": meta.ResourceVersion},
		"spec": map[string]any{"template": map[string]any{
			"metadata": map[string]any{"annotations": map[string]string{restartAnnotation: annotation}},
		}},
	})
	if err != nil {
		return ErrUnavailable
	}
	response, err := c.request(ctx, http.MethodPatch, path, nil, patch)
	if err != nil {
		return err
	}
	response.Body.Close()
	return nil
}

func (w *workload) rolloutReady(marker restartMarker) bool {
	replicas := w.replicas()
	status := w.object.Status
	if replicas < 1 || status.ObservedGeneration < w.object.Metadata.Generation ||
		status.UpdatedReplicas < replicas || status.ReadyReplicas < replicas {
		return false
	}
	var ready int
	for i := range w.pods {
		pod := &w.pods[i]
		if pod.Metadata.DeletionTimestamp != nil {
			continue
		}
		var podMarker restartMarker
		_ = json.Unmarshal([]byte(pod.Metadata.Annotations[restartAnnotation]), &podMarker)
		if podMarker != marker {
			return false
		}
		if pod.ready() {
			ready++
		}
	}
	return ready == replicas
}
