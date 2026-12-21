package opcdaruntime

import (
	"testing"
	"time"
)

func TestReadingQualityAndTimestamp(t *testing.T) {
	sourceTime := time.Date(2026, 12, 13, 12, 30, 0, 123, time.UTC)
	for _, tc := range []struct {
		name    string
		word    uint16
		hresult int32
		want    Quality
	}{
		{"good with vendor bits", 0x12c0, 0, QualityGood},
		{"uncertain with substatus", 0x0054, 0, QualityUncertain},
		{"bad with limit bits", 0x001d, 0, QualityBad},
		{"reserved class", 0x0080, 0, QualityUnknown},
		{"failed item with stale good quality", 0x00c0, -1, QualityBad},
		{"successful warning", 0x00c0, 1, QualityGood},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := NewReading("Random.Int4", int32(42), tc.word, sourceTime, tc.hresult)
			if got.Quality != tc.want || got.QualityWord != tc.word || got.HRESULT != tc.hresult {
				t.Fatalf("unexpected reading: %+v", got)
			}
			if !got.SourceTimestamp.Equal(sourceTime) || got.Value != int32(42) || got.ItemID != "Random.Int4" {
				t.Fatalf("lost item data: %+v", got)
			}
		})
	}
}

func TestReadingDoesNotInventSourceTimestamp(t *testing.T) {
	got := NewReading("missing-time", nil, 0xc0, time.Time{}, 0)
	if !got.SourceTimestamp.IsZero() {
		t.Fatalf("source timestamp was invented: %v", got.SourceTimestamp)
	}
}
