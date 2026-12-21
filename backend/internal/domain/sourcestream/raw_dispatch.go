package sourcestream

import (
	"context"
	"errors"
	"sync"
)

// Only independent Streams overlap. Entries of one Stream retain input order.
// At most two pipelines per slot overlap SQL and execution. Executor admission
// still caps the number of concurrently running scripts.
func dispatchRawStreams(ctx context.Context, refs []ExecutionRef, slots int, run func(ExecutionRef) error) error {
	return dispatchRawStreamRefs(ctx, refs, slots, func(i int) error { return run(refs[i]) })
}

func dispatchRawStreamRefs(ctx context.Context, refs []ExecutionRef, slots int, run func(int) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	indices := map[int64]int{}
	groups := make([][]int, 0)
	for i, ref := range refs {
		group, exists := indices[ref.StreamID]
		if !exists {
			group = len(groups)
			indices[ref.StreamID] = group
			groups = append(groups, nil)
		}
		groups[group] = append(groups[group], i)
	}
	failures := make([]error, len(refs))
	if slots <= 1 || len(groups) <= 1 {
		for i := range refs {
			if err := ctx.Err(); err != nil {
				failures[i] = err
			} else {
				failures[i] = run(i)
			}
		}
		return errors.Join(failures...)
	}
	jobs := make(chan []int, len(groups))
	for _, group := range groups {
		jobs <- group
	}
	close(jobs)
	var workers sync.WaitGroup
	for range min(min(slots, 4)*2, len(groups)) {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for group := range jobs {
				for _, i := range group {
					if err := ctx.Err(); err != nil {
						failures[i] = err
					} else {
						failures[i] = run(i)
					}
				}
			}
		}()
	}
	workers.Wait()
	// Stable input order makes diagnostics independent of completion order.
	return errors.Join(failures...)
}
