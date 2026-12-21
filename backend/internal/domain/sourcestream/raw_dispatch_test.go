package sourcestream

// 验证独立 Stream 有界并行、同 Stream 有序、失败隔离、取消及串行兼容路径。
import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRawDispatchIndependentStreamsBoundedAndOrdered(t *testing.T) {
	for _, slots := range []int{2, 4, 16} {
		t.Run(fmt.Sprint(slots), func(t *testing.T) {
			refs := make([]ExecutionRef, 0, 16)
			for entry := 0; entry < 2; entry++ {
				for stream := int64(1); stream <= 8; stream++ {
					refs = append(refs, ExecutionRef{StreamID: stream, EntryID: fmt.Sprint(entry)})
				}
			}
			started := make(chan int64, 8)
			release := make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			t.Cleanup(unblock)
			var active, peak atomic.Int32
			var mu sync.Mutex
			seen := map[int64][]string{}
			done := make(chan error, 1)
			go func() {
				done <- dispatchRawStreams(context.Background(), refs, slots, func(ref ExecutionRef) error {
					n := active.Add(1)
					for previous := peak.Load(); n > previous; previous = peak.Load() {
						if peak.CompareAndSwap(previous, n) {
							break
						}
					}
					defer active.Add(-1)
					mu.Lock()
					seen[ref.StreamID] = append(seen[ref.StreamID], ref.EntryID)
					mu.Unlock()
					if ref.EntryID == "0" {
						started <- ref.StreamID
						<-release
					}
					return nil
				})
			}()
			for range min(slots, 4) * 2 {
				select {
				case <-started:
				case <-time.After(5 * time.Second):
					t.Fatal("independent Streams did not overlap")
				}
			}
			require.EqualValues(t, min(slots, 4)*2, peak.Load())
			unblock()
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("dispatch did not finish")
			}
			require.LessOrEqual(t, peak.Load(), int32(min(slots, 4)*2))
			for stream := int64(1); stream <= 8; stream++ {
				require.Equal(t, []string{"0", "1"}, seen[stream])
			}
		})
	}
}

func TestRawDispatchFailureDoesNotCancelOtherStreamsOrEntries(t *testing.T) {
	first, second := errors.New("first"), errors.New("second")
	refs := []ExecutionRef{{StreamID: 1, EntryID: "fail"}, {StreamID: 2, EntryID: "fail"}, {StreamID: 1, EntryID: "healthy"}, {StreamID: 3, EntryID: "healthy"}}
	var completed atomic.Int32
	err := dispatchRawStreams(context.Background(), refs, 4, func(ref ExecutionRef) error {
		completed.Add(1)
		if ref.EntryID == "fail" {
			if ref.StreamID == 1 {
				return first
			}
			return second
		}
		return nil
	})
	require.EqualValues(t, len(refs), completed.Load())
	require.ErrorIs(t, err, first)
	require.ErrorIs(t, err, second)
	require.Equal(t, "first\nsecond", err.Error(), "errors preserve frozen plan order")
}

func TestRawDispatchCancellationStopsUnstartedEntries(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	refs := []ExecutionRef{{StreamID: 1}, {StreamID: 2}, {StreamID: 3}, {StreamID: 4}, {StreamID: 1}, {StreamID: 2}}
	started := make(chan struct{}, 4)
	var calls atomic.Int32
	done := make(chan error, 1)
	go func() {
		done <- dispatchRawStreams(ctx, refs, 2, func(ExecutionRef) error {
			calls.Add(1)
			started <- struct{}{}
			<-ctx.Done()
			return ctx.Err()
		})
	}()
	for range 4 {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("executing tasks did not start")
		}
	}
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled dispatch did not finish")
	}
	require.EqualValues(t, 4, calls.Load())
	require.ErrorIs(t, dispatchRawStreams(ctx, refs, 4, func(ExecutionRef) error { t.Fatal("cancelled context admitted work"); return nil }), context.Canceled)
}

func TestRawDispatchSingleSlotRetainsOriginalPlanOrder(t *testing.T) {
	refs := []ExecutionRef{{StreamID: 1, EntryID: "a"}, {StreamID: 2, EntryID: "b"}, {StreamID: 1, EntryID: "c"}}
	for _, slots := range []int{0, 1} {
		var seen []string
		require.NoError(t, dispatchRawStreams(context.Background(), refs, slots, func(ref ExecutionRef) error { seen = append(seen, ref.EntryID); return nil }))
		require.Equal(t, []string{"a", "b", "c"}, seen)
	}
	require.NoError(t, dispatchRawStreams(context.Background(), nil, 4, func(ExecutionRef) error { t.Fatal("empty envelope admitted work"); return nil }))
}

func TestRawDispatchKeepsSlotsBusyWhileOtherStreamsCommit(t *testing.T) {
	refs := make([]ExecutionRef, 8)
	for i := range refs {
		refs[i].StreamID = int64(i + 1)
	}
	slots := make(chan struct{}, 4)
	committing := make(chan struct{}, 8)
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	done := make(chan error, 1)
	go func() {
		done <- dispatchRawStreams(context.Background(), refs, cap(slots), func(ExecutionRef) error {
			slots <- struct{}{}
			// The real executor releases its slot before business SQL commits.
			<-slots
			committing <- struct{}{}
			<-release
			return nil
		})
	}()
	for range len(refs) {
		select {
		case <-committing:
		case <-time.After(5 * time.Second):
			t.Fatal("SQL waits prevented independent Streams from using free executor slots")
		}
	}
	unblock()
	require.NoError(t, <-done)
}
