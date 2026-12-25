package investigation

import (
	"context"
	"sync"
)

// fanOut runs fn for every item with at most `limit` calls in flight, and
// returns the results in input order.
//
// It never cancels siblings when one call fails: partial failure is the
// point (one unreachable service must not abort the others). That is the
// difference from errgroup, which cancels the group on the first error.
// fn must respect ctx; when ctx ends, calls still waiting for a slot are
// made with the cancelled ctx so they return promptly.
//
// [T, R any] are type parameters, like Java's <T, R>: the function is
// written once for any item and result type, with no interface{} casts.
func fanOut[T, R any](ctx context.Context, items []T, limit int, fn func(context.Context, T) R) []R {
	if limit < 1 {
		limit = 1
	}
	// One slot per item. Goroutine i writes only results[i]; distinct
	// slice elements are distinct memory locations, so no mutex is needed.
	// wg.Wait() then makes every write visible to the caller.
	results := make([]R, len(items))

	// A buffered channel as a counting semaphore (like java.util.concurrent
	// .Semaphore): sending takes a slot, receiving gives it back.
	sem := make(chan struct{}, limit)

	var wg sync.WaitGroup
	for i, item := range items {
		wg.Go(func() {
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				// No slot needed: fn sees the cancelled ctx and returns fast.
			}
			results[i] = fn(ctx, item)
		})
	}
	wg.Wait()
	return results
}
