package streamexec

import (
	"context"
	"time"
)

type phaseObserverKey struct{}

// PhaseObserver receives timing and batch size only, never inputs or credentials.
// Callbacks may run concurrently and must not block the processing path.
type PhaseObserver func(stage string, elapsed time.Duration, items int)

func WithPhaseObserver(ctx context.Context, observer PhaseObserver) context.Context {
	return context.WithValue(ctx, phaseObserverKey{}, observer)
}

func ObservePhase(ctx context.Context, stage string, started time.Time, items int) {
	if observer, _ := ctx.Value(phaseObserverKey{}).(PhaseObserver); observer != nil {
		observer(stage, time.Since(started), items)
	}
}
