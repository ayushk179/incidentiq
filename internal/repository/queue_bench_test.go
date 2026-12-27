package repository_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/ayushk179/incidentiq/internal/repository"
)

// BenchmarkQueueClaimComplete measures the queue's own cost: claim a job
// (FOR UPDATE SKIP LOCKED + lease) and complete it (fenced update + report
// insert in one transaction), with W workers draining b.N queued jobs.
// The investigation itself is not included. Run:
//
//	go test -run '^$' -bench QueueClaimComplete -benchtime 2000x ./internal/repository/
//
// jobs/s is total throughput; ns/op is wall time per job across workers.
// The numbers depend on the machine and on Postgres running in Docker.
func BenchmarkQueueClaimComplete(b *testing.B) {
	for _, workers := range []int{1, 4, 16} {
		b.Run(fmt.Sprintf("workers=%d", workers), func(b *testing.B) {
			ctx := context.Background()
			if _, err := testPool.Exec(ctx, "TRUNCATE incidents CASCADE"); err != nil {
				b.Fatal(err)
			}
			if _, err := testPool.Exec(ctx, `
				INSERT INTO incidents (id, title, description, services, window_start, window_end, status, next_run_at)
				SELECT gen_random_uuid(), 'bench', 'd', ARRAY['order-service'],
				       now() - interval '10 minutes', now(), 'PENDING', now() - interval '1 second'
				FROM generate_series(1, $1)`, b.N); err != nil {
				b.Fatal(err)
			}
			repo := repository.NewPostgresIncidentRepo(testPool)

			b.ResetTimer()
			start := time.Now()
			var wg sync.WaitGroup
			for w := range workers {
				wg.Go(func() {
					owner := fmt.Sprintf("bench-%d", w)
					for {
						inc, err := repo.Claim(ctx, owner, time.Minute)
						if errors.Is(err, repository.ErrNoWork) {
							return
						}
						if err != nil {
							b.Error(err)
							return
						}
						if err := repo.Complete(ctx, inc.ID, *inc.LeaseToken, stubReport()); err != nil {
							b.Error(err)
							return
						}
					}
				})
			}
			wg.Wait()
			b.StopTimer()
			b.ReportMetric(float64(b.N)/time.Since(start).Seconds(), "jobs/s")
		})
	}
}
