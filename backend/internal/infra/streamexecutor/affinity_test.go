package streamexecutor

// 亲和只影响复用命中率，不扩容槽位；繁忙槽位允许有界等待后使用其他空闲槽。
import (
	"context"
	"fmt"
	"math/bits"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestExecutorAffinityIsStableBalancedAndBounded(t *testing.T) {
	client := New("/one,/two,/three,/four")
	selected := map[string]*http.Client{}
	counts := map[*http.Client]int{}
	for i := 0; i < 8; i++ {
		scope := fmt.Sprint(i)
		slot, release, err := client.acquireScoped(context.Background(), scope)
		require.NoError(t, err)
		selected[scope] = slot
		counts[slot]++
		release()
	}
	for _, count := range counts {
		require.Equal(t, 2, count)
	}
	for scope, want := range selected {
		slot, release, err := client.acquireScoped(context.Background(), scope)
		require.NoError(t, err)
		require.Same(t, want, slot)
		release()
	}
	for i := 8; i < 100; i++ {
		_, release, err := client.acquireScoped(context.Background(), fmt.Sprint(i))
		require.NoError(t, err)
		release()
	}
	require.Len(t, client.routes, 8)
	require.Len(t, client.routeOrder, 8)
	require.Equal(t, 4, availableSlots(client))
	require.Empty(t, client.admission)
}

func TestExecutorAffinityDoesNotStrandFreeSlots(t *testing.T) {
	client := New("/one,/two")
	first, release, err := client.acquireScoped(context.Background(), "busy")
	require.NoError(t, err)
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	other, releaseOther, err := client.acquireScoped(ctx, "busy")
	require.NoError(t, err)
	defer releaseOther()
	require.NotSame(t, first, other)
}

func TestExecutorAcquiresAndReusesAllConfiguredSlots(t *testing.T) {
	paths := make([]string, maxExecutorSlots)
	for i := range paths {
		paths[i] = fmt.Sprintf("/executor/%d.sock", i)
	}
	client := New(strings.Join(paths, ","))
	require.Equal(t, maxExecutorSlots, client.ExecutionSlots())

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	for i := range paths {
		slot, release, err := client.acquire(ctx)
		require.NoError(t, err)
		require.Same(t, client.slots[i], slot)
		release()
	}
	releases := make([]func(), len(paths))
	for i := range releases {
		slot, release, err := client.acquire(ctx)
		require.NoError(t, err)
		require.Same(t, client.slots[i], slot)
		releases[i] = release
	}
	require.Zero(t, availableSlots(client))
	releases[len(releases)-1]()
	slot, release, err := client.acquire(ctx)
	require.NoError(t, err)
	require.Same(t, client.slots[len(paths)-1], slot)
	release()
	for _, release := range releases {
		release()
	}
	require.Equal(t, maxExecutorSlots, availableSlots(client))
	require.Empty(t, client.admission)
}

func availableSlots(client *Client) int {
	client.poolMu.Lock()
	defer client.poolMu.Unlock()
	total := 0
	for _, word := range client.available {
		total += bits.OnesCount64(word)
	}
	return total
}
