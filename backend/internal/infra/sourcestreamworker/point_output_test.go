package sourcestreamworker

import (
	"context"
	"errors"
	"testing"
	"time"

	"backend/internal/domain/sourcestream"
	"github.com/stretchr/testify/require"
)

func TestPointOutputTimerDrainsInputBeforeIdleAndStopsOnRejection(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	ticks := make(chan time.Time, 1)
	done := make(chan struct{})
	watch := func(ctx context.Context, emit func(sourcestream.SourceInput) error) error {
		defer close(done)
		if err := emit(sourcestream.SourceInput{ResourceRef: "s7:t", ReceivedAt: 1000}); err != nil {
			return err
		}
		<-ctx.Done()
		return ctx.Err()
	}
	rejected := errors.New("rejected")
	var sizes []int
	err := watchMappedWindowsTimed(ctx, watch, func(inputs []sourcestream.SourceInput) (int, error) {
		sizes = append(sizes, len(inputs))
		if len(inputs) == 0 {
			return 0, rejected
		}
		ticks <- time.Now()
		return len(inputs), nil
	}, 4, ticks)
	require.ErrorIs(t, err, rejected)
	require.Equal(t, []int{1, 0}, sizes)
	select {
	case <-done:
	default:
		t.Fatal("watch still running")
	}
}
