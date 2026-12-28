package cluster

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"backend/internal/domain/license"
	"backend/internal/repo"
)

const storageRecoveryInterval = 5 * time.Minute

type storageSignals struct {
	definition, verifyDefinitions                         chan struct{}
	window, outbox, backfill, capacity, record, retention chan struct{}
	recordPage                                            chan struct{}
	reconnect                                             chan string
	blocked                                               atomic.Bool
}

func (s *Service) storageSignals() *storageSignals {
	s.storageOnce.Do(func() {
		signals := &s.storageWake
		signals.definition = make(chan struct{}, 1)
		signals.verifyDefinitions = make(chan struct{}, 1)
		signals.window = make(chan struct{}, 1)
		signals.outbox = make(chan struct{}, 1)
		signals.recordPage = make(chan struct{}, 1)
		signals.backfill = make(chan struct{}, 1)
		signals.capacity = make(chan struct{}, 1)
		signals.record = make(chan struct{}, 1)
		signals.retention = make(chan struct{}, 1)
		signals.reconnect = make(chan string, 1)
	})
	return &s.storageWake
}

func signalStorage(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (w *storageSignals) wake(kind string) {
	switch kind {
	case "startup":
		signalStorage(w.verifyDefinitions)
		w.capacityAvailable()
		signalStorage(w.window)
		signalStorage(w.outbox)
		signalStorage(w.backfill)
		signalStorage(w.record)
		signalStorage(w.retention)
	case "selection":
		signalStorage(w.verifyDefinitions)
	case "definition":
		signalStorage(w.definition)
	case "mapping":
		w.capacityAvailable()
		signalStorage(w.backfill)
		signalStorage(w.record)
	case "window":
		signalStorage(w.window)
	case "outbox":
		signalStorage(w.outbox)
	case "backfill":
		signalStorage(w.backfill)
	case "record":
		signalStorage(w.record)
	case "retention":
		signalStorage(w.retention)
	}
}

func storageWait(ctx context.Context, wake <-chan struct{}, delay time.Duration) {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-wake:
	case <-timer.C:
	}
}

func storageDue(delay time.Duration, pending bool, err error) time.Duration {
	if err != nil {
		return 5 * time.Second
	}
	if !pending {
		return storageRecoveryInterval
	}
	return max(100*time.Millisecond, min(delay, storageRecoveryInterval))
}

func (s *Service) listenStorage(ctx context.Context) {
	w := s.storageSignals()
	backoff := time.Second
	for ctx.Err() == nil {
		start := time.Now()
		err := repo.ListenCollectionStorage(ctx, w.wake)
		if ctx.Err() != nil {
			return
		}
		if time.Since(start) > time.Minute {
			backoff = time.Second
		}
		if err != nil {
			storageBackfillLog.Errorf(ctx, "Fleet storage notification interrupted, reconnecting in %s", backoff)
		}
		// Keep a bounded fallback if a database proxy refuses LISTEN.
		storageWait(ctx, nil, backoff)
		backoff = min(time.Minute, backoff*2)
		if ctx.Err() == nil {
			w.wake("startup")
		}
	}
}

func (s *Service) recoverStorageOnConnect(ctx context.Context) {
	w := s.storageSignals()
	// A single fallback probe for the whole pool of backfill workers.
	recovery := time.NewTicker(storageRecoveryInterval)
	defer recovery.Stop()
	signalStorage(w.backfill)
	for {
		select {
		case <-ctx.Done():
			return
		case <-recovery.C:
			signalStorage(w.backfill)
		case center := <-w.reconnect:
			retry, cancel := context.WithTimeout(ctx, 3*time.Second)
			err := errors.Join(repo.ResumeStorageWindows(retry, center), repo.ResumeDisconnectedRecords(retry, center))
			cancel()
			if err != nil && ctx.Err() == nil {
				storageBackfillLog.Errorf(ctx, "Fleet storage reconnect recovery failed: %v", err)
			}
			w.wake("startup")
		}
	}
}

// The shared Record and Stream outbox retains the existing head lease,
// delivery order and Stream holdoff. Only this instance opts into wakeups.
func (s *Service) waitForStorageOutbox(ctx context.Context, drained bool) {
	w := s.storageSignals()
	if drained {
		w.capacityAvailable()
	}
	storageWait(ctx, w.outbox, storageDue(repo.NextStorageOutbox(ctx)))
}

// The primary worker owns discovery and deadlines. A second sender sleeps
// until a Record claim actually saw another aggregate. On draining it hands
// newly exposed non-Record heads and failed attempts back to the primary.
func (s *Service) waitForRecordPage(ctx context.Context, drained bool) {
	w := s.storageSignals()
	if drained {
		w.capacityAvailable()
		signalStorage(w.outbox)
	}
	select {
	case <-ctx.Done():
	case <-w.recordPage:
	}
}

func (s *Service) runRecordPageSender(ctx context.Context) {
	s.waitForRecordPage(ctx, false)
	if ctx.Err() != nil {
		return
	}
	worker := s.storageSender(ctx, true)
	worker.Start(ctx)
	<-ctx.Done()
	worker.Stop()
}

func (s *Service) runStorageRecords(ctx context.Context) {
	w := s.storageSignals()
	for ctx.Err() == nil {
		delay := storageRecoveryInterval
		if !license.Default().IsHost() {
			work, cancel := context.WithTimeout(ctx, 20*time.Second)
			s.runCollectionStorageRecordBackfill(work)
			cancel()
			delay = storageDue(repo.NextStorageRecord(ctx))
		}
		storageWait(ctx, w.record, delay)
	}
}

func (s *Service) runStorageRetention(ctx context.Context) {
	w := s.storageSignals()
	for ctx.Err() == nil {
		work, cancel := context.WithTimeout(ctx, 20*time.Second)
		count, err := repo.ReconcileCollectionLegacySampleBatchAcks(work, 8)
		cancel()
		if err != nil && ctx.Err() == nil {
			storageBackfillLog.Errorf(ctx, "Fleet Sample legacy retention recovery failed: %v", err)
			storageWait(ctx, w.retention, 5*time.Second)
		} else if count < 8 {
			storageWait(ctx, w.retention, storageRecoveryInterval)
		}
	}
}

func (w *storageSignals) capacityAvailable() {
	if w.blocked.Swap(false) {
		signalStorage(w.capacity)
	}
}

// A single admission wakes one worker. Progress can enlist another worker
// without sending eight identical probes for every sparse collector write.
func (s *Service) runCollectionStorageBackfill(ctx context.Context) {
	w := s.storageSignals()
	retry := 100 * time.Millisecond
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case <-w.backfill:
		}
		for ctx.Err() == nil {
			binding, err := repo.NextCollectionSampleBackfillBinding(ctx)
			if ctx.Err() != nil {
				return
			}
			if err == nil && binding.ID == "" {
				retry = 100 * time.Millisecond
				// A competing backfill claimant can hold the short selection gate.
				// It continues draining; the next admission or recovery covers exit.
				break
			}
			var n int
			if err == nil {
				n, err = s.stageBoundStorageBackfill(ctx, binding)
			}
			if n > 0 && err == nil {
				retry = 100 * time.Millisecond
				signalStorage(w.backfill)
				continue
			}
			if err != nil && ctx.Err() == nil && !errors.Is(err, repo.ErrStorageBackfillBusy) {
				storageBackfillLog.Errorf(ctx, "collection storage backfill failed: %v", err)
			}
			// No binding, no quota or a locked point does not count as progress.
			// New writes cannot bypass a full budget. A successful delivery
			// or a new mapping can shorten the wait.
			w.blocked.Store(true)
			storageWait(ctx, w.capacity, retry)
			retry = min(time.Minute, 2*retry)
		}
	}
}
