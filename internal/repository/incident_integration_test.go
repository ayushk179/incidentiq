package repository_test

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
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
