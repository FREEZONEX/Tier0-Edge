package sourcestreamworker

import (
	"context"
	"sync/atomic"
	"time"

	"backend/internal/infra/loglimit"
	"backend/internal/repo"
)

var observationFailureLog = loglimit.New("source_stream.source_observation")

const sourceObservationInterval = time.Second

// Observation is diagnostic. A slow PostgreSQL update must not block receipt
// of the next MQTT packet after JetStream has accepted the current packet.
func sourceObservation(ctx context.Context, id, revision int64) (func(int64), func()) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	var pending atomic.Int64
	go func() {
		defer close(done)
		ticker := time.NewTicker(sourceObservationInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if at := pending.Swap(0); at > 0 {
					if err := repo.NewSourceStreamRepo(ctx).ObserveSourceData(ctx, id, revision, at); err != nil && ctx.Err() == nil {
						observationFailureLog.Errorf(ctx, "SourceStream source observation update failed: source=%d", id)
					}
				}
			}
		}
	}()
	return func(at int64) {
			for old := pending.Load(); at > old; old = pending.Load() {
				if pending.CompareAndSwap(old, at) {
					return
				}
			}
		}, func() {
			cancel()
			<-done
		}
}
