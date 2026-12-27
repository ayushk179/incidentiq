package investigation

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// BenchmarkFetchConcurrency compares one investigation's log fetching with
// 1 Loki request in flight (sequential) against the default and more.
// The fake Loki answers each query after a fixed delay, so this measures
// how many round trips the fetcher makes and how well it overlaps them, not
// Loki's own speed; scale by your measured Loki latency
// (loki_request_duration_seconds). Run:
//
//	go test -run '^$' -bench FetchConcurrency ./internal/investigation/
func BenchmarkFetchConcurrency(b *testing.B) {
	const latency = 50 * time.Millisecond
	for _, conc := range []int{1, DefaultFetchConcurrency, 8} {
		b.Run(fmt.Sprintf("concurrency=%d", conc), func(b *testing.B) {
			q := &fakeQuerier{logs: scenarioB(), delay: latency}
			f := NewFetcher(q, FetchConfig{Concurrency: conc, BaselineWindow: time.Hour})
			for b.Loop() {
				if _, err := f.Fetch(context.Background(), fetchInput("")); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(len(q.recorded()))/float64(b.N), "queries/op")
		})
	}
}
