package bootstrap

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"time"

	"backend/internal/contextx"
	"backend/internal/domain/auth"
	"backend/internal/domain/cluster"
	"backend/internal/domain/collectionalarm"
	"backend/internal/domain/collectionalarmcenter"
	"backend/internal/domain/license"
	"backend/internal/domain/unsv2"
	"backend/internal/permission"
	"backend/internal/repo"

	"github.com/zeromicro/go-zero/core/logx"
)

func (a *App) startCollectionAlarms(parent context.Context) {
	a.AlarmCenter = collectionalarmcenter.New(a.Store, a.collectionAlarmRecipient)
	collaboration, isHost := a.Cluster.CollaborationEnabled(), license.Default().IsHost()
	a.AlarmCenter.SetConnectors(a.Connectors, isHost)
	ctx, cancel := context.WithCancel(parent)
	a.stopCollectionAlarms = cancel
	a.startLocalCollectionAlarms(ctx, isHost)
	if collaboration || isHost {
		go a.runCollectionAlarmDelivery(ctx)
	}
}

func (a *App) startLocalCollectionAlarms(ctx context.Context, isHost bool) {
	forwardToCenter := a.Cluster.CollaborationEnabled() && !isHost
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
	if isHost {
		if err := edge.SetTarget(""); err != nil {
			logx.WithContext(ctx).Errorf("Local acquisition alarm destination unavailable: %v", err)
			return
		}
	} else if forwardToCenter {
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
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		for _, event := range a.AlarmEdge.LocalPending(32) {
			call, cancel := context.WithTimeout(ctx, 4*time.Second)
			err := a.AlarmCenter.DeliverLocal(call, event)
			cancel()
			if err == nil {
				err = a.AlarmEdge.AcknowledgeLocal(event.ID)
			}
			if err != nil {
				logx.WithContext(ctx).Errorf("Local point alarm delivery deferred: %v", err)
				break
			}
		}
	}
}

func (a *App) runCollectionAlarmDelivery(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if license.Default().IsHost() {
			if a.prepareCollectionAlarmCenter(ctx) {
				a.ingestLocalCollectionAlarms(ctx)
				callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
				if err := a.AlarmCenter.DeliverPending(callCtx); err != nil && callCtx.Err() == nil {
					logx.WithContext(ctx).Errorf("Fleet acquisition alarm notification delivery deferred: %v", err)
				}
				cancel()
			}
			continue
		}
		edge := a.AlarmEdge
		if !a.Cluster.CollaborationEnabled() || edge == nil || !edge.HasPending() {
			continue
		}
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

func (a *App) ingestLocalCollectionAlarms(ctx context.Context) {
	edge := a.AlarmEdge
	if edge == nil {
		return
	}
	events := edge.PendingFor("", 64)
	if len(events) == 0 {
		return
	}
	callCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	accepted, err := a.AlarmCenter.IngestLocal(callCtx, events)
	if err == nil {
		err = edge.AcknowledgeEvents(accepted)
	}
	if err != nil && ctx.Err() == nil {
		logx.WithContext(ctx).Errorf("Local acquisition alarm ingestion deferred: %v", err)
	}
}

func (a *App) CollectionAlarmCenterReady() bool {
	return a.alarmCenterReady.Load()
}

// Only a licensed Fleet Center prepares the platform alarm tables.
func (a *App) prepareCollectionAlarmCenter(ctx context.Context) bool {
	if a.alarmCenterReady.Load() {
		return true
	}
	if !license.Default().IsHost() {
		return false
	}
	migrationCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := a.Store.MigrateCollectionAlarmCenter(migrationCtx); err != nil {
		logx.WithContext(ctx).Errorf("Fleet acquisition alarm Center storage unavailable: %v", err)
		return false
	}
	a.alarmCenterReady.Store(true)
	return true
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
	if !license.Default().IsHost() {
		return false, nil
	}
	admin, err := repo.NewIAMRepo(ctx).IsAdmin(ctx, userID)
	if err != nil || !admin {
		return false, err
	}
	node, err := repo.NewFleetRepo(ctx).CollaborationNode(ctx, nodeID)
	if err != nil {
		return false, err
	}
	if node.RegistrationStatus != "registered" {
		return false, nil
	}
	subject, err := a.Auth.RefreshSubject(ctx, contextx.Subject{UserID: userID, AuthType: "session"})
	if err != nil {
		return false, err
	}
	if !contextx.HasResource(subject, "notify.message.center") || !contextx.HasResource(subject, "cluster.edge.manage") {
		return false, nil
	}
	switch {
	case binding.CollectionID != "":
		return contextx.HasResource(subject, "uns.read"), nil
	case binding.StreamID != 0:
		return contextx.HasResource(subject, "uns.stream"), nil
	default:
		return contextx.HasResource(subject, "uns.source"), nil
	}
}
