package sourcestreamworker

import (
	"fmt"
	"testing"
	"time"

	"backend/internal/domain/sourcestream"
	"backend/internal/repo"
)

func BenchmarkPointWindowPreparation(b *testing.B) {
	ref := sourcestream.ExecutionRef{SourceID: 1, StreamID: 2, VersionID: 3, EntryID: "collect", DetachedPointMQTT: true}
	now := time.Now()
	raws := make([]sourcestream.RawInput, 32768)
	for i := range raws {
		id := make([]byte, 16)
		id[0], id[1] = byte(i), byte(i>>8)
		raws[i] = sourcestream.RawInput{
			SourceID: 1, Plans: []sourcestream.ExecutionRef{ref},
			MessageID: repo.StreamRawMessageID(id, now.Add(time.Hour)),
			Input: sourcestream.SourceInput{ResourceRef: fmt.Sprintf("opcua:point.%06d", i), ReceivedAt: now.UnixMilli(),
				Data: map[string]any{"recordId": fmt.Sprintf("%064x", i), "value": i}},
		}
	}
	standard := map[sourcestream.ExecutionRef]int{ref: 1024}
	partitionable := map[sourcestream.ExecutionRef]bool{ref: true}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		publications, ok := preparePartitionedCollectorWindows(raws, standard, partitionable, 1<<20, true)
		if !ok || len(publications) == 0 {
			b.Fatal("window not partitionable")
		}
		if i == 0 {
			total := 0
			for _, publication := range publications {
				total += publication.batch.members
			}
			b.Logf("publications=%d totalMembers=%d firstMembers=%d", len(publications), total, publications[0].batch.members)
		}
	}
}
