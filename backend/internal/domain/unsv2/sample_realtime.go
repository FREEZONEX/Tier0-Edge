package unsv2

import (
	"encoding/json"
	"strconv"
	"time"

	"backend/internal/infra/samplestream"
	"backend/internal/repo"
	"gorm.io/gorm"
)

func (s *Service) SetSampleCacheTTL(ttl time.Duration) error {
	if s == nil || s.sampleHub == nil {
		return samplestream.ErrInvalid
	}
	return s.sampleHub.SetTTL(ttl)
}

func (s *Service) ConfigureSampleRealtime(db *gorm.DB) error {
	if s == nil || s.sampleHub == nil || s.sampleDispatcher != nil {
		return samplestream.ErrInvalid
	}
	dispatcher, err := samplestream.NewDispatcher(s.sampleHub, 8192)
	if err != nil {
		return err
	}
	err = repo.ConfigureRealtimeSampleObserver(db, func(sample repo.CommittedProgramSample) bool {
		return sample.RealtimeEnabled && !sample.ExecutionOnly && !sample.RepeatedTime
	}, func(sample repo.CommittedProgramSample) {
		if sample.RecordRevision <= 0 {
			dispatcher.RecordDrop()
			return
		}
		data, err := json.Marshal(sample.Values)
		if err != nil {
			dispatcher.RecordDrop()
			return
		}
		streamID := sample.SampleStreamID
		if streamID == "" && sample.StreamID > 0 {
			streamID = strconv.FormatInt(sample.StreamID, 10)
		}
		dispatcher.Offer(samplestream.Sample{
			Point: samplestream.Point{CollectionID: sample.CollectionID, RecordID: sample.RecordID},
			Data:  data, Time: sample.SampleTimeMS, ReceivedAt: sample.ReceivedAt, Quality: sample.Quality,
			SourceID: sample.SampleSourceID, StreamID: streamID, BindingID: sample.SampleBindingID,
			RecordRevision: sample.RecordRevision, RecordInstance: sample.RecordInstance,
		})
	}, dispatcher.RecordDrop)
	if err != nil {
		dispatcher.Close()
		return err
	}
	s.sampleDispatcher = dispatcher
	return nil
}
