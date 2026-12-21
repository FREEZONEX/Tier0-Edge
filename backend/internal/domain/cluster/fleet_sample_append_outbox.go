package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"backend/internal/infra/outbox"
	"backend/internal/repo"
	"backend/internal/streamexec"
)

type storageAppendOutboxPage struct {
	events  []repo.OutboxEvent
	samples json.RawMessage
}

func (s *Service) deliverSeparatedCollectionStorage(ctx context.Context, conn storageConnection, group []repo.OutboxEvent, policy repo.CollectionStoragePolicy, results map[string]error) {
	if page := s.storageTransport(conn).page; conn.CenterTLSFingerprint != "" && page != nil {
		pageCtx, closePool, err := page(s, ctx, conn)
		if err != nil {
			results[group[0].EventID] = err
			return
		}
		defer closePool()
		ctx = pageCtx
	}
	limits := s.storageCollectionLimits(ctx, conn, policy.TargetCollectionID)
	recordLimits := s.storageSendLimits(conn)
	key := storageSampleWindowKey(conn)
	outbox.PrefetchCollectionPages(ctx, conn.CenterID, storageCollectionPrefetch(limits, s.storageWindow.Limit(key, time.Now())))
	pages, records := splitStorageAppendOutbox(group, policy, limits, results)
	var recordDone chan map[string]error
	if len(records) != 0 {
		recordDone = make(chan map[string]error, 1)
		go func() {
			recordResults := make(map[string]error, len(records))
			defer func() {
				if recover() != nil {
					recordResults[records[0].EventID] = errors.New(storageCommitUnconfirmed)
				}
				recordDone <- recordResults
			}()
			s.deliverSeparatedStorageRecords(ctx, conn, records, policy, recordLimits, recordResults)
		}()
	}
	s.deliverStorageAppendOutboxPages(ctx, conn, policy, pages, len(group), results)
	if recordDone != nil {
		for id, err := range <-recordDone {
			results[id] = err
		}
	}
}

func splitStorageAppendOutbox(events []repo.OutboxEvent, policy repo.CollectionStoragePolicy, limits storageBatchLimits, results map[string]error) ([]storageAppendOutboxPage, []repo.OutboxEvent) {
	blank := strings.Repeat("0", 64)
	overhead := len(storageJSON(map[string]any{"resourceId": policy.TargetCollectionID, "payload": map[string]any{
		"action": storageSampleAppendAction, "appendBatch": storageSampleAppendBatch{BatchID: blank, SourceCollectionID: policy.CollectionID, Hash: blank, Samples: json.RawMessage("[]")},
	}})) - 2
	var pages []storageAppendOutboxPage
	var records []repo.OutboxEvent
	page := storageAppendOutboxPage{samples: json.RawMessage{'['}}
	flush := func() {
		if len(page.events) != 0 {
			page.samples = append(page.samples, ']')
			pages = append(pages, page)
			page = storageAppendOutboxPage{samples: json.RawMessage{'['}}
		}
	}
	for _, event := range events {
		var delivery repo.CollectionStorageDelivery
		if json.Unmarshal(event.Payload, &delivery) != nil || delivery.EventID != event.EventID {
			results[event.EventID] = repo.CollectionMemberFailure{Status: "rejected", Code: "INVALID_DATA"}
			continue
		}
		if delivery.Policy != policy {
			break
		}
		if delivery.Kind != "sample" {
			records = append(records, event)
			continue
		}
		var row storageSampleAppendRow
		if json.Unmarshal(delivery.Value, &row) != nil {
			results[event.EventID] = repo.CollectionMemberFailure{Status: "rejected", Code: "INVALID_DATA"}
			continue
		}
		row.LegacyEventID, row.LegacyHash = delivery.EventID, storageDeliveryHash(delivery)
		encoded, err := json.Marshal(row)
		if err != nil || len(encoded)+overhead+2 > limits.MaxRequestBytes {
			results[event.EventID] = repo.CollectionMemberFailure{Status: "rejected", Code: "SAMPLE_TOO_LARGE"}
			continue
		}
		if len(page.events) == limits.Sample || len(page.samples)+len(encoded)+overhead+2 > limits.MaxRequestBytes {
			flush()
		}
		if len(page.events) != 0 {
			page.samples = append(page.samples, ',')
		}
		page.samples = append(page.samples, encoded...)
		page.events = append(page.events, event)
	}
	flush()
	return pages, records
}

func (s *Service) deliverSeparatedStorageRecords(ctx context.Context, conn storageConnection, records []repo.OutboxEvent, policy repo.CollectionStoragePolicy, limits storageBatchLimits, results map[string]error) {
	earlier, err := repo.EarlierCollectionStorageRecordDelivery(ctx, records[0].AggregateID, records[0].ID, policy)
	if err != nil || earlier {
		results[records[0].EventID] = errors.New("WAITING_FOR_PRIOR_RECORD_DELIVERY")
		return
	}
	memberMode := s.storageMemberReceipts(ctx, conn, policy.TargetCollectionID)
	for len(records) != 0 && ctx.Err() == nil {
		batch := buildStorageBatch(records, conn.CenterID, limits, memberMode)
		if len(batch) == 0 {
			results[records[0].EventID] = ErrInvalid
			return
		}
		for i, item := range batch {
			sample, projection, err := splitStoredRecordProjection(item)
			if err != nil {
				results[records[i].EventID] = err
				return
			}
			if projection == nil {
				continue
			}
			if i == 0 {
				blocked, lookupErr := repo.BlockedCollectionStorageEvents(ctx, projection.Record.Policy, records[:1])
				if lookupErr != nil {
					err = lookupErr
				} else {
					err = s.deliverStoredRecordProjection(ctx, conn, *projection, sample, blocked[projection.Record.EventID])
				}
				results[records[0].EventID] = err
				if err != nil {
					return
				}
				records = records[1:]
				batch = nil
			} else {
				batch = batch[:i]
			}
			break
		}
		if len(batch) == 0 {
			continue
		}
		page := records[:len(batch)]
		s.deliverStorageMembers(ctx, conn, page, batch, memberMode, results)
		for _, event := range page {
			if err, ok := results[event.EventID]; !ok || err != nil {
				return
			}
		}
		records = records[len(page):]
	}
}

func (s *Service) deliverStorageAppendOutboxPages(ctx context.Context, conn storageConnection, policy repo.CollectionStoragePolicy, pages []storageAppendOutboxPage, groupCount int, results map[string]error) {
	if len(pages) == 0 {
		return
	}
	type pageResult struct {
		page storageAppendOutboxPage
		ack  storageSampleAppendAck
		err  error
		took time.Duration
	}
	finished := make(chan pageResult, storageWindowMax)
	key := storageSampleWindowKey(conn)
	started := time.Now()
	initial := s.storageWindow.Limit(key, started)
	backlogged := len(pages) > initial
	var active, inFlightBytes, confirmed, confirmedPages, confirmedBytes int
	var elapsed time.Duration
	stopped := false
	for len(pages) > 0 || active > 0 {
		for !stopped && len(pages) > 0 && active < s.storageWindow.Limit(key, time.Now()) && ctx.Err() == nil {
			page := pages[0]
			if active > 0 && inFlightBytes+len(page.samples) > storageSampleInFlightBytes {
				break
			}
			current, err := s.deliveryConnection(policy.CenterID, policy.TargetCollectionID, policy.CollectionID)
			if err != nil || current != conn || !s.storagePageTrustCurrent(ctx) {
				results[page.events[0].EventID] = errors.New("WAITING_FOR_COLLECTION_CONNECTION")
				stopped = true
				break
			}
			if until := page.events[0].LockedUntilTime; until != 0 && time.Until(time.UnixMilli(until)) < 21*time.Second {
				stopped = true
				break
			}
			pages = pages[1:]
			active++
			inFlightBytes += len(page.samples)
			streamexec.ObservePhase(ctx, "fleet-edge-inflight", time.Now(), active)
			go func() {
				start := time.Now()
				result := pageResult{page: page}
				defer func() {
					if recover() != nil {
						result.err = errors.New(storageCommitUnconfirmed)
					}
					result.took = time.Since(start)
					finished <- result
				}()
				result.ack, result.err = s.sendStorageSampleAppendBody(ctx, conn, policy.TargetCollectionID, policy.CollectionID, "", page.samples, len(page.events))
			}()
		}
		if active == 0 {
			break
		}
		result := <-finished
		active--
		inFlightBytes -= len(result.page.samples)
		if result.err != nil {
			results[result.page.events[0].EventID] = result.err
			stopped = true
			if signal := storageDeliveryCongestion(ctx, result.err); signal != 0 {
				s.storageWindow.Observe(key, storageWindowSample{At: time.Now(), Congestion: signal})
			}
			continue
		}
		if err := recordStorageAppendOutboxOutcome(ctx, policy.Mode, result.page.events, result.ack, results); err != nil {
			results[result.page.events[0].EventID] = err
			stopped = true
			continue
		}
		if len(result.ack.Failures) == 0 {
			confirmed += len(result.page.events)
			confirmedBytes += len(result.page.samples)
			confirmedPages++
			elapsed += result.took
			outbox.ConfirmReplicatedSamplePage(ctx, result.page.events, confirmed == groupCount)
		}
	}
	if confirmed != groupCount || confirmedPages == 0 || !backlogged || stopped {
		return
	}
	outbox.ObserveCollectionBatchAcknowledged(ctx, func(persisted int) {
		if persisted != confirmed {
			return
		}
		now := time.Now()
		limit := s.storageWindow.Observe(key, storageWindowSample{At: now, StartedAt: started, Window: initial,
			LoadedFor: now.Sub(started), AckedItems: int64(persisted), AckedBytes: int64(confirmedBytes),
			MeanReceiptDelay: elapsed / time.Duration(confirmedPages), Backlogged: true, Saturated: true})
		outbox.PrefetchCollectionPages(ctx, conn.CenterID, storageCollectionPrefetch(s.storageSendLimits(conn), limit))
	})
}

func recordStorageAppendOutboxOutcome(ctx context.Context, mode string, events []repo.OutboxEvent, ack storageSampleAppendAck, results map[string]error) error {
	var accepted []string
	if mode == "both" {
		accepted = make([]string, 0, len(events)-len(ack.Failures))
	}
	failures := ack.Failures
	for i, event := range events {
		if len(failures) != 0 && failures[0].Index == i {
			failures = failures[1:]
			continue
		}
		if accepted != nil {
			accepted = append(accepted, event.EventID)
		}
	}
	if err := repo.RecordCollectionLegacySampleBatchAck(ctx, ack.BatchID, accepted); err != nil {
		return err
	}
	for _, event := range events {
		results[event.EventID] = nil
	}
	for _, failure := range ack.Failures {
		results[events[failure.Index].EventID] = repo.CollectionMemberFailure{Status: "rejected", Code: failure.Code}
	}
	return nil
}
