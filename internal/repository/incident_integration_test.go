package repository_test

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"github.com/ayushk179/incidentiq/migrations"
	"github.com/pressly/goose/v3"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/ayushk179/incidentiq/internal/db"
	"github.com/ayushk179/incidentiq/internal/model"
	"github.com/ayushk179/incidentiq/internal/repository"
)

// testPool is shared by every test in this package. Starting a container
// costs seconds, so we start one in TestMain and isolate tests by truncating
// the table instead.
//
// Because tests share one table, they do NOT call t.Parallel(): Claim takes
// "any" pending row, so a parallel test's rows would leak into another
// test's assertions.
var testPool *pgxpool.Pool

func TestMain(m *testing.M) {
	flag.Parse()
	if testing.Short() {
		fmt.Println("skipping repository integration tests in -short mode")
		os.Exit(0)
	}
	os.Exit(runTests(m))
}

// runTests exists so deferred cleanup runs before os.Exit, which skips defers.
func runTests(m *testing.M) int {
	ctx := context.Background()

	ctr, err := postgres.Run(ctx, "postgres:16-alpine",
		postgres.WithDatabase("incidentiq_test"),
		postgres.WithUsername("test"),
		postgres.WithPassword("test"),
		postgres.BasicWaitStrategies(),
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "start postgres container: %v\n", err)
		return 1
	}
	defer func() {
		if err := testcontainers.TerminateContainer(ctr); err != nil {
			fmt.Fprintf(os.Stderr, "terminate container: %v\n", err)
		}
	}()

	dsn, err := ctr.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		fmt.Fprintf(os.Stderr, "connection string: %v\n", err)
		return 1
	}

	testPool, err = pgxpool.New(ctx, dsn)
	if err != nil {
		fmt.Fprintf(os.Stderr, "create pool: %v\n", err)
		return 1
	}
	defer testPool.Close()

	// Run the real embedded migrations, so the tests exercise the production schema.
	sqlDB := stdlib.OpenDBFromPool(testPool)
	defer func() {
		if err := sqlDB.Close(); err != nil {
			fmt.Fprintf(os.Stderr, "close sql db: %v\n", err)
		}
	}()
	if err := db.RunMigrations(sqlDB); err != nil {
		fmt.Fprintf(os.Stderr, "migrations: %v\n", err)
		return 1
	}

	return m.Run()
}

// newRepo truncates the table and returns a repository over the shared pool.
func newRepo(t *testing.T) *repository.PostgresIncidentRepo {
	t.Helper()
	if _, err := testPool.Exec(context.Background(), "TRUNCATE incidents CASCADE"); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	return repository.NewPostgresIncidentRepo(testPool)
}

// newIncident returns a valid PENDING incident, runnable now.
func newIncident(title string) *model.Incident {
	now := time.Now().UTC().Truncate(time.Microsecond) // Postgres stores microseconds
	return &model.Incident{
		ID:          uuid.New(),
		Title:       title,
		Description: "desc",
		Services:    []string{"order-service", "payment-service"},
		WindowStart: now.Add(-10 * time.Minute),
		WindowEnd:   now,
		Status:      model.StatusPending,
		NextRunAt:   now,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
}

func mustCreate(t *testing.T, repo *repository.PostgresIncidentRepo, inc *model.Incident) {
	t.Helper()
	if err := repo.Create(context.Background(), inc); err != nil {
		t.Fatalf("create %q: %v", inc.Title, err)
	}
}

// setStatus forces a status directly; the repository has no public method
// for some transitions yet (e.g. -> FAILED arrives with fenced completion).
func setStatus(t *testing.T, id uuid.UUID, s model.Status) {
	t.Helper()
	if _, err := testPool.Exec(context.Background(),
		"UPDATE incidents SET status = $1 WHERE id = $2", string(s), id); err != nil {
		t.Fatalf("set status: %v", err)
	}
}

func TestCreateAndGet(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()

	reqID := "req-123"
	in := newIncident("checkout failing")
	in.RequestID = &reqID
	mustCreate(t, repo, in)

	got, err := repo.Get(ctx, in.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.ID != in.ID || got.Title != in.Title || got.Status != model.StatusPending {
		t.Errorf("got %+v, want id=%s title=%q status=PENDING", got, in.ID, in.Title)
	}
	if got.RequestID == nil || *got.RequestID != reqID {
		t.Errorf("RequestID = %v, want %q", got.RequestID, reqID)
	}
	if len(got.Services) != 2 || got.Services[0] != "order-service" {
		t.Errorf("Services = %v", got.Services)
	}
	if !got.WindowStart.Equal(in.WindowStart) || !got.WindowEnd.Equal(in.WindowEnd) {
		t.Errorf("window = [%v, %v], want [%v, %v]", got.WindowStart, got.WindowEnd, in.WindowStart, in.WindowEnd)
	}
	if got.LeaseToken != nil {
		t.Errorf("LeaseToken = %v, want nil", got.LeaseToken)
	}
}

func TestGetNotFound(t *testing.T) {
	repo := newRepo(t)

	_, err := repo.Get(context.Background(), uuid.New())
	if !errors.Is(err, repository.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestListPaginationAndFilter(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()

	for _, bad := range []string{"%%%", "bm90IGpzb24="} { // not base64; base64 of "not json"
		if _, err := repo.List(ctx, repository.ListParams{Limit: 5, Cursor: bad}); !errors.Is(err, repository.ErrInvalidCursor) {
			t.Errorf("List(cursor=%q) error = %v, want ErrInvalidCursor", bad, err)
		}
	}

	// Five incidents with distinct created_at; i=4 is newest.
	base := time.Now().UTC().Truncate(time.Microsecond)
	var ids []uuid.UUID
	for i := range 5 {
		inc := newIncident(fmt.Sprintf("inc-%d", i))
		inc.CreatedAt = base.Add(time.Duration(i) * time.Second)
		mustCreate(t, repo, inc)
		ids = append(ids, inc.ID)
	}
	setStatus(t, ids[1], model.StatusFailed)
	setStatus(t, ids[3], model.StatusFailed)

	t.Run("pages newest first and ends with empty cursor", func(t *testing.T) {
		var seen []uuid.UUID
		cursor := ""
		for page := 0; ; page++ {
			if page > 5 {
				t.Fatal("pagination did not terminate")
			}
			res, err := repo.List(ctx, repository.ListParams{Limit: 2, Cursor: cursor})
			if err != nil {
				t.Fatalf("list: %v", err)
			}
			for _, it := range res.Items {
				seen = append(seen, it.ID)
			}
			if res.NextCursor == "" {
				break
			}
			cursor = res.NextCursor
		}
		want := []uuid.UUID{ids[4], ids[3], ids[2], ids[1], ids[0]}
		if fmt.Sprint(seen) != fmt.Sprint(want) {
			t.Errorf("order = %v, want %v", seen, want)
		}
	})

	t.Run("status filter", func(t *testing.T) {
		failed := model.StatusFailed
		res, err := repo.List(ctx, repository.ListParams{Limit: 10, Status: &failed})
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		if len(res.Items) != 2 || res.Items[0].ID != ids[3] || res.Items[1].ID != ids[1] {
			t.Errorf("items = %v, want [%s %s]", res.Items, ids[3], ids[1])
		}
		if res.NextCursor != "" {
			t.Errorf("NextCursor = %q, want empty", res.NextCursor)
		}
	})

	t.Run("invalid cursor", func(t *testing.T) {
		_, err := repo.List(ctx, repository.ListParams{Cursor: "not-base64!"})
		if err == nil {
			t.Fatal("want error for invalid cursor")
		}
	})
}

func TestRetry(t *testing.T) {
	tests := []struct {
		name    string
		status  model.Status
		missing bool
		wantErr error
	}{
		{name: "from FAILED succeeds", status: model.StatusFailed},
		{name: "from PENDING conflicts", status: model.StatusPending, wantErr: repository.ErrConflict},
		{name: "from COMPLETED conflicts", status: model.StatusCompleted, wantErr: repository.ErrConflict},
		{name: "unknown id", missing: true, wantErr: repository.ErrNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := newRepo(t)
			ctx := context.Background()

			id := uuid.New()
			if !tt.missing {
				inc := newIncident("retry")
				inc.ID = id
				mustCreate(t, repo, inc)
				if _, err := testPool.Exec(ctx,
					"UPDATE incidents SET status = $1, attempt_count = 3, last_error = 'boom' WHERE id = $2",
					string(tt.status), id); err != nil {
					t.Fatalf("setup: %v", err)
				}
			}

			got, err := repo.Retry(ctx, id)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("err = %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("retry: %v", err)
			}
			if got.Status != model.StatusPending || got.AttemptCount != 0 ||
				got.RetryCount != 1 || got.LastError != nil {
				t.Errorf("got status=%s attempts=%d retries=%d lastError=%v",
					got.Status, got.AttemptCount, got.RetryCount, got.LastError)
			}
		})
	}
}

func TestClaim(t *testing.T) {
	ctx := context.Background()
	const lease = 2 * time.Minute

	t.Run("empty table returns ErrNoWork", func(t *testing.T) {
		repo := newRepo(t)
		_, err := repo.Claim(ctx, "w1", lease)
		if !errors.Is(err, repository.ErrNoWork) {
			t.Fatalf("err = %v, want ErrNoWork", err)
		}
	})

	t.Run("sets lease fields and increments attempt", func(t *testing.T) {
		repo := newRepo(t)
		inc := newIncident("a")
		mustCreate(t, repo, inc)

		before := time.Now()
		got, err := repo.Claim(ctx, "w1", lease)
		if err != nil {
			t.Fatalf("claim: %v", err)
		}
		if got.ID != inc.ID || got.Status != model.StatusInProgress || got.AttemptCount != 1 {
			t.Errorf("got id=%s status=%s attempts=%d", got.ID, got.Status, got.AttemptCount)
		}
		if got.LeaseToken == nil {
			t.Error("LeaseToken is nil")
		}
		if got.LeaseOwner == nil || *got.LeaseOwner != "w1" {
			t.Errorf("LeaseOwner = %v, want w1", got.LeaseOwner)
		}
		// Lease expiry is computed from the DB clock; allow a little skew.
		if got.LeaseExpiresAt == nil ||
			got.LeaseExpiresAt.Before(before.Add(lease-5*time.Second)) ||
			got.LeaseExpiresAt.After(before.Add(lease+5*time.Second)) {
			t.Errorf("LeaseExpiresAt = %v, want about now+%v", got.LeaseExpiresAt, lease)
		}

		// The only row is now IN_PROGRESS, so there is nothing left.
		if _, err := repo.Claim(ctx, "w1", lease); !errors.Is(err, repository.ErrNoWork) {
			t.Errorf("second claim err = %v, want ErrNoWork", err)
		}
	})

	t.Run("oldest next_run_at first, future rows and other statuses skipped", func(t *testing.T) {
		repo := newRepo(t)
		now := time.Now().UTC()

		future := newIncident("future")
		future.NextRunAt = now.Add(time.Hour)
		newer := newIncident("newer")
		newer.NextRunAt = now.Add(-1 * time.Minute)
		older := newIncident("older")
		older.NextRunAt = now.Add(-5 * time.Minute)
		failed := newIncident("failed")
		failed.NextRunAt = now.Add(-10 * time.Minute)
		for _, inc := range []*model.Incident{future, newer, older, failed} {
			mustCreate(t, repo, inc)
		}
		setStatus(t, failed.ID, model.StatusFailed)

		for _, want := range []string{"older", "newer"} {
			got, err := repo.Claim(ctx, "w1", lease)
			if err != nil {
				t.Fatalf("claim: %v", err)
			}
			if got.Title != want {
				t.Errorf("claimed %q, want %q", got.Title, want)
			}
		}
		if _, err := repo.Claim(ctx, "w1", lease); !errors.Is(err, repository.ErrNoWork) {
			t.Errorf("err = %v, want ErrNoWork (future and FAILED rows must be skipped)", err)
		}
	})

	// The test that justifies SKIP LOCKED: many concurrent claimers, each row
	// claimed exactly once, and no claimer blocks forever.
	t.Run("concurrent claimers never double-claim", func(t *testing.T) {
		repo := newRepo(t)
		const jobs, workers = 20, 8

		for i := range jobs {
			mustCreate(t, repo, newIncident(fmt.Sprintf("job-%d", i)))
		}

		var (
			mu      sync.Mutex
			claimed = make(map[uuid.UUID]int)
			wg      sync.WaitGroup
			errs    = make(chan error, workers)
		)
		for w := range workers {
			wg.Go(func() {
				owner := fmt.Sprintf("w%d", w)
				for {
					inc, err := repo.Claim(ctx, owner, lease)
					if errors.Is(err, repository.ErrNoWork) {
						return
					}
					if err != nil {
						errs <- err
						return
					}
					mu.Lock()
					claimed[inc.ID]++
					mu.Unlock()
				}
			})
		}
		wg.Wait()
		close(errs)

		for err := range errs {
			t.Errorf("claim error: %v", err)
		}
		if len(claimed) != jobs {
			t.Errorf("claimed %d distinct jobs, want %d", len(claimed), jobs)
		}
		for id, n := range claimed {
			if n != 1 {
				t.Errorf("job %s claimed %d times", id, n)
			}
		}
	})
}

// --- settlement: Complete, Fail, ReapExpired ---

func stubReport() *model.InvestigationReport {
	return &model.InvestigationReport{
		Verdict:          model.VerdictInsufficientEvidence,
		Summary:          "test",
		AffectedServices: []string{"payment-service"},
		Report:           json.RawMessage(`{"k": "v"}`),
		LogCoverage:      json.RawMessage(`{}`),
		DurationMS:       1234,
		LLMProvider:      "none",
		LLMModel:         "none",
	}
}

// claimOne creates an incident and claims it, returning the claimed row.
func claimOne(t *testing.T, repo *repository.PostgresIncidentRepo, owner string) *model.Incident {
	t.Helper()
	mustCreate(t, repo, newIncident("job"))
	inc, err := repo.Claim(context.Background(), owner, time.Minute)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	return inc
}

func expireLease(t *testing.T, id uuid.UUID) {
	t.Helper()
	if _, err := testPool.Exec(context.Background(),
		"UPDATE incidents SET lease_expires_at = now() - interval '1 second' WHERE id = $1", id); err != nil {
		t.Fatalf("expire lease: %v", err)
	}
}

func reportCount(t *testing.T, id uuid.UUID) int {
	t.Helper()
	var n int
	if err := testPool.QueryRow(context.Background(),
		"SELECT count(*) FROM investigation_reports WHERE incident_id = $1", id).Scan(&n); err != nil {
		t.Fatalf("count reports: %v", err)
	}
	return n
}

func TestComplete(t *testing.T) {
	ctx := context.Background()

	t.Run("current token completes and stores the report", func(t *testing.T) {
		repo := newRepo(t)
		inc := claimOne(t, repo, "w1")
		if _, err := testPool.Exec(ctx, "UPDATE incidents SET retry_count = 1 WHERE id = $1", inc.ID); err != nil {
			t.Fatal(err)
		}

		rep := stubReport()
		if err := repo.Complete(ctx, inc.ID, *inc.LeaseToken, rep); err != nil {
			t.Fatalf("complete: %v", err)
		}
		if rep.RunNumber != 2 || rep.IncidentID != inc.ID || rep.ID == uuid.Nil || rep.CreatedAt.IsZero() {
			t.Errorf("report fields not filled: %+v", rep)
		}

		got, _ := repo.Get(ctx, inc.ID)
		if got.Status != model.StatusCompleted || got.LeaseToken != nil || got.LeaseExpiresAt != nil {
			t.Errorf("incident after complete: status=%s token=%v expires=%v", got.Status, got.LeaseToken, got.LeaseExpiresAt)
		}

		var verdict, report string
		var duration int
		if err := testPool.QueryRow(ctx,
			"SELECT verdict, report::text, duration_ms FROM investigation_reports WHERE incident_id = $1",
			inc.ID).Scan(&verdict, &report, &duration); err != nil {
			t.Fatalf("read report: %v", err)
		}
		if verdict != "INSUFFICIENT_EVIDENCE" || report != `{"k": "v"}` || duration != 1234 {
			t.Errorf("stored report: verdict=%s report=%s duration=%d", verdict, report, duration)
		}
	})

	t.Run("stale token is rejected and writes nothing", func(t *testing.T) {
		repo := newRepo(t)
		inc := claimOne(t, repo, "w1")

		err := repo.Complete(ctx, inc.ID, uuid.New(), stubReport())
		if !errors.Is(err, repository.ErrLeaseLost) {
			t.Fatalf("err = %v, want ErrLeaseLost", err)
		}
		if n := reportCount(t, inc.ID); n != 0 {
			t.Errorf("reports = %d, want 0 (transaction must roll back)", n)
		}
		got, _ := repo.Get(ctx, inc.ID)
		if got.Status != model.StatusInProgress {
			t.Errorf("status = %s, want IN_PROGRESS (untouched)", got.Status)
		}
	})

	t.Run("expired but not re-claimed lease still completes", func(t *testing.T) {
		repo := newRepo(t)
		inc := claimOne(t, repo, "w1")
		expireLease(t, inc.ID)

		if err := repo.Complete(ctx, inc.ID, *inc.LeaseToken, stubReport()); err != nil {
			t.Fatalf("complete: %v (the token is the fence, not the clock)", err)
		}
	})
}

func TestFail(t *testing.T) {
	ctx := context.Background()
	const maxAttempts = 3

	tests := []struct {
		name       string
		attempts   int // attempt_count at the time of failure
		wantStatus model.Status
	}{
		{name: "attempts left: requeued with backoff", attempts: 1, wantStatus: model.StatusPending},
		{name: "out of attempts: FAILED", attempts: maxAttempts, wantStatus: model.StatusFailed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := newRepo(t)
			inc := claimOne(t, repo, "w1")
			if _, err := testPool.Exec(ctx, "UPDATE incidents SET attempt_count = $1 WHERE id = $2", tt.attempts, inc.ID); err != nil {
				t.Fatal(err)
			}

			before := time.Now()
			status, err := repo.Fail(ctx, inc.ID, *inc.LeaseToken, "loki down", maxAttempts, 40*time.Second)
			if err != nil {
				t.Fatalf("fail: %v", err)
			}
			if status != tt.wantStatus {
				t.Errorf("status = %s, want %s", status, tt.wantStatus)
			}

			got, _ := repo.Get(ctx, inc.ID)
			if got.LastError == nil || *got.LastError != "loki down" || got.LeaseToken != nil {
				t.Errorf("lastError=%v token=%v", got.LastError, got.LeaseToken)
			}
			if d := got.NextRunAt.Sub(before); d < 35*time.Second || d > 45*time.Second {
				t.Errorf("next_run_at is %v from now, want about 40s", d)
			}
			// A requeued job must not be claimable before its backoff.
			if _, err := repo.Claim(ctx, "w2", time.Minute); !errors.Is(err, repository.ErrNoWork) {
				t.Errorf("claim during backoff: err = %v, want ErrNoWork", err)
			}
		})
	}

	t.Run("stale token is rejected", func(t *testing.T) {
		repo := newRepo(t)
		inc := claimOne(t, repo, "w1")
		if _, err := repo.Fail(ctx, inc.ID, uuid.New(), "x", maxAttempts, time.Second); !errors.Is(err, repository.ErrLeaseLost) {
			t.Fatalf("err = %v, want ErrLeaseLost", err)
		}
	})
}

func TestReapExpired(t *testing.T) {
	ctx := context.Background()
	repo := newRepo(t)
	const maxAttempts = 3

	live := claimOne(t, repo, "w-live")
	expired := claimOne(t, repo, "w-dead")
	expireLease(t, expired.ID)
	exhausted := claimOne(t, repo, "w-dead")
	expireLease(t, exhausted.ID)
	if _, err := testPool.Exec(ctx, "UPDATE incidents SET attempt_count = $1 WHERE id = $2", maxAttempts, exhausted.ID); err != nil {
		t.Fatal(err)
	}
	pending := newIncident("pending")
	mustCreate(t, repo, pending)

	reaped, err := repo.ReapExpired(ctx, maxAttempts, 100)
	if err != nil {
		t.Fatalf("reap: %v", err)
	}
	got := make(map[uuid.UUID]repository.ReapedIncident)
	for _, r := range reaped {
		got[r.ID] = r
	}
	if len(got) != 2 {
		t.Fatalf("reaped %d rows, want 2: %+v", len(got), reaped)
	}
	if r := got[expired.ID]; r.Status != model.StatusPending || r.LeaseOwner != "w-dead" {
		t.Errorf("expired: %+v, want PENDING lost by w-dead", r)
	}
	if r := got[exhausted.ID]; r.Status != model.StatusFailed {
		t.Errorf("exhausted: %+v, want FAILED", r)
	}

	if inc, _ := repo.Get(ctx, live.ID); inc.Status != model.StatusInProgress {
		t.Errorf("live lease: status = %s, want IN_PROGRESS", inc.Status)
	}
	if inc, _ := repo.Get(ctx, expired.ID); inc.LeaseToken != nil || inc.LastError == nil {
		t.Errorf("requeued: token=%v lastError=%v, want cleared token and an error message", inc.LeaseToken, inc.LastError)
	}

	// Batch limit is honoured.
	for range 3 {
		expireLease(t, claimOne(t, repo, "w").ID)
	}
	if reaped, err := repo.ReapExpired(ctx, maxAttempts, 2); err != nil || len(reaped) != 2 {
		t.Errorf("limited reap: %d rows, err %v; want 2", len(reaped), err)
	}
}

// TestFencingStory is the whole reason for lease tokens, end to end:
// worker A stalls, its lease expires, the reaper requeues the job, worker B
// claims it, then A wakes up. A's late write must be rejected, B's accepted,
// and exactly one report must exist.
func TestFencingStory(t *testing.T) {
	ctx := context.Background()
	repo := newRepo(t)

	mustCreate(t, repo, newIncident("contested"))
	a, err := repo.Claim(ctx, "worker-A", time.Minute)
	if err != nil {
		t.Fatalf("A claim: %v", err)
	}

	// A stalls past its lease; the reaper requeues the job.
	expireLease(t, a.ID)
	if reaped, err := repo.ReapExpired(ctx, 3, 100); err != nil || len(reaped) != 1 {
		t.Fatalf("reap: %v, %v", reaped, err)
	}

	b, err := repo.Claim(ctx, "worker-B", time.Minute)
	if err != nil || b.ID != a.ID {
		t.Fatalf("B claim: %v (id %v)", err, b)
	}
	if *b.LeaseToken == *a.LeaseToken || b.AttemptCount != 2 {
		t.Fatalf("B must get a new token and attempt 2, got token-equal=%v attempt=%d",
			*b.LeaseToken == *a.LeaseToken, b.AttemptCount)
	}

	// A wakes up and tries to write its stale result.
	if err := repo.Complete(ctx, a.ID, *a.LeaseToken, stubReport()); !errors.Is(err, repository.ErrLeaseLost) {
		t.Fatalf("A complete: err = %v, want ErrLeaseLost", err)
	}
	if _, err := repo.Fail(ctx, a.ID, *a.LeaseToken, "late", 3, time.Second); !errors.Is(err, repository.ErrLeaseLost) {
		t.Fatalf("A fail: err = %v, want ErrLeaseLost", err)
	}

	if err := repo.Complete(ctx, b.ID, *b.LeaseToken, stubReport()); err != nil {
		t.Fatalf("B complete: %v", err)
	}
	if n := reportCount(t, a.ID); n != 1 {
		t.Errorf("reports = %d, want exactly 1", n)
	}
}

func TestGetLatestReport(t *testing.T) {
	ctx := context.Background()
	repo := newRepo(t)

	inc := claimOne(t, repo, "w1")
	if _, err := repo.GetLatestReport(ctx, inc.ID); !errors.Is(err, repository.ErrNotFound) {
		t.Fatalf("no report yet: err = %v, want ErrNotFound", err)
	}

	// Synthetic: force a second run after a completed one, to check that
	// the highest run_number wins (normally run 2 follows a FAILED run 1).
	first := stubReport()
	first.Summary = "run 1"
	if err := repo.Complete(ctx, inc.ID, *inc.LeaseToken, first); err != nil {
		t.Fatal(err)
	}
	if _, err := testPool.Exec(ctx, "UPDATE incidents SET status = 'FAILED' WHERE id = $1", inc.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Retry(ctx, inc.ID); err != nil {
		t.Fatal(err)
	}
	again, err := repo.Claim(ctx, "w1", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	second := stubReport()
	second.Summary = "run 2"
	tokens := 42
	second.PromptTokens = &tokens
	if err := repo.Complete(ctx, again.ID, *again.LeaseToken, second); err != nil {
		t.Fatal(err)
	}

	got, err := repo.GetLatestReport(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.RunNumber != 2 || got.Summary != "run 2" || got.ID != second.ID || got.IncidentID != inc.ID {
		t.Errorf("latest = run %d %q, want run 2", got.RunNumber, got.Summary)
	}
	if got.PromptTokens == nil || *got.PromptTokens != 42 || got.CompletionTokens != nil {
		t.Errorf("tokens = %v/%v, want 42/nil", got.PromptTokens, got.CompletionTokens)
	}
	if string(got.Report) != `{"k": "v"}` || got.Verdict != model.VerdictInsufficientEvidence ||
		len(got.AffectedServices) != 1 || got.DurationMS != 1234 || got.CreatedAt.IsZero() {
		t.Errorf("report fields: %+v", got)
	}
}

// alertIncident returns an alert-triggered incident for one alert episode.
func alertIncident(groupKey string, startedAt time.Time) *model.Incident {
	inc := newIncident("alert " + groupKey)
	inc.Source = model.SourceGrafanaAlert
	inc.AlertGroupKey = &groupKey
	inc.AlertStartedAt = &startedAt
	inc.AlertPayload, _ = json.Marshal(map[string]string{"status": "firing", "groupKey": groupKey})
	return inc
}

func TestCreateFromAlertIsIdempotent(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	started := time.Now().UTC().Truncate(time.Microsecond).Add(-time.Minute)

	first := alertIncident("{}:{alertname=\"HighErrorRate\"}", started)
	created, err := repo.CreateFromAlert(ctx, first, started)
	if err != nil || !created {
		t.Fatalf("first delivery: created=%v err=%v", created, err)
	}
	if first.Source != model.SourceGrafanaAlert || first.AlertStartedAt == nil || !first.AlertStartedAt.Equal(started) {
		t.Errorf("stored alert fields = %v %v", first.Source, first.AlertStartedAt)
	}

	// Grafana re-sends the same firing group: same key, same episode start.
	again := alertIncident(*first.AlertGroupKey, started)
	created, err = repo.CreateFromAlert(ctx, again, started)
	if err != nil || created {
		t.Fatalf("repeat delivery: created=%v err=%v, want existing", created, err)
	}
	if again.ID != first.ID {
		t.Errorf("repeat delivery returned %s, want the existing %s", again.ID, first.ID)
	}

	// The group fires again later: a new episode, a new investigation.
	later := alertIncident(*first.AlertGroupKey, started.Add(time.Hour))
	if created, err := repo.CreateFromAlert(ctx, later, started.Add(time.Hour)); err != nil || !created || later.ID == first.ID {
		t.Fatalf("new episode: created=%v err=%v", created, err)
	}

	// The raw notification is kept for audit.
	var payload string
	if err := testPool.QueryRow(ctx, "SELECT alert_payload->>'status' FROM incidents WHERE id = $1", first.ID).Scan(&payload); err != nil || payload != "firing" {
		t.Errorf("alert_payload status = %q, err %v", payload, err)
	}
	// API incidents are unaffected by the new columns.
	api := newIncident("api")
	mustCreate(t, repo, api)
	if api.Source != model.SourceAPI || api.AlertGroupKey != nil {
		t.Errorf("api incident: source %q, group key %v", api.Source, api.AlertGroupKey)
	}

	src := model.SourceGrafanaAlert
	res, err := repo.List(ctx, repository.ListParams{Limit: 10, Source: &src})
	if err != nil || len(res.Items) != 2 {
		t.Fatalf("list source=grafana_alert: %d items, err %v; want 2", len(res.Items), err)
	}
}

// Concurrent deliveries of one notification (Grafana HA replicas, retries)
// create exactly one incident.
func TestCreateFromAlertConcurrentDeliveries(t *testing.T) {
	repo := newRepo(t)
	started := time.Now().UTC().Truncate(time.Microsecond)

	const n = 10
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		created int
		ids     = map[uuid.UUID]bool{}
	)
	for range n {
		wg.Go(func() {
			inc := alertIncident("race", started)
			ok, err := repo.CreateFromAlert(context.Background(), inc, started)
			if err != nil {
				t.Errorf("CreateFromAlert: %v", err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if ok {
				created++
			}
			ids[inc.ID] = true
		})
	}
	wg.Wait()
	if created != 1 || len(ids) != 1 {
		t.Errorf("%d created, %d distinct IDs returned; want 1 and 1", created, len(ids))
	}
}

// Not parallel: it counts every active row in the shared database.
func TestQueueState(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	if _, err := testPool.Exec(ctx, "DELETE FROM incidents"); err != nil {
		t.Fatal(err)
	}

	due := newIncident("due for 2 minutes")
	due.NextRunAt = time.Now().Add(-2 * time.Minute)
	mustCreate(t, repo, due)
	later := newIncident("not yet due")
	later.NextRunAt = time.Now().Add(time.Hour)
	mustCreate(t, repo, later)
	running := newIncident("running")
	mustCreate(t, repo, running)
	setStatus(t, running.ID, model.StatusInProgress)
	done := newIncident("done")
	mustCreate(t, repo, done)
	setStatus(t, done.ID, model.StatusCompleted)

	qs, err := repo.QueueState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if qs.Pending != 2 || qs.InProgress != 1 {
		t.Errorf("pending %d, in progress %d; want 2, 1", qs.Pending, qs.InProgress)
	}
	// The due job has waited about 2 minutes; the future one does not count.
	if qs.OldestDue < 110*time.Second || qs.OldestDue > 3*time.Minute {
		t.Errorf("oldest due = %s, want about 2m", qs.OldestDue)
	}

	// Only jobs waiting for a later retry: nothing is overdue. (Without the
	// due filter the age would be negative: now minus a future time.)
	setStatus(t, due.ID, model.StatusCompleted)
	if qs, err = repo.QueueState(ctx); err != nil || qs.OldestDue != 0 {
		t.Errorf("oldest due with only future jobs = %s (err %v), want 0", qs.OldestDue, err)
	}
}

// Postgres text and jsonb cannot hold NUL (U+0000). A log line or model
// answer containing one must not make the result unstorable: that job
// would spend its LLM calls on every attempt and never complete.
func TestCompleteStoresTextWithNUL(t *testing.T) {
	t.Parallel()
	repo := newRepo(t)
	claimed := claimOne(t, repo, "w")
	inc := claimed

	rep := stubReport()
	rep.Summary = "payment failed: card\x00number"
	rep.Report = json.RawMessage(`{"summary":"payment failed: card\u0000number","verdict":"ROOT_CAUSE_IDENTIFIED"}`)
	rep.LogCoverage = json.RawMessage(`{"candidates":[{"firstErrorMsg":"bad\u0000byte","path\\u0000":"literal backslash kept"}]}`)
	if err := repo.Complete(context.Background(), inc.ID, *claimed.LeaseToken, rep); err != nil {
		t.Fatalf("complete: %v", err)
	}
	got, err := repo.GetLatestReport(context.Background(), inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Summary != "payment failed: cardnumber" || strings.Contains(string(got.Report), `\u0000`) {
		t.Errorf("stored summary %q, report %s: want NUL removed", got.Summary, got.Report)
	}
	// An escaped backslash followed by "u0000" is ordinary text, not a NUL.
	if !strings.Contains(string(got.LogCoverage), `path\\u0000`) {
		t.Errorf("coverage = %s: the literal backslash text was damaged", got.LogCoverage)
	}

	// The same for an error message.
	c2 := claimOne(t, repo, "w")
	if _, err := repo.Fail(context.Background(), c2.ID, *c2.LeaseToken, "loki said: bad\x00byte", 3, time.Second); err != nil {
		t.Errorf("fail with NUL in message: %v", err)
	}
}

// A job handed back at shutdown is runnable at once, and the interrupted
// attempt is not counted against it. The release is fenced like every
// other write.
func TestRelease(t *testing.T) {
	t.Parallel()
	repo := newRepo(t)
	ctx := context.Background()
	c := claimOne(t, repo, "w")

	if err := repo.Release(ctx, c.ID, uuid.New()); !errors.Is(err, repository.ErrLeaseLost) {
		t.Errorf("release with a stale token: err = %v, want ErrLeaseLost", err)
	}
	if err := repo.Release(ctx, c.ID, *c.LeaseToken); err != nil {
		t.Fatalf("release: %v", err)
	}
	got, err := repo.Get(ctx, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != model.StatusPending || got.LeaseToken != nil || got.AttemptCount != c.AttemptCount-1 {
		t.Errorf("after release: status %s, token %v, attempts %d; want PENDING, none, %d",
			got.Status, got.LeaseToken, got.AttemptCount, c.AttemptCount-1)
	}
	if got.NextRunAt.After(time.Now().Add(time.Second)) {
		t.Errorf("next run at %v, want now", got.NextRunAt)
	}
	if err := repo.Release(ctx, c.ID, *c.LeaseToken); !errors.Is(err, repository.ErrLeaseLost) {
		t.Errorf("second release: err = %v, want ErrLeaseLost", err)
	}
}

// Alerts A and B fire in one group, A first. When A resolves and B keeps
// firing, the group's earliest firing start moves to B's. That is still
// the same episode: B was seen firing with it. Only an alert that starts
// after the episode was last seen begins a new one.
func TestCreateFromAlertEpisodeSurvivesEarliestResolving(t *testing.T) {
	t.Parallel()
	repo := newRepo(t)
	ctx := context.Background()
	key := "episode-" + uuid.NewString()
	a := time.Now().UTC().Truncate(time.Microsecond).Add(-30 * time.Minute)
	b := a.Add(2 * time.Minute)

	first := alertIncident(key, a)
	if created, err := repo.CreateFromAlert(ctx, first, a); err != nil || !created {
		t.Fatalf("first: created=%v err=%v", created, err)
	}
	// Next notification: A has resolved and gone, B still fires.
	next := alertIncident(key, b)
	if created, err := repo.CreateFromAlert(ctx, next, b); err != nil || created || next.ID != first.ID {
		t.Fatalf("after the earliest alert resolved: created=%v err=%v id=%s, want the existing %s",
			created, err, next.ID, first.ID)
	}
	// The group fires again after it was last seen: a new episode.
	c := time.Now().UTC().Truncate(time.Microsecond).Add(time.Minute)
	later := alertIncident(key, c)
	if created, err := repo.CreateFromAlert(ctx, later, c); err != nil || !created || later.ID == first.ID {
		t.Fatalf("new episode: created=%v err=%v", created, err)
	}
}

// A deploy that adds a migration starts several replicas at once, and each
// runs migrations at startup. They must take turns: unlocked, two of them
// apply the new migration and one fails to start. The database is first
// brought to the version before the newest migration, as in production.
func TestMigrationsConcurrentStartup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	name := "mig_" + strings.ReplaceAll(uuid.NewString()[:8], "-", "")
	if _, err := testPool.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	cfg := testPool.Config().ConnConfig.Copy()
	cfg.Database = name

	prev := stdlib.OpenDB(*cfg)
	p, err := goose.NewProvider(goose.DialectPostgres, prev, migrations.FS)
	if err != nil {
		t.Fatal(err)
	}
	sources := p.ListSources()
	if _, err := p.UpTo(ctx, sources[len(sources)-2].Version); err != nil {
		t.Fatalf("migrate to the previous version: %v", err)
	}
	_ = prev.Close()

	const replicas = 4
	errs := make(chan error, replicas)
	var wg sync.WaitGroup
	for range replicas {
		wg.Go(func() {
			sqlDB := stdlib.OpenDB(*cfg)
			defer func() { _ = sqlDB.Close() }()
			errs <- db.RunMigrations(sqlDB)
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("replica migrations: %v", err)
		}
	}
}
