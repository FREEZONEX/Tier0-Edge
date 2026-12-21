package unsv2

import (
	"context"

	"backend/internal/domain/unsmeta"
	"backend/internal/infra/samplestream"
	"backend/internal/repo"
)

func (s *Service) latestRealtimeSamples(ctx context.Context, collection string, ids []string) (map[string]SampleDocument, error) {
	if s == nil || s.sampleHub == nil {
		return nil, problem("TEMPORARILY_UNAVAILABLE", "sample realtime cache unavailable")
	}
	out := make(map[string]SampleDocument)
	for start := 0; start < len(ids); start += 200 {
		end := min(start+200, len(ids))
		chunk := ids[start:end]
		var versions []sampleRecordVersion
		if err := repo.GetUnsConn(ctx).WithContext(ctx).Model(&repo.UnsRecord{}).Select("id,revision,COALESCE(realtime_instance::text,'legacy') AS instance").Where("collection_id=? AND id IN ?", collection, chunk).Find(&versions).Error; err != nil {
			return nil, err
		}
		byID := make(map[string]sampleRecordVersion, len(versions))
		for _, version := range versions {
			byID[version.ID] = version
		}
		points := make([]samplestream.Point, len(chunk))
		for i, id := range chunk {
			points[i] = samplestream.Point{CollectionID: collection, RecordID: id}
		}
		snapshot, err := s.sampleHub.Snapshot(points)
		if err != nil {
			return nil, err
		}
		for _, point := range points {
			sample, exists := snapshot[point]
			version, valid := byID[point.RecordID]
			if !exists || !valid || sample.RecordRevision <= 0 || sample.RecordInstance == "" || sample.RecordRevision != version.Revision || sample.RecordInstance != version.Instance {
				continue
			}
			var sourceID *string
			if sample.SourceID != "" {
				sourceID = &sample.SourceID
			}
			out[point.RecordID] = SampleDocument{ID: unsmeta.SampleID(sample.Time), CollectionID: collection, RecordID: point.RecordID, Time: sample.Time, ReceivedAt: sample.ReceivedAt, Quality: sample.Quality, Data: sample.Data, SourceID: sourceID, StreamID: sample.StreamID, BindingID: sample.BindingID}
		}
	}
	return out, nil
}
