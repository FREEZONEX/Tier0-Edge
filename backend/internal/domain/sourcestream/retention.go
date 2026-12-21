package sourcestream

import (
	"context"
	"time"

	"backend/internal/infra/loglimit"
	"backend/internal/repo"
)

var retentionFailureLog = loglimit.New("source_stream.diagnostic_retention")

func (s *Service) runDiagnosticRetention(ctx context.Context) {
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	var nextCapacityCheck time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-timer.C:
			capacity := 0
			if !now.Before(nextCapacityCheck) {
				capacity = 1_000_000
			}
			more, err := repo.NewSourceStreamRepo(ctx).PruneStreamDiagnostics(ctx, now, 512, capacity)
			delay := time.Minute
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				retentionFailureLog.Errorf(ctx, "Stream diagnostic retention failed: %v", err)
				if more {
					delay = time.Second
				}
			} else {
				if capacity > 0 {
					nextCapacityCheck = now.Add(10 * time.Minute)
				}
				if more {
					delay = 100 * time.Millisecond
				}
			}
			timer.Reset(delay)
		}
	}
}
