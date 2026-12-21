package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
	"backend/internal/streamexec"
	"github.com/zeromicro/go-zero/core/logx"
)

type collectionStorageWindowWork struct {
	windows []repo.CollectionStorageWindow
	payload []byte
	intent  unsmeta.CollectionStorageWindow
}

// Small ready windows share a wire batch only before any page has been frozen.
// Every original Sample keeps the generation of its own collection transaction.
func planCollectionStorageWindows(ctx context.Context, candidates []repo.CollectionStorageWindow, slots, sampleLimit, maxBytes int) []collectionStorageWindowWork {
	if sampleLimit > 0 && len(candidates) > 1 {
		// UPDATE RETURNING can return leased windows out of ID order.
		sort.Slice(candidates, func(i, j int) bool { return candidates[i].ID < candidates[j].ID })
	}
	ready := make([]collectionStorageWindowWork, 0, min(slots, len(candidates)))
	for len(candidates) != 0 && len(ready) < slots {
		first := candidates[0]
		count := 1
		var payload []byte
		var merged unsmeta.CollectionStorageWindow
		// A full window is decoded once by its sender. It cannot benefit
		// from a speculative merge with the next window.
		if sampleLimit > 0 && len(candidates) > 1 && first.QueuedEvents < int64(sampleLimit) {
			var ok bool
			merged, ok = collectionStorageMergeIntent(first)
			if ok {
				bytes := collectionStorageWindowWireEstimate(first)
				for _, next := range candidates[1:min(len(candidates), repo.MaxCollectionStorageWindowMerge)] {
					nextBytes := collectionStorageWindowWireEstimate(next)
					if next.CollectionID != first.CollectionID || next.QueuedEvents > int64(sampleLimit-len(merged.Samples)) || bytes+nextBytes > int64(maxBytes) {
						break
					}
					intent, ok := collectionStorageMergeIntent(next)
					if !ok || intent.Policy != merged.Policy || len(merged.Samples)+len(intent.Samples) > sampleLimit {
						break
					}
					merged.Samples = append(merged.Samples, intent.Samples...)
					bytes += nextBytes
					count++
				}
			}
			if count > 1 {
				var err error
				payload, err = json.Marshal(merged)
				if err != nil {
					count = 1
				}
			}
		}
		ready = append(ready, collectionStorageWindowWork{windows: candidates[:count], payload: payload, intent: merged})
		candidates = candidates[count:]
	}
	releaseCollectionStorageWindows(ctx, candidates)
	return ready
}

func collectionStorageWindowWireEstimate(window repo.CollectionStorageWindow) int64 {
	// Queue accounting includes a local storage reservation. The page builder
	// measures the encoded request against the negotiated wire limit before freezing it.
	return max(int64(len(window.Payload)), window.QueuedBytes-window.QueuedEvents*repo.CollectionStorageWindowSampleAllowance)
}

func (s *Service) deliverCollectionStorageWindowWork(ctx context.Context, work collectionStorageWindowWork) error {
	first := work.windows[0]
	if len(work.windows) == 1 {
		return s.expandCollectionStorageWindow(ctx, first)
	}
	started := time.Now()
	window, err := repo.MergeCollectionStorageWindows(ctx, work.windows, work.payload)
	if err == nil {
		streamexec.ObservePhase(ctx, "fleet-edge-window-merge", started, int(window.QueuedEvents))
		err := s.appendCollectionStorageWindow(ctx, window, work.intent, true)
		return retryCollectionStorageWindow(ctx, window, err)
	}
	if errors.Is(err, repo.ErrConflict) {
		releaseCollectionStorageWindows(ctx, work.windows[1:])
		return s.expandCollectionStorageWindow(ctx, first)
	}
	// An uncertain commit can conceal a successful merge. Reload all affected
	// windows before sending a page based on their original membership.
	releaseCollectionStorageWindows(ctx, work.windows)
	logx.WithContext(ctx).Errorf("collection storage window merge failed: %v", err)
	return err
}

func releaseCollectionStorageWindows(ctx context.Context, windows []repo.CollectionStorageWindow) {
	if err := repo.ReleaseCollectionStorageWindows(ctx, windows); err != nil {
		logx.WithContext(ctx).Errorf("collection storage window release failed: %v", err)
	}
}

func collectionStorageMergeIntent(window repo.CollectionStorageWindow) (unsmeta.CollectionStorageWindow, bool) {
	var intent unsmeta.CollectionStorageWindow
	if window.Attempts != 0 || window.QueuedBytes <= 0 || json.Unmarshal(window.Payload, &intent) != nil ||
		intent.SourceBinding != "" || intent.Generation == "" || len(intent.Samples) == 0 {
		return intent, false
	}
	for i := range intent.Samples {
		if !unsmeta.ValidID(intent.Samples[i].RecordID) || intent.Samples[i].Time <= 0 {
			return intent, false
		}
		if intent.Samples[i].Generation == "" {
			intent.Samples[i].Generation = intent.Generation
		}
	}
	intent.Generation = ""
	return intent, true
}
