package cluster

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"sync"
	"time"

	"backend/internal/fleetlink"
	"backend/internal/repo"
	"github.com/zeromicro/go-zero/core/logx"
)

type windowOutcome struct {
	key string
	err error
	at  time.Time
}

// Count durable page acknowledgements only while all slots are occupied.
// Sending, ACK persistence and refill may overlap on different workers. A
// single clock for the whole pool excludes refill gaps and parallel time.
type storageSaturation struct {
	mu   sync.Mutex
	live int
	key  string
	storageWindowSample
	busySince time.Time
	pages     int
	delay     time.Duration
}

func (l *storageSaturation) reset() {
	l.key = ""
	l.storageWindowSample = storageWindowSample{}
	l.busySince = time.Time{}
	l.pages, l.delay = 0, 0
}

func (l *storageSaturation) dispatch(key string, limit int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.live++
	if l.live != limit {
		return
	}
	at := time.Now()
	if l.key != key || l.Window != limit || l.StartedAt.IsZero() {
		l.reset()
		l.key = key
		l.storageWindowSample = storageWindowSample{Window: limit, StartedAt: at, Saturated: true, Backlogged: true}
	}
	if l.busySince.IsZero() {
		l.busySince = at
	}
}

func (l *storageSaturation) pause(completed, discard bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if completed {
		l.live--
	}
	if discard {
		l.reset()
		return
	}
	if !l.busySince.IsZero() {
		l.LoadedFor += time.Since(l.busySince)
		l.busySince = time.Time{}
	}
}

func (l *storageSaturation) confirmed(c *storageWindowController, key string, limit int, items, bytes int, sentAt time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.busySince.IsZero() || l.key == "" || l.key != key || limit != l.Window {
		return
	}
	now := time.Now()
	l.AckedItems += int64(items)
	l.AckedBytes += int64(bytes)
	l.pages++
	l.delay += now.Sub(sentAt)
	l.LoadedFor += now.Sub(l.busySince)
	l.busySince = now
	if l.LoadedFor >= storageWindowMinLoaded {
		l.At = now
		l.MeanReceiptDelay = l.delay / time.Duration(l.pages)
		c.Observe(key, l.storageWindowSample)
		l.reset()
	}
}

func (s *Service) runCollectionStorageWindowExpander(ctx context.Context) {
	worker := fmt.Sprintf("window-expander-%d", os.Getpid())
	w := s.storageSignals()
	done := make(chan windowOutcome, storageWindowMax)
	active := 0
	defer func() {
		for active > 0 {
			<-done
			active--
		}
	}()
	var loaded storageSaturation
	var prefetch storageWindowClaimPrefetch
	var backoff time.Time
	var pausedKey string
	complete := func(result windowOutcome) {
		active--
		if storagePeerBusy(result.err) {
			delay := max(250*time.Millisecond, sampleRetryHint(result.err))
			if until := result.at.Add(delay); until.After(backoff) {
				pausedKey, backoff = result.key, until
			}
		}
		if result.err == nil {
			w.capacityAvailable()
		}
	}
	for ctx.Err() == nil {
		// Account for all completions already waiting before claiming free slots.
		for len(done) > 0 {
			complete(<-done)
		}
		limit, center, key, limits := s.collectionStorageWindowClaimLimit()
		free := limit - active
		if key != pausedKey {
			backoff = time.Time{}
		}
		if free > 0 && !time.Now().Before(backoff) {
			started := time.Now()
			fetch := prefetch.limit(key, started, free, limits.Sample)
			claim, cancel := context.WithTimeout(ctx, 5*time.Second)
			windows, err := repo.ClaimCollectionStorageAppendWindows(claim, worker, fetch, collectionStorageWindowLock.Milliseconds(), center)
			cancel()
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				loaded.pause(false, true)
				logx.WithContext(ctx).Errorf("collection storage window claim failed: %v", err)
				backoff, pausedKey = time.Now().Add(time.Second), key
			} else {
				prefetch.observe(time.Now(), time.Since(started), free, fetch, windows)
				work := planCollectionStorageWindows(ctx, windows, free, limits.Sample, limits.MaxRequestBytes)
				for _, item := range work {
					active++
					loaded.dispatch(key, limit)
					go func(group collectionStorageWindowWork) {
						result := windowOutcome{key: key}
						measure := storageAppendWindowMeasure{loaded: &loaded, limit: limit}
						delivery := context.WithValue(ctx, storageAppendWindowMeasureKey{}, &measure)
						result.err = s.deliverCollectionStorageWindowWork(delivery, group)
						loaded.pause(true, result.err != nil)
						result.at = time.Now()
						done <- result
					}(item)
				}
				if active < limit && len(windows) == fetch && len(work) > 0 {
					continue
				} else if active < limit {
					loaded.pause(false, true)
					delay := storageDue(repo.NextStorageWindow(ctx, time.Since(started)))
					timer := time.NewTimer(delay)
					select {
					case <-ctx.Done():
					case <-w.window:
					case <-timer.C:
					case outcome := <-done:
						complete(outcome)
					}
					timer.Stop()
					continue
				}
			}
		}
		if active >= limit {
			select {
			case <-ctx.Done():
			case value := <-done:
				complete(value)
			}
		} else if wait := time.Until(backoff); wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
			case value := <-done:
				complete(value)
			case <-timer.C:
			}
			timer.Stop()
		}
	}
}

func sampleRetryHint(err error) time.Duration {
	var peer *fleetPeerError
	if errors.As(err, &peer) {
		return peer.RetryAfter
	}
	return 0
}

// A transport error never changes the durable batch or its membership.
// Definitive per-member failures are recorded by Acknowledge... instead.
func sampleWindowRetry(ctx context.Context, err error, attempt int) (string, time.Duration) {
	base, ceiling := 250*time.Millisecond, 30*time.Second
	code := "FLEET_SAMPLE_RETRY"
	var netErr net.Error
	switch {
	case storagePeerBusy(err) || sampleRetryHint(err) > 0:
		code, base, ceiling = "FLEET_SAMPLE_BUSY", time.Second, time.Minute
	case errors.Is(err, ErrUnauthorized) || errors.Is(err, ErrFleetAuthorizationRevoked):
		code, base, ceiling = "FLEET_SAMPLE_AUTHORIZATION", 30*time.Second, storageRecoveryInterval
	case errors.Is(err, repo.ErrStorageDefinitionPending) || errors.Is(err, ErrFleetDefinitionPending):
		code, base, ceiling = "FLEET_SAMPLE_DEFINITION_PENDING", 5*time.Second, time.Minute
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errStorageBatchReceipt):
		code = "FLEET_SAMPLE_UNCONFIRMED"
	case errors.Is(err, ErrFleetPeerUnavailable) || errors.Is(err, fleetlink.ErrOffline) || errors.As(err, &netErr) || errors.Is(err, os.ErrNotExist):
		code, base, ceiling = "FLEET_SAMPLE_DISCONNECTED", time.Second, 2*time.Minute
	case errors.Is(err, errStorageReplyLost):
		code = "FLEET_SAMPLE_UNCONFIRMED"
	}
	capDelay := min(ceiling, base<<min(10, max(0, attempt-1)))
	return code, max(sampleRetryHint(err), capDelay*3/4+rand.N(capDelay/4))
}

func retryCollectionStorageWindow(ctx context.Context, window repo.CollectionStorageWindow, err error) error {
	if err == nil {
		return nil
	}
	attempts := window.Attempts + 1
	code, delay := sampleWindowRetry(ctx, err, attempts)
	if e := repo.RetryStorageWindowAfter(ctx, window, attempts, delay, code); e != nil && ctx.Err() == nil {
		logx.WithContext(ctx).Errorf("collection storage window retry failed window=%s err=%v", window.WindowID, e)
	}
	if attempts == 1 || attempts%10 == 0 {
		logx.WithContext(ctx).Errorf("collection storage window deferred window=%s attempts=%d code=%s", window.WindowID, attempts, code)
	}
	return err
}
