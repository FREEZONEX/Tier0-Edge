package sourcestream

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"time"

	"backend/internal/domain/collectionalarm"
	"backend/internal/domain/unsmeta"
	"backend/internal/repo"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

// ConfigureCollectionAlarms registers the post-commit observer before the
// acquisition worker starts. Both rules and observed samples stay in memory.
func (s *Service) ConfigureCollectionAlarms(db *gorm.DB, edge *collectionalarm.Service) error {
	err := repo.ConfigureProgramSampleObserver(db, func(sample repo.CommittedProgramSample) bool {
		if !edge.WatchesStream(sample.StreamID) {
			return false
		}
		binding := alarmSampleBinding(sample)
		if sample.ExecutionOnly {
			return edge.WantsRuntimeSuccess(collectionalarm.KindStreamExecution, binding)
		}
		if sample.RepeatedTime {
			return edge.WatchesStaleSample(binding)
		}
		return edge.WatchesSample(binding) || edge.WantsRuntimeSuccess(collectionalarm.KindStreamWrite, binding) ||
			edge.WantsRuntimeSuccess(collectionalarm.KindStreamExecution, binding)
	}, func(sample repo.CommittedProgramSample) {
		binding := alarmSampleBinding(sample)
		at := time.UnixMilli(sample.ReceivedAt)
		if sample.ExecutionOnly {
			edge.ObserveRuntime(collectionalarm.KindStreamExecution, binding, false, sample.RunID, "", at)
			return
		}
		if sample.RepeatedTime {
			edge.ObserveRepeatedSampleTime(binding, sample.Values, sample.Quality, at, sample.SampleTimeMS)
			return
		}
		edge.ObserveTimedSample(binding, sample.Values, sample.Quality, at, sample.SampleTimeMS)
		edge.ObserveRuntime(collectionalarm.KindStreamExecution, binding, false, sample.RunID, "", at)
		edge.ObserveRuntime(collectionalarm.KindStreamWrite, binding, false, sample.RunID, "", at)
	}, edge.ReportGap)
	if err != nil {
		return err
	}
	edge.SetActiveStreams(nil)
	s.collectionAlarms = edge
	return nil
}

func alarmSampleBinding(sample repo.CommittedProgramSample) collectionalarm.Binding {
	return collectionalarm.Binding{SourceID: sample.SourceID, StreamID: sample.StreamID, VersionID: sample.VersionID,
		EntryID: sample.EntryID, ResourceRef: sample.ResourceRef, CollectionID: sample.CollectionID, RecordID: sample.RecordID, Generation: sample.Generation}
}

// UpdateCollectionAlarmStreams consumes the acquisition worker's existing plan
// snapshot. Candidate versions have no authority to produce alarm evidence.
func (s *Service) UpdateCollectionAlarmStreams(plans []ExecutionPlan) {
	if s.collectionAlarms == nil || !s.collectionAlarms.HasRules() {
		return
	}
	active := make([]collectionalarm.Binding, 0, len(plans))
	for _, plan := range plans {
		if !plan.Candidate {
			active = append(active, collectionalarm.Binding{SourceID: plan.SourceID, StreamID: plan.StreamID,
				VersionID: plan.VersionID, EntryID: plan.EntryID, Generation: plan.RolloutBindingIdentity})
		}
	}
	s.collectionAlarms.SetActiveStreams(active)
}

func (s *Service) observeStreamAlarm(kind string, run repo.StreamRun, failed bool, reason string) {
	alarms := s.collectionAlarms
	if alarms == nil || !alarms.WatchesStream(run.StreamID) {
		return
	}
	at := run.InputReceivedAt
	if at <= 0 {
		at = run.CreatedAt
	}
	if at <= 0 {
		return
	}
	alarms.ObserveRuntime(kind, collectionalarm.Binding{StreamID: run.StreamID, VersionID: run.VersionID, SourceID: run.SourceID,
		EntryID: run.EntryID, Generation: run.RolloutBindingIdentity, ResourceRef: run.InputResourceRef}, failed, run.ID, reason, time.UnixMilli(at))
}

// Only errors which establish that the local output was rejected are alarms.
// Lost commit responses, stale-release guards and temporary outages are excluded.
func confirmedLocalWriteFailure(err error) bool {
	var pg *pgconn.PgError
	return errors.Is(err, unsmeta.ErrSchema) || errors.Is(err, unsmeta.ErrData) ||
		errors.Is(err, unsmeta.ErrSchemaInUse) || errors.As(err, &pg) && len(pg.Code) == 5 && pg.Code[:2] == "23"
}

func (s *Service) ObserveCollectionAlarmInput(sourceID int64, refs []ExecutionRef, input SourceInput) {
	alarms := s.collectionAlarms
	if alarms == nil || !alarms.WatchesSource(sourceID) {
		return
	}
	fields, ok := input.Data.(map[string]any)
	if !ok {
		return
	}
	quality, ok := fields["statusCode"].(string)
	if !ok || quality == "" || input.ReceivedAt <= 0 {
		return
	}
	at := time.UnixMilli(input.ReceivedAt)
	for _, ref := range refs {
		alarms.ObserveQuality(collectionalarm.Binding{SourceID: sourceID, StreamID: ref.StreamID, VersionID: ref.VersionID,
			EntryID: ref.EntryID, ResourceRef: input.ResourceRef, Generation: ref.RolloutBindingIdentity}, quality, at)
	}
}

func (s *Service) observeAlarmWatch(sourceID int64, ready bool, reason string) {
	if alarms := s.collectionAlarms; alarms != nil && alarms.WatchesSource(sourceID) {
		now := time.Now()
		identity := ""
		if !ready {
			identity = now.Format(time.RFC3339Nano)
		}
		alarms.ObserveRuntime(collectionalarm.KindSourceWatch, collectionalarm.Binding{SourceID: sourceID}, !ready, identity, reason, now)
	}
}

func (s *Service) runObservedWatch(ctx context.Context, sourceID int64, targets []ExecutionRef,
	emit func(SourceInput) error, watch func(func(SourceInput) error) error) error {
	if s.collectionAlarms == nil && len(targets) == 0 {
		return watch(emit)
	}
	return s.observeWatch(ctx, sourceID, emit, watch, func(context.Context) ([]ExecutionRef, error) {
		return targets, nil
	})
}

func (s *Service) observeWatch(ctx context.Context, sourceID int64, emit func(SourceInput) error,
	watch func(func(SourceInput) error) error, failureTargets func(context.Context) ([]ExecutionRef, error)) error {
	var callbackFailure atomic.Bool
	err := watch(func(input SourceInput) error {
		err := emit(input)
		if err != nil {
			callbackFailure.Store(true)
		}
		return err
	})
	if err != nil && ctx.Err() == nil && !callbackFailure.Load() {
		s.observeAlarmWatch(sourceID, false, "sourceWatchFailed")
		writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		targets, lookupErr := failureTargets(writeCtx)
		if lookupErr != nil {
			collectionWatchHealthLog.Errorf(ctx, "Cannot resolve Stream acquisition targets: source=%d", sourceID)
		} else if len(targets) > 0 {
			ids, versions := make([]int64, 0, len(targets)), make([]int64, 0, len(targets))
			for _, target := range targets {
				ids = append(ids, target.StreamID)
				versions = append(versions, target.VersionID)
			}
			if saveErr := repo.NewSourceStreamRepo(writeCtx).RecordAcquisitionFailure(writeCtx, ids, versions, acquisitionFailureReason(err), time.Now()); saveErr != nil {
				collectionWatchHealthLog.Errorf(ctx, "Cannot record Stream acquisition failure: source=%d", sourceID)
			}
		}
	} else {
		s.observeAlarmWatch(sourceID, false, "watchObservationLost")
	}
	return err
}

func acquisitionFailureReason(err error) string {
	var timed net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &timed) && timed.Timeout()) {
		return "timeout"
	}
	if detail := NativeErrorInfo(err); detail != nil {
		switch detail.Code {
		case "BadTimeout", "BadRequestTimeout", "ETIMEDOUT":
			return "timeout"
		case "BadConnectionClosed", "BadServerNotConnected", "BadSecureChannelClosed", "BadSessionClosed", "ECONNREFUSED", "ECONNRESET", "EHOSTUNREACH", "ENETUNREACH", "ENOTFOUND", "EAI_AGAIN":
			return "connection"
		}
	}
	if errors.Is(err, ErrSourceTransportDisconnected) || errors.Is(err, ErrDeviceConnect) || errors.Is(err, ErrDeviceSession) {
		return "connection"
	}
	return "interrupted"
}

func (s *Service) observeSourceProgramCommit(run repo.StreamRun, batch unsmeta.ProgramCommit, committed bool, err error) {
	if s.collectionAlarms == nil || !s.collectionAlarms.WatchesStream(batch.StreamID) {
		return
	}
	localOutput := false
	for _, write := range batch.Writes {
		if write.CloudTarget == nil {
			localOutput = true
			break
		}
	}
	if err == nil && committed {
		s.observeStreamAlarm(collectionalarm.KindStreamExecution, run, false, "")
		if localOutput {
			s.observeStreamAlarm(collectionalarm.KindStreamWrite, run, false, "")
		}
	}
	// These permanent resource-data errors do not use RAW retry. An aggregate
	// batch failure reaches this path only after the individual fallback.
	if localOutput && (errors.Is(err, unsmeta.ErrSchema) || errors.Is(err, unsmeta.ErrData)) {
		s.observeStreamAlarm(collectionalarm.KindStreamWrite, run, true, "localWriteRejected")
	}
}
