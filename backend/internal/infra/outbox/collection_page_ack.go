package outbox

import (
	"context"
	"time"

	"backend/internal/repo"
	"backend/internal/streamexec"
)

type collectionPageKey struct{}

type pendingPageAck struct {
	events []repo.OutboxEvent
	done   chan bool
}

// Only complete, authenticated Center pages enter this queue. A negotiated
// head lease can persist two disjoint tails while its real head remains pending.
// An uncertain local commit goes back through normal completion.
type collectionPageAcks struct {
	store      *repo.OutboxRepo
	pending    []pendingPageAck
	persisted  map[string]bool
	onComplete func(int)
}

// ObserveCollectionBatchAcknowledged reports durable progress after all page
// confirmations and the worker's final head completion have returned.
func ObserveCollectionBatchAcknowledged(ctx context.Context, observe func(int)) {
	if pages, _ := ctx.Value(collectionPageKey{}).(*collectionPageAcks); pages != nil {
		pages.onComplete = observe
	}
}

// The first negotiated page enables read-ahead for this destination, including
// a peer registered or switched after the worker started.
func PrefetchCollectionPages(ctx context.Context, centerID string, samples, records, streams int) {
	if pages, _ := ctx.Value(collectionPageKey{}).(*collectionPageAcks); pages != nil {
		pages.store.PrefetchStoragePages(centerID, samples, records, streams)
	}
}

func ConfirmCollectionPage(ctx context.Context, page []repo.OutboxEvent, final bool) {
	confirmCollectionPage(ctx, page, final, true)
}

// Replication batch ACKs record their retention evidence separately. Keeping
// a full final page together avoids extra transactions for point proof work.
func ConfirmReplicatedSamplePage(ctx context.Context, page []repo.OutboxEvent, final bool) {
	confirmCollectionPage(ctx, page, final, false)
}

func confirmCollectionPage(ctx context.Context, page []repo.OutboxEvent, final, splitProofs bool) {
	pages, _ := ctx.Value(collectionPageKey{}).(*collectionPageAcks)
	if pages == nil || len(page) == 0 {
		return
	}
	headLease := page[0].HeadLeaseID != 0
	// Small final pages can retire with the head. A full Sample page can
	// verify two disjoint tails on separate connections before retiring it.
	const parallelFinalAckMinSize = 1024
	// A partial final wire page can still contain thousands of confirmations.
	// Overlap its source proof checks after earlier pages have proved the lease.
	splitFinal := splitProofs && final && headLease && (len(page) >= 8192 || len(pages.pending) > 0 && len(page) >= parallelFinalAckMinSize)
	if final && (!headLease || len(pages.pending) == 0 && !splitFinal) {
		return
	}
	// The actual FIFO head fences all later rows in a head-only lease. Keep
	// its validated receipt for final completion while later pages are on
	// the wire. Other workers continue to see the same pending head.
	if headLease && page[0].ID == page[0].HeadLeaseID {
		page = page[1:]
	}
	if len(page) == 0 {
		return
	}
	limit := 1
	if headLease {
		limit = 2
	}
	if splitFinal {
		mid := len(page) / 2
		pages.enqueue(ctx, page[:mid], limit)
		page = page[mid:]
	}
	pages.enqueue(ctx, page, limit)
}

func (pages *collectionPageAcks) enqueue(ctx context.Context, page []repo.OutboxEvent, limit int) {
	for len(pages.pending) >= limit {
		pages.finishFirst()
	}
	done := make(chan bool, 1)
	pages.pending = append(pages.pending, pendingPageAck{events: page, done: done})
	go func() {
		ok := false
		defer func() {
			if recovered := recover(); recovered != nil {
				markDoneErrorLog.Errorf(ctx, "outbox page completion panicked")
			}
			done <- ok
		}()
		start := time.Now()
		count, err := pages.store.CompleteClaimedOutboxBatch(ctx, page)
		ok = err == nil && count == int64(len(page))
		if ok {
			streamexec.ObservePhase(ctx, "outbox.ack", start, len(page))
		}
	}()
}

func (p *collectionPageAcks) wait() {
	for len(p.pending) > 0 {
		p.finishFirst()
	}
}

func (p *collectionPageAcks) finishFirst() {
	ack := p.pending[0]
	p.pending[0] = pendingPageAck{}
	p.pending = p.pending[1:]
	if <-ack.done {
		if p.persisted == nil {
			p.persisted = make(map[string]bool, len(ack.events))
		}
		for _, event := range ack.events {
			p.persisted[event.EventID] = true
		}
	}
}
