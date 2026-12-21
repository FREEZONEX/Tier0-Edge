package repo

import (
	"encoding/json"

	"github.com/zeromicro/go-zero/core/metric"
	"gorm.io/gorm"
)

// CommittedProgramSample refers to the already-built Sample payload. Callers must
// leave Values unchanged for the duration of the enclosing write transaction.
// SampleTimeMS is the persisted Sample timestamp, distinct from its receipt time.
// ExecutionOnly reports a newly committed, filtered input without a Sample.
// RepeatedTime reports a validated output whose timestamp already exists. It
// cannot make the attempted values evidence of another stored Sample.
type CommittedProgramSample struct {
	StreamID, VersionID, SourceID                      int64
	RunID, EntryID, CollectionID, RecordID, Generation string
	ExecutionOnly, RepeatedTime, RealtimeEnabled       bool
	ResourceRef, Quality, RecordInstance               string
	SampleSourceID, SampleStreamID, SampleBindingID    string
	Values                                             map[string]any
	ReceivedAt, SampleTimeMS, RecordRevision           int64
}

const programSampleObserverPlugin = "uns-committed-program-sample-observer"
const realtimeSampleObserverPlugin = "uns-realtime-program-sample-observer"

var realtimeStageEvents = metric.NewCounterVec(&metric.CounterVecOpts{
	Namespace: "tier0", Subsystem: "sample_realtime", Name: "stage_total",
	Help: "Realtime Sample transaction staging outcomes", Labels: []string{"result"},
})

type programSampleObserver struct {
	matches func(CommittedProgramSample) bool
	observe func(CommittedProgramSample)
	gap     func()
}

func (*programSampleObserver) Name() string              { return programSampleObserverPlugin }
func (*programSampleObserver) Initialize(*gorm.DB) error { return nil }

// ConfigureProgramSampleObserver runs once during startup. Callbacks perform
// bounded, non-blocking in-memory work.
func ConfigureProgramSampleObserver(db *gorm.DB, matches func(CommittedProgramSample) bool, observe func(CommittedProgramSample), gap func()) error {
	if db == nil || matches == nil || observe == nil || gap == nil {
		return ErrInvalidArgument
	}
	return db.Use(&programSampleObserver{matches: matches, observe: observe, gap: gap})
}

type realtimeSampleObserver struct {
	matches func(CommittedProgramSample) bool
	observe func(CommittedProgramSample)
	gap     func()
}

func (*realtimeSampleObserver) Name() string              { return realtimeSampleObserverPlugin }
func (*realtimeSampleObserver) Initialize(*gorm.DB) error { return nil }

func ConfigureRealtimeSampleObserver(db *gorm.DB, matches func(CommittedProgramSample) bool, observe func(CommittedProgramSample), gap func()) error {
	if db == nil || matches == nil || observe == nil || gap == nil {
		return ErrInvalidArgument
	}
	return db.Use(&realtimeSampleObserver{matches: matches, observe: observe, gap: gap})
}

func StageCommittedProgramSample(tx *gorm.DB, sample CommittedProgramSample) {
	observer, _ := tx.Config.Plugins[programSampleObserverPlugin].(*programSampleObserver)
	realtime, _ := tx.Config.Plugins[realtimeSampleObserverPlugin].(*realtimeSampleObserver)
	alarmEligible := observer != nil && observer.matches(sample)
	realtimeEligible := realtime != nil && realtime.matches(sample)
	if !alarmEligible && !realtimeEligible {
		return
	}
	pending, _ := tx.Statement.Context.Value(resourceNotificationsKey{}).(*resourceNotifications)
	if pending == nil {
		return
	}
	if alarmEligible {
		if len(pending.samples) >= 4096 {
			pending.sampleGap = true
		} else {
			pending.samples = append(pending.samples, sample)
		}
	}
	if realtimeEligible {
		pending.stageRealtimeSample(sample)
	}
}

func StageRealtimeSample(tx *gorm.DB, sample CommittedProgramSample) {
	realtime, _ := tx.Config.Plugins[realtimeSampleObserverPlugin].(*realtimeSampleObserver)
	if realtime == nil || !realtime.matches(sample) {
		return
	}
	pending, _ := tx.Statement.Context.Value(resourceNotificationsKey{}).(*resourceNotifications)
	if pending == nil {
		return
	}
	pending.stageRealtimeSample(sample)
}

func (pending *resourceNotifications) stageRealtimeSample(sample CommittedProgramSample) {
	if pending.realtimePositions == nil {
		pending.rebuildRealtimePositions()
	}
	point := realtimePoint{sample.CollectionID, sample.RecordID}
	if index, ok := pending.realtimePositions[point]; ok {
		if n := len(pending.realtimeSavepoints); n > 0 {
			savepoint := &pending.realtimeSavepoints[n-1]
			if _, exists := savepoint.touched[index]; index < savepoint.start && !exists {
				if savepoint.touched == nil {
					savepoint.touched = make(map[int]struct{})
				}
				savepoint.touched[index] = struct{}{}
				pending.realtimeUndo = append(pending.realtimeUndo, realtimeUndo{index: index, value: pending.realtimeSamples[index]})
			}
		}
		pending.realtimeSamples[index] = sample
		realtimeStageEvents.Inc("coalesced")
		return
	}
	if len(pending.realtimeSamples) >= 4096 {
		realtimeStageEvents.Inc("capacity")
		pending.realtimeSampleGap = true
		return
	}
	pending.realtimePositions[point] = len(pending.realtimeSamples)
	pending.realtimeSamples = append(pending.realtimeSamples, sample)
}

func (pending *resourceNotifications) rebuildRealtimePositions() {
	cutoffs := make(map[realtimePoint]int, len(pending.realtimeResets))
	for _, reset := range pending.realtimeResets {
		point := realtimePoint{reset.collectionID, reset.recordID}
		cutoffs[point] = max(cutoffs[point], reset.before)
	}
	pending.realtimePositions = make(map[realtimePoint]int, len(pending.realtimeSamples))
	for i, sample := range pending.realtimeSamples {
		point := realtimePoint{sample.CollectionID, sample.RecordID}
		if i >= cutoffs[point] {
			pending.realtimePositions[point] = i
		}
	}
}

type realtimeRecordVersion struct {
	revision int64
	instance string
}

// StageRealtimeRecordVersion reuses a parent read only for an outer, sample-only write.
func StageRealtimeRecordVersion(tx *gorm.DB, collectionID, recordID string, revision int64, instance string) {
	if tx == nil || tx.Statement == nil || revision <= 0 || instance == "" {
		return
	}
	pending, _ := tx.Statement.Context.Value(resourceNotificationsKey{}).(*resourceNotifications)
	if pending == nil || len(pending.realtimeSavepoints) != 1 {
		return
	}
	if pending.realtimeParents == nil {
		pending.realtimeParents = make(map[realtimePoint]realtimeRecordVersion)
	}
	pending.realtimeParents[realtimePoint{collectionID, recordID}] = realtimeRecordVersion{revision, instance}
}

func bindRealtimeSampleRevisions(tx *gorm.DB, samples []CommittedProgramSample, resets []realtimeReset, parents map[realtimePoint]realtimeRecordVersion) error {
	if len(samples) == 0 {
		return nil
	}
	type identity struct {
		CollectionID string `json:"collection_id"`
		ID           string `json:"id"`
	}
	unique := make(map[identity]struct{}, len(samples))
	revisions := make(map[identity]realtimeRecordVersion, len(samples))
	keys := make([]identity, 0, len(samples))
	for _, sample := range samples {
		key := identity{CollectionID: sample.CollectionID, ID: sample.RecordID}
		if _, ok := unique[key]; !ok {
			unique[key] = struct{}{}
			if version, ok := parents[realtimePoint{sample.CollectionID, sample.RecordID}]; ok {
				revisions[key] = version
			} else {
				keys = append(keys, key)
			}
		}
	}
	if len(keys) > 0 {
		payload, err := json.Marshal(keys)
		if err != nil {
			return err
		}
		var rows []struct {
			CollectionID string
			ID           string
			Revision     int64
			Instance     string
		}
		if err := tx.Raw(`SELECT r.collection_id, r.id, r.revision, COALESCE(r.realtime_instance::text, 'legacy') AS instance
			FROM jsonb_to_recordset(?::jsonb) AS k(collection_id text, id text)
			JOIN public.uns_record AS r ON r.collection_id=k.collection_id AND r.id=k.id
			WHERE r.deleted_at IS NULL`, string(payload)).Scan(&rows).Error; err != nil {
			return err
		}
		for _, row := range rows {
			revisions[identity{CollectionID: row.CollectionID, ID: row.ID}] = realtimeRecordVersion{revision: row.Revision, instance: row.Instance}
		}
	}
	cutoffs := make(map[identity]int, len(resets))
	for _, reset := range resets {
		key := identity{CollectionID: reset.collectionID, ID: reset.recordID}
		cutoffs[key] = max(cutoffs[key], reset.before)
	}
	for i := range samples {
		key := identity{CollectionID: samples[i].CollectionID, ID: samples[i].RecordID}
		if i >= cutoffs[key] {
			samples[i].RecordRevision = revisions[key].revision
			samples[i].RecordInstance = revisions[key].instance
		}
	}
	return nil
}

func publishCommittedProgramSamples(db *gorm.DB, pending *resourceNotifications) {
	if len(pending.samples) == 0 && len(pending.realtimeSamples) == 0 && !pending.sampleGap && !pending.realtimeSampleGap {
		return
	}
	observer, _ := db.Config.Plugins[programSampleObserverPlugin].(*programSampleObserver)
	realtime, _ := db.Config.Plugins[realtimeSampleObserverPlugin].(*realtimeSampleObserver)
	if observer != nil {
		for _, sample := range pending.samples {
			observer.observe(sample)
		}
	}
	if realtime != nil {
		for _, sample := range pending.realtimeSamples {
			realtime.observe(sample)
		}
	}
	if observer != nil && pending.sampleGap {
		observer.gap()
	}
	if realtime != nil && pending.realtimeSampleGap {
		realtime.gap()
	}
}
