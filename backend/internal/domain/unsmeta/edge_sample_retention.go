package unsmeta

import (
	"context"
	"errors"
	"time"

	"backend/internal/repo"

	"github.com/zeromicro/go-zero/core/logx"
)

const (
	edgeSampleRetentionHour       = 2
	edgeSampleRetentionBatchPause = 50 * time.Millisecond
	edgeSampleRetentionRetryPause = 2 * time.Second
	edgeSampleRetentionBusyLimit  = 15
)

func RunEdgeSampleRetentionWorker(ctx context.Context, isEdge func() bool) {
	for {
		due, next := edgeSampleRetentionSchedule(time.Now())
		if isEdge() {
			runEdgeSampleRetentionSlot(ctx, due, next, isEdge)
		}
		if !waitEdgeSampleRetention(ctx, time.Until(next)) {
			return
		}
	}
}

// The last due wall-clock slot is recovered on startup, without replaying all
// missed days. PostgreSQL owns the durable site/day and its batch cursor.
func edgeSampleRetentionSchedule(now time.Time) (repo.EdgeSampleRetentionSlot, time.Time) {
	y, m, d := now.Date()
	noon := time.Date(y, m, d, 12, 0, 0, 0, now.Location())
	due := edgeSampleRetentionWallTime(noon)
	var next time.Time
	if now.Before(due) {
		next, due = due, edgeSampleRetentionWallTime(noon.AddDate(0, 0, -1))
	} else {
		next = edgeSampleRetentionWallTime(noon.AddDate(0, 0, 1))
	}
	return repo.EdgeSampleRetentionSlot{Date: due.Format(time.DateOnly), ScheduledAt: due}, next
}

// Choose the first instant at or after 02:00 on the requested civil day. Using
// elapsed time avoids ambiguous time.Date results for a skipped or repeated 02:00.
func edgeSampleRetentionWallTime(noon time.Time) time.Time {
	y, m, d := noon.Date()
	for candidate := noon.Add(-18 * time.Hour); candidate.Before(noon); candidate = candidate.Add(time.Minute) {
		cy, cm, cd := candidate.Date()
		if cy == y && cm == m && cd == d && candidate.Hour() >= edgeSampleRetentionHour {
			return candidate
		}
	}
	return noon
}

func runEdgeSampleRetentionSlot(ctx context.Context, slot repo.EdgeSampleRetentionSlot, next time.Time, isEdge func() bool) {
	failures := 0
	busy := 0
	limit := repo.EdgeSampleRetentionSweepLimit
	var scanned int64
	for ctx.Err() == nil && time.Now().Before(next) && isEdge() {
		batch, cancel := context.WithTimeout(ctx, 10*time.Second)
		status, err := repo.SweepEdgeSampleRetention(batch, slot, limit)
		cancel()
		if errors.Is(err, repo.ErrEdgeSampleRetentionBusy) {
			busy++
			if busy >= edgeSampleRetentionBusyLimit || !waitEdgeSampleRetention(ctx, edgeSampleRetentionRetryPause) {
				return
			}
			continue
		}
		busy = 0
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			logx.WithContext(ctx).Errorf("run Edge Sample retention for %s: %v", slot.Date, err)
			// Large Samples may hit the statement budget. Retry the saved
			// cursor with less work instead of blocking the entire daily run.
			limit = max(16, limit/2)
			failures++
			if failures == 3 || !waitEdgeSampleRetention(ctx, edgeSampleRetentionRetryPause) {
				return
			}
			continue
		}
		if status.RunDate != slot.Date || status.ScheduledAt != slot.ScheduledAt.UnixMilli() || !status.More {
			return
		}
		delay := edgeSampleRetentionBatchPause
		if status.ScannedSamples == scanned {
			failures++
			delay = edgeSampleRetentionRetryPause
		} else {
			failures = 0
			scanned = status.ScannedSamples
		}
		if failures == 3 || !waitEdgeSampleRetention(ctx, delay) {
			return
		}
	}
}

func waitEdgeSampleRetention(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
