package bootstrap

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"time"

	"backend/internal/domain/auth"
	"backend/internal/domain/cluster"
	"backend/internal/domain/collectionalarm"
	"backend/internal/domain/collectionalarmcenter"
	"backend/internal/domain/unsv2"
	"backend/internal/permission"
	"backend/internal/repo"

	"github.com/zeromicro/go-zero/core/logx"
)

func (a *App) startCollectionAlarms(parent context.Context) {
	a.AlarmCenter = collectionalarmcenter.New(a.Store, a.collectionAlarmRecipient)
	a.AlarmCenter.SetConnectors(a.Connectors)
	ctx, cancel := context.WithCancel(parent)
	a.stopCollectionAlarms = cancel
	a.startLocalCollectionAlarms(ctx)
	if a.Cluster.CollaborationEnabled() {
		go a.runCollectionAlarmDelivery(ctx)
	}
}

func (a *App) startLocalCollectionAlarms(ctx context.Context) {
	forwardToCenter := a.Cluster.CollaborationEnabled()
	root := a.Config.Cluster.IdentityDir
	if root == "" {
		root = a.Config.License.LicenseDir
	}
	if root == "" {
		logx.WithContext(ctx).Error("Local acquisition alarm configuration directory unavailable")
		return
	}
	edge, err := collectionalarm.OpenWithEventDirectory(filepath.Join(root, "collection-alarms"), a.Config.Cluster.AlarmEventDirectory)
	if err != nil {
		logx.WithContext(ctx).Errorf("Local acquisition alarm configuration unavailable: %v", err)
		return
	}
	if forwardToCenter {
		if target, err := a.Cluster.CollectionAlarmTarget(); err == nil {
			if err := edge.SetTarget(target); err != nil {
				logx.WithContext(ctx).Errorf("Fleet acquisition alarm target unavailable: %v", err)
			}
		}
	}
	if err := a.SourceStream.ConfigureCollectionAlarms(a.Store.UnsDB(), edge); err != nil {
		logx.WithContext(ctx).Errorf("Local acquisition alarm observer unavailable: %v", err)
		return
	}
	a.AlarmEdge = edge
	edge.ConfigureStandalone(!forwardToCenter)
	edge.Start(ctx)
	go a.runLocalPointAlarmDelivery(ctx)
}

func (a *App) runLocalPointAlarmDelivery(ctx context.Context) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-a.AlarmEdge.LocalDeliveryReady():
		case <-timer.C:
		}
		delay := 5 * time.Minute
		pending := a.AlarmEdge.LocalPending(32)
		if len(pending) == 32 {
			delay = 0
		}
		for _, event := range pending {
			call, cancel := context.WithTimeout(ctx, 4*time.Second)
			err := a.AlarmCenter.DeliverLocal(call, event)
			cancel()
			if err == nil {
				err = a.AlarmEdge.AcknowledgeLocal(event.ID)
			}
			if err != nil {
				logx.WithContext(ctx).Errorf("Local point alarm delivery deferred: %v", err)
				delay = 5 * time.Second
				break
			}
		}
		timer.Reset(delay)
	}
}

func (a *App) runCollectionAlarmDelivery(ctx context.Context) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case <-a.AlarmEdge.DeliveryReady():
		case <-timer.C:
		}
		timer.Reset(5 * time.Minute)
		edge := a.AlarmEdge
		if !a.Cluster.CollaborationEnabled() || edge == nil || !edge.HasPending() {
			continue
		}
		// 只有待发事件才重试离线连接。确认一批后立即进入下一批。
		timer.Reset(5 * time.Second)
		target, err := a.Cluster.CollectionAlarmTarget()
		if err != nil {
			continue
		}
		if err := edge.SetTarget(target); err != nil {
			logx.WithContext(ctx).Errorf("Fleet acquisition alarm target unavailable: %v", err)
			continue
		}
		events := edge.PendingFor(target, 64)
		if len(events) == 0 {
			timer.Reset(5 * time.Minute)
			continue
		}
		accepted, err := a.sendCollectionAlarms(ctx, target, events)
		var fault *unsv2.Fault
		rejected := errors.Is(err, cluster.ErrInvalid) || errors.As(err, &fault) && fault.Code == "INVALID_REQUEST"
		if rejected && slices.ContainsFunc(events, collectionalarm.Event.RequiresDataQualitySupport) {
			if compatible := edge.PendingForLegacyCenter(target, 64); len(compatible) > 0 {
				accepted, err = a.sendCollectionAlarms(ctx, target, compatible)
			}
		}
		if err == nil && len(accepted) > 0 {
			if err := edge.AcknowledgeEvents(accepted); err != nil {
				logx.WithContext(ctx).Errorf("Fleet acquisition alarm receipts will be retried: %v", err)
			} else {
				timer.Reset(0)
			}
		}
	}
}

func (a *App) sendCollectionAlarms(ctx context.Context, target string, events []collectionalarm.Event) ([]string, error) {
	call, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	for i := range events {
		events[i].Rule.LocalAudience = ""
	}
	return a.Cluster.SendCollectionAlarmEvents(call, target, events)
}

func (a *App) collectionAlarmRecipient(ctx context.Context, nodeID string, binding collectionalarm.Binding, userID int64) (bool, error) {
	if nodeID == "" {
		subject, err := a.Auth.ResolveProgramAuthority(ctx, repo.ProgramAuthorityRef{Kind: "user", ID: userID})
		if auth.IsUnauthorized(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if !permission.AllowsResource(subject, "notify.message.center") ||
			binding.CollectionID != "" && !permission.AllowsResource(subject, "uns.read") {
			return false, nil
		}
		if binding.StreamID > 0 {
			if !permission.AllowsResource(subject, "uns.stream") {
				return false, nil
			}
			return repo.StreamAccessAllowed(ctx, userID, repo.FleetEngineerLocalNode, binding.StreamID)
		}
		return binding.SourceID > 0 && permission.AllowsResource(subject, "uns.source"), nil
	}
	return false, nil
}
