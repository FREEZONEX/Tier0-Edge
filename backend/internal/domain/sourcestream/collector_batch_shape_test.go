package sourcestream

import (
	"testing"

	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
	"github.com/stretchr/testify/require"
)

func collectorCommitWrites(record *map[string]any, count int) unsmeta.SourceSampleCommit {
	writes := make([]unsmeta.ProgramWrite, 0, count)
	for i := 0; i < count; i++ {
		write := unsmeta.ProgramWrite{CollectionID: "perf", ProgramWriteOptions: unsmeta.ProgramWriteOptions{Mode: ""}}
		if record != nil {
			value := *record
			write.Value = unsmeta.IngestValue{RecordID: "rec", Record: value, Sample: value}
			write.Mode = "upsert"
		} else {
			write.Value = unsmeta.IngestValue{RecordID: "rec", Sample: map[string]any{"value": i}}
		}
		writes = append(writes, write)
	}
	return unsmeta.SourceSampleCommit{Batch: unsmeta.ProgramCommit{Writes: writes}}
}

func TestCollectorBatchConsistent(t *testing.T) {
	sample := collectorCommitWrites(nil, 3)
	recordData := map[string]any{"name": "x"}
	record := collectorCommitWrites(&recordData, 3)

	require.True(t, collectorBatchConsistent([]unsmeta.SourceSampleCommit{sample, sample}))
	require.True(t, collectorBatchConsistent([]unsmeta.SourceSampleCommit{record, record}))
	require.False(t, collectorBatchConsistent([]unsmeta.SourceSampleCommit{sample, record}), "mixed shapes must fall back")
	require.False(t, collectorBatchConsistent([]unsmeta.SourceSampleCommit{collectorCommitWrites(nil, repo.MaxProgramSourceSampleBatch+1)}), "fan-out above budget must fall back")
}
