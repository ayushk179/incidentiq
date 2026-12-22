package repository

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ayushk179/incidentiq/internal/model"
)

// compile-time check that PostgresIncidentRepo satisfies IncidentRepository.
var _ IncidentRepository = (*PostgresIncidentRepo)(nil)

type IncidentRepository interface {
	Create(ctx context.Context, inc *model.Incident) error
	Get(ctx context.Context, id uuid.UUID) (*model.Incident, error)
	List(ctx context.Context, params ListParams) (*ListResult, error)
	Retry(ctx context.Context, id uuid.UUID) (*model.Incident, error)
}

type ListParams struct {
	Limit  int
	Status *model.Status
	Cursor string
}

type ListResult struct {
	Items      []*model.Incident
	NextCursor string
}

type PostgresIncidentRepo struct {
	pool *pgxpool.Pool
}

func NewPostgresIncidentRepo(pool *pgxpool.Pool) *PostgresIncidentRepo {
	return &PostgresIncidentRepo{pool: pool}
}

// incidentCols is the canonical SELECT column list; order must match scanIncident.
const incidentCols = `id, title, description, services, request_id,
	window_start, window_end, status, attempt_count, retry_count,
	next_run_at, lease_token, lease_owner, lease_expires_at, last_error,
	created_at, updated_at`

func (r *PostgresIncidentRepo) Create(ctx context.Context, inc *model.Incident) error {
	q := `
		INSERT INTO incidents (
			id, title, description, services, request_id,
			window_start, window_end, status, attempt_count, retry_count,
			next_run_at, lease_token, lease_owner, lease_expires_at, last_error,
			created_at, updated_at
		) VALUES (
			$1, $2, $3, $4, $5,
			$6, $7, $8, $9, $10,
			$11, $12, $13, $14, $15,
			$16, $17
		) RETURNING ` + incidentCols

	row := r.pool.QueryRow(ctx, q,
		toPgtypeUUID(inc.ID),
		inc.Title,
		inc.Description,
		inc.Services,
		inc.RequestID,
		inc.WindowStart,
		inc.WindowEnd,
		string(inc.Status),
		inc.AttemptCount,
		inc.RetryCount,
		inc.NextRunAt,
		toNullableUUID(inc.LeaseToken),
		inc.LeaseOwner,
		inc.LeaseExpiresAt,
		inc.LastError,
		inc.CreatedAt,
		inc.UpdatedAt,
	)
	result, err := scanIncident(row)
	if err != nil {
		return fmt.Errorf("repository: create incident: %w", err)
	}
	*inc = *result
	return nil
}

func (r *PostgresIncidentRepo) Get(ctx context.Context, id uuid.UUID) (*model.Incident, error) {
	q := "SELECT " + incidentCols + " FROM incidents WHERE id = $1"
	row := r.pool.QueryRow(ctx, q, toPgtypeUUID(id))
	inc, err := scanIncident(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("repository: get incident: %w", err)
	}
	return inc, nil
}

func (r *PostgresIncidentRepo) List(ctx context.Context, params ListParams) (*ListResult, error) {
	limit := params.Limit
	if limit <= 0 || limit > 100 {
		limit = 20
	}

	var conditions []string
	var args []any

	if params.Status != nil {
		args = append(args, string(*params.Status))
		conditions = append(conditions, fmt.Sprintf("status = $%d", len(args)))
	}

	if params.Cursor != "" {
		cur, err := decodeCursor(params.Cursor)
		if err != nil {
			return nil, fmt.Errorf("repository: %w", err)
		}
		args = append(args, cur.CreatedAt, toPgtypeUUID(cur.ID))
		n := len(args)
		conditions = append(conditions, fmt.Sprintf("(created_at, id) < ($%d, $%d)", n-1, n))
	}

	where := ""
	if len(conditions) > 0 {
		where = "WHERE " + strings.Join(conditions, " AND ")
	}

	// Fetch one extra row to know whether a next page exists.
	args = append(args, limit+1)
	q := fmt.Sprintf(
		"SELECT %s FROM incidents %s ORDER BY created_at DESC, id DESC LIMIT $%d",
		incidentCols, where, len(args),
	)

	rows, err := r.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("repository: list incidents: %w", err)
	}
	defer rows.Close()

	var items []*model.Incident
	for rows.Next() {
		inc, err := scanIncident(rows)
		if err != nil {
			return nil, fmt.Errorf("repository: scan incident: %w", err)
		}
		items = append(items, inc)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("repository: list incidents: %w", err)
	}

	result := &ListResult{Items: items}
	if len(items) > limit {
		result.Items = items[:limit]
		last := result.Items[len(result.Items)-1]
		result.NextCursor = encodeCursor(pageCursor{CreatedAt: last.CreatedAt, ID: last.ID})
	}
	return result, nil
}

func (r *PostgresIncidentRepo) Retry(ctx context.Context, id uuid.UUID) (*model.Incident, error) {
	q := `
		UPDATE incidents SET
			status        = 'PENDING',
			attempt_count = 0,
			retry_count   = retry_count + 1,
			last_error    = NULL,
			next_run_at   = now(),
			updated_at    = now()
		WHERE id = $1 AND status = 'FAILED'
		RETURNING ` + incidentCols

	row := r.pool.QueryRow(ctx, q, toPgtypeUUID(id))
	inc, err := scanIncident(row)
	if err == nil {
		return inc, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("repository: retry incident: %w", err)
	}

	// Zero rows returned: distinguish not found from wrong state.
	if _, err := r.Get(ctx, id); errors.Is(err, ErrNotFound) {
		return nil, ErrNotFound
	}
	return nil, ErrConflict
}

// Claim atomically takes the oldest runnable PENDING incident, moves it to
// IN_PROGRESS under a fresh lease, and returns it. It returns ErrNoWork when
// nothing is claimable.
//
// The row lock lives only for this single statement. While the job runs, the
// lease (lease_token + lease_expires_at) protects it, not a lock, so no
// connection is held open during the slow Loki and LLM calls.
// SKIP LOCKED makes concurrent claimers pass over rows another claimer is
// locking right now, instead of queueing behind them.
func (r *PostgresIncidentRepo) Claim(ctx context.Context, owner string, lease time.Duration) (*model.Incident, error) {
	q := `
		UPDATE incidents SET
			status           = 'IN_PROGRESS',
			lease_token      = $1,
			lease_owner      = $2,
			lease_expires_at = now() + $3::interval,
			attempt_count    = attempt_count + 1,
			updated_at       = now()
		WHERE id = (
			SELECT id FROM incidents
			WHERE status = 'PENDING' AND next_run_at <= now()
			ORDER BY next_run_at
			FOR UPDATE SKIP LOCKED
			LIMIT 1
		)
		RETURNING ` + incidentCols

	// pgx encodes time.Duration as a Postgres interval.
	row := r.pool.QueryRow(ctx, q, toPgtypeUUID(uuid.New()), owner, lease)
	inc, err := scanIncident(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNoWork
	}
	if err != nil {
		return nil, fmt.Errorf("repository: claim incident: %w", err)
	}
	return inc, nil
}

// scannable is satisfied by both pgx.Row and pgx.Rows.
type scannable interface {
	Scan(dest ...any) error
}

func scanIncident(s scannable) (*model.Incident, error) {
	var (
		pgID         pgtype.UUID
		pgLeaseToken pgtype.UUID
		status       string
		inc          model.Incident
	)
	err := s.Scan(
		&pgID, &inc.Title, &inc.Description, &inc.Services, &inc.RequestID,
		&inc.WindowStart, &inc.WindowEnd, &status, &inc.AttemptCount, &inc.RetryCount,
		&inc.NextRunAt, &pgLeaseToken, &inc.LeaseOwner, &inc.LeaseExpiresAt, &inc.LastError,
		&inc.CreatedAt, &inc.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	inc.ID = uuid.UUID(pgID.Bytes)
	inc.Status = model.Status(status)
	if pgLeaseToken.Valid {
		u := uuid.UUID(pgLeaseToken.Bytes)
		inc.LeaseToken = &u
	}
	return &inc, nil
}

type pageCursor struct {
	CreatedAt time.Time `json:"t"`
	ID        uuid.UUID `json:"id"`
}

func encodeCursor(c pageCursor) string {
	b, _ := json.Marshal(c)
	return base64.StdEncoding.EncodeToString(b)
}

func decodeCursor(s string) (pageCursor, error) {
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return pageCursor{}, fmt.Errorf("invalid cursor: %w", err)
	}
	var c pageCursor
	if err := json.Unmarshal(b, &c); err != nil {
		return pageCursor{}, fmt.Errorf("invalid cursor: %w", err)
	}
	return c, nil
}

func toPgtypeUUID(u uuid.UUID) pgtype.UUID {
	return pgtype.UUID{Bytes: u, Valid: true}
}

func toNullableUUID(u *uuid.UUID) pgtype.UUID {
	if u == nil {
		return pgtype.UUID{}
	}
	return pgtype.UUID{Bytes: *u, Valid: true}
}
