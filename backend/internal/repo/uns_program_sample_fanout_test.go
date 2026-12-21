package repo

import (
	"context"
	"testing"

	"gorm.io/gorm"
)

func TestRealtimeSamplesCoalesceWithoutCrossingReset(t *testing.T) {
	pending := &resourceNotifications{}
	for i := 0; i < 10000; i++ {
		pending.stageRealtimeSample(CommittedProgramSample{CollectionID: "c", RecordID: "r", SampleTimeMS: int64(i)})
	}
	if len(pending.realtimeSamples) != 1 || pending.realtimeSamples[0].SampleTimeMS != 9999 || pending.realtimeSampleGap {
		t.Fatalf("unexpected coalesced samples: %+v, gap=%v", pending.realtimeSamples, pending.realtimeSampleGap)
	}
	pending.realtimeResets = append(pending.realtimeResets, realtimeReset{collectionID: "c", recordID: "r", before: len(pending.realtimeSamples)})
	delete(pending.realtimePositions, realtimePoint{"c", "r"})
	pending.stageRealtimeSample(CommittedProgramSample{CollectionID: "c", RecordID: "r", SampleTimeMS: 10000})
	if len(pending.realtimeSamples) != 2 || pending.realtimeSamples[0].SampleTimeMS != 9999 || pending.realtimeSamples[1].SampleTimeMS != 10000 {
		t.Fatalf("coalescing crossed an identity reset: %+v", pending.realtimeSamples)
	}
}

func TestProgramSampleObserversKeepIndependentInterests(t *testing.T) {
	pending := &resourceNotifications{}
	ctx := context.WithValue(context.Background(), resourceNotificationsKey{}, pending)
	var alarm, realtime []string
	var alarmGaps, realtimeGaps int
	db := &gorm.DB{Config: &gorm.Config{Plugins: map[string]gorm.Plugin{
		programSampleObserverPlugin: &programSampleObserver{
			matches: func(sample CommittedProgramSample) bool {
				return sample.RecordID == "alarm" || sample.RecordID == "both"
			},
			observe: func(sample CommittedProgramSample) { alarm = append(alarm, sample.RecordID) },
			gap:     func() { alarmGaps++ },
		},
		realtimeSampleObserverPlugin: &realtimeSampleObserver{
			matches: func(sample CommittedProgramSample) bool {
				return sample.RecordID == "live" || sample.RecordID == "both"
			},
			observe: func(sample CommittedProgramSample) { realtime = append(realtime, sample.RecordID) },
			gap:     func() { realtimeGaps++ },
		},
	}}}
	db.Statement = &gorm.Statement{Context: ctx}
	for _, id := range []string{"alarm", "live", "both", "ignored"} {
		StageCommittedProgramSample(db, CommittedProgramSample{RecordID: id})
	}
	publishCommittedProgramSamples(db, pending)
	if len(alarm) != 2 || alarm[0] != "alarm" || alarm[1] != "both" {
		t.Fatalf("alarm delivery changed: %v", alarm)
	}
	if len(realtime) != 2 || realtime[0] != "live" || realtime[1] != "both" {
		t.Fatalf("incorrect realtime delivery: %v", realtime)
	}
	if alarmGaps != 0 || realtimeGaps != 0 {
		t.Fatal("unexpected gaps")
	}
	pending.samples = nil
	pending.realtimeSamples = make([]CommittedProgramSample, 4096)
	pending.realtimePositions = nil
	StageCommittedProgramSample(db, CommittedProgramSample{RecordID: "live"})
	StageCommittedProgramSample(db, CommittedProgramSample{RecordID: "alarm"})
	if pending.sampleGap || !pending.realtimeSampleGap || len(pending.samples) != 1 {
		t.Fatal("realtime overflow changed alarm delivery")
	}
	pending.samples = nil
	pending.realtimeSamples = nil
	publishCommittedProgramSamples(db, pending)
	if alarmGaps != 0 || realtimeGaps != 1 {
		t.Fatalf("unexpected gap delivery: alarm=%d realtime=%d", alarmGaps, realtimeGaps)
	}
}
