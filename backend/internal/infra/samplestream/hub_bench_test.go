package samplestream

import (
	"fmt"
	"testing"
	"time"
)

func BenchmarkPublishAtCacheCapacity(b *testing.B) {
	const capacity = 20000
	hub, err := New(capacity, 64<<20, 64<<10, time.Hour)
	if err != nil {
		b.Fatal(err)
	}
	points := make([]Point, capacity+1)
	for i := range points {
		points[i] = Point{CollectionID: "machines", RecordID: fmt.Sprintf("point-%05d", i)}
		if i < capacity {
			if err := hub.Publish(testSample(points[i], `{"value":1}`)); err != nil {
				b.Fatal(err)
			}
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := hub.Publish(testSample(points[(i+capacity)%len(points)], `{"value":1}`)); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkPublishWithManySubscriptions(b *testing.B) {
	for _, count := range []int{1, 50, 200} {
		b.Run(fmt.Sprintf("distinct-connections-%d", count), func(b *testing.B) {
			hub, err := New(200, 1<<20, 64<<10, time.Minute)
			if err != nil {
				b.Fatal(err)
			}
			points := make([]Point, count)
			for i := range points {
				points[i] = Point{CollectionID: "machines", RecordID: fmt.Sprintf("point-%03d", i)}
				sub, _, err := hub.Subscribe([]Point{points[i]})
				if err != nil {
					b.Fatal(err)
				}
				defer sub.Close()
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := hub.Publish(testSample(points[i%len(points)], `{"value":1}`)); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
	b.Run("shared-point-200-connections", func(b *testing.B) {
		hub, err := New(200, 1<<20, 64<<10, time.Minute)
		if err != nil {
			b.Fatal(err)
		}
		point := Point{CollectionID: "machines", RecordID: "shared"}
		for range 200 {
			sub, _, err := hub.Subscribe([]Point{point})
			if err != nil {
				b.Fatal(err)
			}
			defer sub.Close()
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if err := hub.Publish(testSample(point, `{"value":1}`)); err != nil {
				b.Fatal(err)
			}
		}
	})
}
