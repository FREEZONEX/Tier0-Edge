// Code scaffolded by goctl. Safe to edit.
// goctl 1.10.1

package sourcestream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"backend/internal/contextx"
	"backend/internal/domain/auth"
	domain "backend/internal/domain/sourcestream"
	respx "backend/internal/httpx"
	"backend/internal/permission"
	"backend/internal/repo"
	"backend/internal/svc"
	"backend/internal/types"
)

var pointStreamSlots = make(chan struct{}, 500)

func ServeStreamPointSubscribe(w http.ResponseWriter, r *http.Request, service *svc.ServiceContext, req *types.StreamPointSubscribeReq) error {
	// go-zero only bypasses its buffering timeout writer for this exact Accept header.
	if r.Method != http.MethodPost || r.Header.Get("Accept") != "text/event-stream" ||
		len(r.Header.Values("Last-Event-ID")) > 0 || len(r.Header.Values("X-Fleet-Node-Id")) > 0 {
		return apiError(repo.ErrInvalidArgument)
	}
	app := service.App
	if app == nil || app.SourceStream == nil || app.Auth == nil || app.Permission == nil {
		return apiError(domain.ErrUnavailable)
	}
	ctx := r.Context()
	subject, ok := contextx.SubjectFrom(ctx)
	if !ok || !permission.AllowsResource(subject, "uns.read") {
		return apiError(domain.ErrForbidden)
	}
	if app.Audit != nil {
		app.Audit.Suppress(ctx)
	}
	select {
	case pointStreamSlots <- struct{}{}:
		defer func() { <-pointStreamSlots }()
	default:
		w.Header().Set("Retry-After", "5")
		return respx.NewHTTPError(http.StatusTooManyRequests, domain.ErrUnavailable.Error())
	}
	visible, err := repo.BindStreamVisibility(ctx, repo.FleetEngineerLocalNode)
	if err != nil {
		return apiError(err)
	}
	sub, err := app.SourceStream.SubscribePointValues(visible, req.StreamId, req.ActiveVersion, req.EntryId, req.Keys)
	if err != nil {
		return apiError(err)
	}
	// SessionAuth watches revocation. Reload role and Stream access on heartbeat
	// without using the visibility snapshot bound when this request started.
	recheck := func() error {
		check, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		current, err := app.Auth.AuthenticateRequest(r.WithContext(check))
		if err != nil {
			return err
		}
		if current.UserID != subject.UserID || !permission.AllowsResource(current, "uns.read") {
			return domain.ErrForbidden
		}
		allowed, _, err := app.Permission.Allow(check, current, "api", r.Method, r.URL.Path)
		if err != nil {
			return err
		}
		if !allowed {
			return domain.ErrForbidden
		}
		allowed, err = repo.StreamAccessAllowed(check, current.UserID, repo.FleetEngineerLocalNode, req.StreamId)
		if err != nil {
			return err
		}
		if !allowed {
			return domain.ErrForbidden
		}
		return sub.Validate(check)
	}
	return sendPointEvents(ctx, w, sub, recheck)
}

func sendPointEvents(ctx context.Context, w http.ResponseWriter, sub *domain.PointSubscription, recheck func() error) error {
	controller := http.NewResponseController(w)
	if controller.SetWriteDeadline(time.Now().Add(30*time.Second)) != nil {
		return apiError(domain.ErrUnavailable)
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	frame := func(event string, data any) bool {
		raw, err := json.Marshal(data)
		if err != nil || ctx.Err() != nil || controller.SetWriteDeadline(time.Now().Add(30*time.Second)) != nil {
			return false
		}
		_, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, raw)
		return err == nil && controller.Flush() == nil
	}
	reset := func(reason string, retryable bool) {
		frame("reset", map[string]any{"reason": reason, "retryable": retryable})
	}
	heartbeat := time.Now().Add(10 * time.Second)
	expires := time.Now().Add(15 * time.Minute)
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for ctx.Err() == nil {
		now := time.Now()
		if !now.Before(expires) {
			reset("STREAM_EXPIRED", true)
			return nil
		}
		if !now.Before(heartbeat) {
			if err := recheck(); err != nil {
				switch {
				case errors.Is(err, domain.ErrForbidden), auth.IsUnauthorized(err):
					reset("AUTHORIZATION_LOST", false)
				case errors.Is(err, repo.ErrConflict), errors.Is(err, repo.ErrNotFound):
					reset("SUBSCRIPTION_CHANGED", false)
				default:
					reset("AUTHORIZATION_UNAVAILABLE", true)
				}
				return nil
			}
			heartbeat = time.Now().Add(10 * time.Second)
			if !frame("heartbeat", map[string]int64{"at": time.Now().UnixMilli()}) {
				return nil
			}
		}
		list, snapshot := sub.Drain()
		if snapshot || len(list) > 0 {
			event := "change"
			if snapshot {
				event = "snapshot"
			}
			if !frame(event, map[string]any{"list": list}) {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
	return nil
}
