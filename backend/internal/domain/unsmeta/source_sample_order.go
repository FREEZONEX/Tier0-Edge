package unsmeta

import "context"

type sourceSampleOrderKey struct{}
type independentCollectorPartitionKey struct{}

func WithIndependentCollectorPartition(ctx context.Context) context.Context {
	return context.WithValue(ctx, independentCollectorPartitionKey{}, true)
}

type sourceWindowResult struct {
	locked    chan struct{}
	committed chan struct{}
	done      chan struct{}
	commitOK  bool
	ok        bool
}

// SourceSampleOrder lets a following local collector window start after the
// earlier one owns its receipts and all of its parent identities. Commit and
// post-commit delivery still finish in RAW order. Other operation types wait.
type SourceSampleOrder struct {
	prior *sourceWindowResult
	self  *sourceWindowResult
}

func OrderSourceSampleWindow(ctx context.Context, prior *SourceSampleOrder) (context.Context, *SourceSampleOrder) {
	order := &SourceSampleOrder{self: &sourceWindowResult{locked: make(chan struct{}), committed: make(chan struct{}), done: make(chan struct{})}}
	if prior != nil {
		order.prior = prior.self
	}
	return context.WithValue(ctx, sourceSampleOrderKey{}, order), order
}

func (o *SourceSampleOrder) await(ctx context.Context, overlap bool) error {
	if o == nil || o.prior == nil {
		return nil
	}
	if overlap {
		select {
		case <-o.prior.locked:
			select {
			case <-o.prior.done:
			default:
				return nil
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	} else {
		select {
		case <-o.prior.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if !o.prior.ok {
		return ErrInvalid
	}
	return nil
}

func (o *SourceSampleOrder) locked() {
	if o != nil {
		select {
		case <-o.self.locked:
		default:
			close(o.self.locked)
		}
	}
}

// A sealed collector receipt makes SQL and publication independently replayable.
func (o *SourceSampleOrder) awaitCommit(ctx context.Context) error {
	if o == nil || o.prior == nil {
		return nil
	}
	select {
	case <-o.prior.committed:
		if !o.prior.commitOK {
			return ErrInvalid
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Each window has one owner. A legacy, filtered or failed window can finish
// without having reported a separately durable SQL commit.
func (o *SourceSampleOrder) markCommit(ok bool) {
	if o == nil {
		return
	}
	select {
	case <-o.self.committed:
	default:
		o.self.commitOK = ok
		close(o.self.committed)
	}
}

// Finish is called once, including for a replay or a rejected probe. Waiting
// before acknowledging an empty/replayed window also keeps its position fenced.
func (o *SourceSampleOrder) Finish(ctx context.Context, ok bool) bool {
	if ok {
		ok = o.await(ctx, false) == nil
	}
	o.markCommit(ok)
	o.self.ok = ok
	close(o.self.done)
	o.locked()
	return ok
}
