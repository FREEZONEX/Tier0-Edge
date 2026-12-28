package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
	"backend/internal/streamexec"
	"github.com/google/uuid"
)

type storageAppendWindowMeasureKey struct{}

type storageAppendWindowMeasure struct {
	loaded *storageSaturation
	limit  int
}

// A durable page is canonicalized by PostgreSQL before its first send. The same
// stored rows and batch identity are used after restart or capability changes.
func (s *Service) appendCollectionStorageWindow(ctx context.Context, window repo.CollectionStorageWindow, intent unsmeta.CollectionStorageWindow, freshlyMerged bool) error {
	var page repo.CollectionStorageWindowPage
	// The merge transaction verified that no page exists under this lease.
	if !freshlyMerged {
		var err error
		page, err = repo.NextCollectionStorageWindowPage(ctx, window)
		if err != nil {
			return err
		}
	}
	conn, err := s.deliveryConnection(intent.Policy.CenterID, intent.Policy.TargetCollectionID, intent.Policy.CollectionID)
	if err != nil {
		return err
	}
	s.storageCollectionLimits(ctx, conn, intent.Policy.TargetCollectionID)
	if windowTransport := s.storageTransport(conn).window; conn.CenterTLSFingerprint != "" && windowTransport != nil {
		ctx, err = windowTransport(s, ctx, conn)
		if err != nil {
			return err
		}
	}
	reject := func(page repo.CollectionStorageWindowPage, body json.RawMessage, code string) (repo.CollectionStorageWindowPage, error) {
		identity := intent.Samples[page.OffsetIndex]
		if len(body) == 0 {
			body = json.RawMessage(`null`)
		}
		payload, err := json.Marshal([]storageSampleAppendRow{{RecordID: identity.RecordID, Time: identity.Time, Quality: identity.Quality, Sample: body}})
		if err != nil {
			return page, err
		}
		page.BatchID = uuid.NewSHA1(uuid.NameSpaceOID, []byte(fmt.Sprintf("sample-window/%s/%d", window.WindowID, page.OffsetIndex))).String()
		page.Payload = payload
		if err := repo.RejectCollectionStorageWindowSample(ctx, window, page, code); err != nil {
			return page, err
		}
		return repo.NextCollectionStorageWindowPage(ctx, window)
	}
	for page.OffsetIndex < len(intent.Samples) {
		if page.BatchID == "" {
			limits := s.storageCollectionLimits(ctx, conn, intent.Policy.TargetCollectionID)
			// A bounded source read also caps transient JSONB expansion. Wire size
			// is measured separately before freezing the exact selected prefix.
			limit := min(repo.MaxCollectionStorageSampleBatch, limits.Sample)
			if limit <= 0 {
				return repo.ErrInvalidArgument
			}
			bodies, readErr := unsmeta.CollectionStorageWindowPage(ctx, intent, page.OffsetIndex, limit)
			if readErr != nil {
				if errors.Is(readErr, unsmeta.ErrData) || errors.Is(readErr, unsmeta.ErrCollectionStorageWindowSampleMissing) {
					code := "SOURCE_SAMPLE_EXCEEDS_APPEND_LIMIT"
					if errors.Is(readErr, unsmeta.ErrCollectionStorageWindowSampleMissing) {
						code = "SOURCE_SAMPLE_MISSING"
					}
					page, err = reject(page, nil, code)
					if err != nil {
						return err
					}
					continue
				}
				return readErr
			}
			payload, count, encodeErr := storageWindowPagePayload(intent, page.OffsetIndex, bodies, limits.MaxRequestBytes)
			if encodeErr != nil {
				return encodeErr
			}
			if count == 0 {
				if len(bodies) == 0 {
					return repo.ErrConflict
				}
				page, err = reject(page, bodies[0], "SOURCE_SAMPLE_EXCEEDS_APPEND_LIMIT")
				if err != nil {
					return err
				}
				continue
			}
			page.BatchID = uuid.NewSHA1(uuid.NameSpaceOID, []byte(fmt.Sprintf("sample-window/%s/%d", window.WindowID, page.OffsetIndex))).String()
			page.SampleCount, page.Payload = count, payload
			page, err = repo.FreezeCollectionStorageWindowPage(ctx, window, page)
			if err != nil {
				return err
			}
		}
		current, err := s.deliveryConnection(intent.Policy.CenterID, intent.Policy.TargetCollectionID, intent.Policy.CollectionID)
		if err != nil {
			return err
		}
		if current != conn || !s.storagePageTrustCurrent(ctx) {
			return repo.ErrConflict
		}
		samples, err := json.Marshal(json.RawMessage(page.Payload))
		if err != nil {
			return err
		}
		sentAt := time.Now()
		ack, err := s.sendStorageSampleAppendBody(ctx, conn, intent.Policy.TargetCollectionID, intent.Policy.CollectionID, page.BatchID, samples, page.SampleCount)
		if err != nil {
			return err
		}
		result, _ := json.Marshal(ack)
		nextOffset := page.OffsetIndex + page.SampleCount
		final := nextOffset == len(intent.Samples)
		ackStarted := time.Now()
		if err := repo.AcknowledgeCollectionStorageWindowPage(ctx, window, page, len(ack.Failures) > 0, final, result); err != nil {
			return err
		}
		streamexec.ObservePhase(ctx, "fleet-edge-window-page-ack", ackStarted, ack.Count-len(ack.Failures))
		if measure, ok := ctx.Value(storageAppendWindowMeasureKey{}).(*storageAppendWindowMeasure); ok {
			if len(ack.Failures) > 0 {
				measure.loaded.pause(false, true)
			} else {
				measure.loaded.confirmed(&s.storageWindow, storageSampleWindowKey(conn), measure.limit, ack.Count, len(samples), sentAt)
			}
		}
		if final {
			return nil
		}
		page = repo.CollectionStorageWindowPage{OffsetIndex: nextOffset}
	}
	// No per-Sample cleanup proof is manufactured here. The durable manifest and
	// authenticated result remain available for the separate retention rollout.
	return repo.FinishCollectionStorageWindowAppend(ctx, window)
}

// Each row is encoded once for both the byte budget and immutable page body.
// Concatenating complete JSON objects produces exactly the prior slice Marshal
// encoding; PostgreSQL still canonicalizes the frozen page before its first send.
func storageWindowPagePayload(intent unsmeta.CollectionStorageWindow, offset int, bodies []json.RawMessage, maxBytes int) ([]byte, int, error) {
	if offset < 0 || offset > len(intent.Samples)-len(bodies) || maxBytes < 1 {
		return nil, 0, repo.ErrInvalidArgument
	}
	payload := make([]byte, 1, min(maxBytes, 4096))
	payload[0] = '['
	count := 0
	bytes := 2048 + len(intent.Policy.CollectionID) + len(intent.Policy.TargetCollectionID)
	for i, body := range bodies {
		identity := intent.Samples[offset+i]
		row := storageSampleAppendRow{RecordID: identity.RecordID, Time: identity.Time, Quality: identity.Quality, Sample: body}
		encoded, err := json.Marshal(row)
		if err != nil {
			return nil, 0, err
		}
		if len(encoded) > repo.MaxCollectionStorageValueBytes || bytes+len(encoded)+1 > maxBytes {
			break
		}
		bytes += len(encoded) + 1
		if count > 0 {
			payload = append(payload, ',')
		}
		payload = append(payload, encoded...)
		count++
	}
	if count == 0 {
		return nil, 0, nil
	}
	return append(payload, ']'), count, nil
}

// Staging freezes the exact wire page, so negotiate its limits first. The
// pending source markers retain ownership while their destination is offline.
func (s *Service) stageCollectionStorageBackfillAppend(ctx context.Context) (int, error) {
	binding, err := repo.NextCollectionSampleBackfillBinding(ctx)
	if err != nil || binding.ID == "" {
		return 0, err
	}
	return s.stageBoundStorageBackfill(ctx, binding)
}
func (s *Service) stageBoundStorageBackfill(ctx context.Context, binding repo.CollectionSampleBackfillBinding) (int, error) {
	var policy repo.CollectionStoragePolicy
	if err := json.Unmarshal(binding.Policy, &policy); err != nil {
		return 0, err
	}
	policy, err := repo.ResolveCollectorStoragePolicy(ctx, policy)
	if errors.Is(err, repo.ErrStorageDefinitionPending) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	conn, err := s.deliveryConnection(policy.CenterID, policy.TargetCollectionID, policy.CollectionID)
	if err != nil {
		return 0, err
	}
	limits := s.storageCollectionLimits(ctx, conn, policy.TargetCollectionID)
	if binding.HasMarkers && binding.HasBatches {
		batchFirst, err := repo.CollectionSampleBackfillBatchFirst(ctx, binding.ID)
		if err != nil {
			return 0, err
		}
		if batchFirst {
			return unsmeta.StageCollectionStorageBackfillBatchWindow(ctx, binding.ID, collectionStorageBackfillPageSize(limits), limits.MaxRequestBytes)
		}
	}
	if binding.HasMarkers {
		count, err := unsmeta.StageCollectionStorageBackfillWindow(ctx, binding.ID, collectionStorageBackfillPageSize(limits), limits.MaxRequestBytes)
		if err != nil || count > 0 || !binding.HasBatches {
			return count, err
		}
	}
	if binding.HasBatches {
		return unsmeta.StageCollectionStorageBackfillBatchWindow(ctx, binding.ID, collectionStorageBackfillPageSize(limits), limits.MaxRequestBytes)
	}
	return 0, nil
}

func collectionStorageBackfillPageSize(limits storageBatchLimits) int {
	return min(repo.MaxCollectionSampleBackfillRows, limits.Sample)
}
