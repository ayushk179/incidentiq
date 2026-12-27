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
	// CreateFromAlert inserts an alert-triggered incident, or, if the
	// notification continues the group's current episode, loads that one
	// into inc and returns created = false. alertsSince is the earliest
	// start of any alert in the notification, firing or resolved.
	CreateFromAlert(ctx context.Context, inc *model.Incident, alertsSince time.Time) (created bool, err error)
	Get(ctx context.Context, id uuid.UUID) (*model.Incident, error)
	List(ctx context.Context, params ListParams) (*ListResult, error)
	Retry(ctx context.Context, id uuid.UUID) (*model.Incident, error)
	GetLatestReport(ctx context.Context, incidentID uuid.UUID) (*model.InvestigationReport, error)
}

type ListParams struct {
	Limit  int
	Status *model.Status
	Source *model.Source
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
	created_at, updated_at, source, alert_group_key, alert_started_at,
	created_by`

const insertIncident = `
		INSERT INTO incidents (
			id, title, description, services, request_id,
			window_start, window_end, status, attempt_count, retry_count,
			next_run_at, lease_token, lease_owner, lease_expires_at, last_error,
			created_at, updated_at, source, alert_group_key, alert_started_at,
			alert_payload, created_by
		) VALUES (
			$1, $2, $3, $4, $5,
			$6, $7, $8, $9, $10,
			$11, $12, $13, $14, $15,
			$16, $17, $18, $19, $20,
			$21, $22
		)`

func (r *PostgresIncidentRepo) Create(ctx context.Context, inc *model.Incident) error {
	row := r.pool.QueryRow(ctx, insertIncident+" RETURNING "+incidentCols, insertArgs(inc)...)
	result, err := scanIncident(row)
	if err != nil {
		return fmt.Errorf("repository: create incident: %w", err)
	}
	*inc = *result
	return nil
}

// CreateFromAlert inserts an alert-triggered incident, or returns the
// group's current episode if this notification belongs to it.
//
// An episode is one stretch of the group firing. A notification continues
// the latest episode of its group if it has the same start, or if any of
// its alerts (firing or resolved; alertsSince is the earliest start) began
// no later than the episode was last seen: those alerts were firing during
// it. Keying on the earliest start alone breaks when the earliest alert
// resolves while others keep firing: the start moves, and a second
// investigation would begin for the same incident.
//
// A transaction-scoped advisory lock on the group key serialises
// deliveries of one group (Grafana HA replicas, retries), so the check and
// the insert cannot interleave. The unique index on (group, start) stays as
// a backstop.
func (r *PostgresIncidentRepo) CreateFromAlert(ctx context.Context, inc *model.Incident, alertsSince time.Time) (bool, error) {
	if inc.Source != model.SourceGrafanaAlert || inc.AlertGroupKey == nil || inc.AlertStartedAt == nil {
		return false, errors.New("repository: create from alert: source, group key and start time are required")
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("repository: create from alert: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, *inc.AlertGroupKey); err != nil {
		return false, fmt.Errorf("repository: create from alert: lock group: %w", err)
	}

	var (
		prevID            pgtype.UUID
		prevStart, prevAt time.Time
	)
	err = tx.QueryRow(ctx, `
		SELECT id, alert_started_at, COALESCE(alert_last_seen_at, created_at)
		FROM incidents
		WHERE source = 'grafana_alert' AND alert_group_key = $1
		ORDER BY alert_started_at DESC
		LIMIT 1`, *inc.AlertGroupKey).Scan(&prevID, &prevStart, &prevAt)
	switch {
	case err == nil && (prevStart.Equal(*inc.AlertStartedAt) || !alertsSince.After(prevAt)):
		existing, err := scanIncident(tx.QueryRow(ctx, `
			UPDATE incidents SET alert_last_seen_at = GREATEST(COALESCE(alert_last_seen_at, created_at), now())
			WHERE id = $1
			RETURNING `+incidentCols, prevID))
		if err != nil {
			return false, fmt.Errorf("repository: create from alert: touch episode: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return false, fmt.Errorf("repository: create from alert: commit: %w", err)
		}
		*inc = *existing
		return false, nil
	case err != nil && !errors.Is(err, pgx.ErrNoRows):
		return false, fmt.Errorf("repository: create from alert: latest episode: %w", err)
	}

	created, err := scanIncident(tx.QueryRow(ctx, insertIncident+" RETURNING "+incidentCols, insertArgs(inc)...))
	if err != nil {
		return false, fmt.Errorf("repository: create incident from alert: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE incidents SET alert_last_seen_at = now() WHERE id = $1`, toPgtypeUUID(created.ID)); err != nil {
		return false, fmt.Errorf("repository: create from alert: mark seen: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("repository: create from alert: commit: %w", err)
	}
	*inc = *created
	return true, nil
}

func insertArgs(inc *model.Incident) []any {
	source := inc.Source
	if source == "" {
		source = model.SourceAPI
	}
	var payload any // nil → SQL NULL (a nil json.RawMessage would be sent as JSON null)
	if len(inc.AlertPayload) > 0 {
		payload = string(inc.AlertPayload)
	}
	return []any{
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
		string(source),
		inc.AlertGroupKey,
		inc.AlertStartedAt,
		payload,
		inc.CreatedBy,
	}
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

	if params.Source != nil {
		args = append(args, string(*params.Source))
		conditions = append(conditions, fmt.Sprintf("source = $%d", len(args)))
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

// Complete marks a claimed incident COMPLETED and stores its report, in one
// transaction. The update is fenced by leaseToken: if the token is no longer
// current, nothing is written and ErrLeaseLost is returned.
//
// The fenced UPDATE runs first so that a worker that lost its lease never
// inserts a report. lease_expires_at is deliberately not checked: if the
// lease expired but nobody re-claimed the job, the result is still valid.
// rep.ID, IncidentID, RunNumber and CreatedAt are filled in on success.
func (r *PostgresIncidentRepo) Complete(ctx context.Context, id, leaseToken uuid.UUID, rep *model.InvestigationReport) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("repository: complete: begin: %w", err)
	}
	// Rollback after Commit is a no-op, so deferring it is the standard way
	// to guarantee cleanup on every early return (like try/finally in Java).
	defer func() { _ = tx.Rollback(ctx) }()

	var retryCount int
	err = tx.QueryRow(ctx, `
		UPDATE incidents SET
			status           = 'COMPLETED',
			lease_token      = NULL,
			lease_owner      = NULL,
			lease_expires_at = NULL,
			last_error       = NULL,
			updated_at       = now()
		WHERE id = $1 AND lease_token = $2 AND status = 'IN_PROGRESS'
		RETURNING retry_count`,
		toPgtypeUUID(id), toPgtypeUUID(leaseToken),
	).Scan(&retryCount)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrLeaseLost
	}
	if err != nil {
		return fmt.Errorf("repository: complete: fenced update: %w", err)
	}

	if rep.ID == uuid.Nil {
		rep.ID = uuid.New()
	}
	rep.IncidentID = id
	rep.RunNumber = retryCount + 1

	err = tx.QueryRow(ctx, `
		INSERT INTO investigation_reports (
			id, incident_id, run_number, verdict, summary, affected_services,
			report, log_coverage, duration_ms, llm_provider, llm_model,
			prompt_tokens, completion_tokens
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
		RETURNING created_at`,
		toPgtypeUUID(rep.ID), toPgtypeUUID(id), rep.RunNumber, string(rep.Verdict),
		pgSafeText(rep.Summary), pgSafeTexts(rep.AffectedServices), pgSafeJSON(rep.Report), pgSafeJSON(rep.LogCoverage),
		rep.DurationMS, rep.LLMProvider, rep.LLMModel,
		rep.PromptTokens, rep.CompletionTokens,
	).Scan(&rep.CreatedAt)
	if err != nil {
		return fmt.Errorf("repository: complete: insert report: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("repository: complete: commit: %w", err)
	}
	return nil
}

// Fail records a failed attempt, fenced by leaseToken. If attempt_count is
// below maxAttempts the incident goes back to PENDING and becomes runnable
// after backoff; otherwise it becomes FAILED. Returns the new status, or
// ErrLeaseLost.
func (r *PostgresIncidentRepo) Fail(ctx context.Context, id, leaseToken uuid.UUID, errMsg string, maxAttempts int, backoff time.Duration) (model.Status, error) {
	var status string
	err := r.pool.QueryRow(ctx, `
		UPDATE incidents SET
			status           = CASE WHEN attempt_count >= $3 THEN 'FAILED' ELSE 'PENDING' END,
			next_run_at      = now() + $4::interval,
			last_error       = $5,
			lease_token      = NULL,
			lease_owner      = NULL,
			lease_expires_at = NULL,
			updated_at       = now()
		WHERE id = $1 AND lease_token = $2 AND status = 'IN_PROGRESS'
		RETURNING status`,
		toPgtypeUUID(id), toPgtypeUUID(leaseToken), maxAttempts, backoff, pgSafeText(errMsg),
	).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrLeaseLost
	}
	if err != nil {
		return "", fmt.Errorf("repository: fail incident: %w", err)
	}
	return model.Status(status), nil
}

// Release hands a job back at shutdown, fenced by leaseToken: runnable at
// once, and the interrupted attempt is not counted (Claim counted it), since
// a deploy is not the job's fault. Returns ErrLeaseLost if the lease is no
// longer current.
//
// The trade-off: a job that somehow made every shutdown happen would be
// retried without limit. A crash does not release (the reaper requeues and
// the attempt stays counted), so only orderly shutdowns are free.
func (r *PostgresIncidentRepo) Release(ctx context.Context, id, leaseToken uuid.UUID) error {
	tag, err := r.pool.Exec(ctx, `
		UPDATE incidents SET
			status           = 'PENDING',
			attempt_count    = GREATEST(attempt_count - 1, 0),
			next_run_at      = now(),
			lease_token      = NULL,
			lease_owner      = NULL,
			lease_expires_at = NULL,
			updated_at       = now()
		WHERE id = $1 AND lease_token = $2 AND status = 'IN_PROGRESS'`,
		toPgtypeUUID(id), toPgtypeUUID(leaseToken),
	)
	if err != nil {
		return fmt.Errorf("repository: release: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrLeaseLost
	}
	return nil
}

// ReapedIncident is one row the reaper moved out of IN_PROGRESS.
type ReapedIncident struct {
	ID         uuid.UUID
	Status     model.Status // PENDING (requeued) or FAILED (out of attempts)
	LeaseOwner string       // the worker that lost it, for logs
}

// ReapExpired requeues up to limit IN_PROGRESS incidents whose lease has
// expired, or fails them if they are out of attempts.
//
// Safe to run concurrently from several replicas: SKIP LOCKED keeps reapers
// off each other's rows, and a row completed in the meantime no longer
// matches status = 'IN_PROGRESS'. The batch limit keeps each transaction
// short even after a long outage; callers loop while a full batch returns.
func (r *PostgresIncidentRepo) ReapExpired(ctx context.Context, maxAttempts, limit int) ([]ReapedIncident, error) {
	rows, err := r.pool.Query(ctx, `
		WITH expired AS (
			SELECT id, lease_owner FROM incidents
			WHERE status = 'IN_PROGRESS' AND lease_expires_at < now()
			ORDER BY lease_expires_at
			FOR UPDATE SKIP LOCKED
			LIMIT $2
		)
		UPDATE incidents i SET
			status           = CASE WHEN i.attempt_count >= $1 THEN 'FAILED' ELSE 'PENDING' END,
			last_error       = 'lease expired: worker crashed or stalled',
			next_run_at      = now(),
			lease_token      = NULL,
			lease_owner      = NULL,
			lease_expires_at = NULL,
			updated_at       = now()
		FROM expired e
		WHERE i.id = e.id
		RETURNING i.id, i.status, COALESCE(e.lease_owner, '')`,
		maxAttempts, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("repository: reap expired: %w", err)
	}
	defer rows.Close()

	var out []ReapedIncident
	for rows.Next() {
		var (
			pgID   pgtype.UUID
			status string
			ri     ReapedIncident
		)
		if err := rows.Scan(&pgID, &status, &ri.LeaseOwner); err != nil {
			return nil, fmt.Errorf("repository: reap expired: scan: %w", err)
		}
		ri.ID = uuid.UUID(pgID.Bytes)
		ri.Status = model.Status(status)
		out = append(out, ri)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("repository: reap expired: %w", err)
	}
	return out, nil
}

// GetLatestReport returns the report of the incident's most recent run
// (highest run_number), or ErrNotFound if it has none.
func (r *PostgresIncidentRepo) GetLatestReport(ctx context.Context, incidentID uuid.UUID) (*model.InvestigationReport, error) {
	var (
		rep           model.InvestigationReport
		pgID, pgIncID pgtype.UUID
		verdict       string
		report, cover []byte
	)
	err := r.pool.QueryRow(ctx, `
		SELECT id, incident_id, run_number, verdict, summary, affected_services,
		       report, log_coverage, duration_ms, llm_provider, llm_model,
		       prompt_tokens, completion_tokens, created_at
		FROM investigation_reports
		WHERE incident_id = $1
		ORDER BY run_number DESC
		LIMIT 1`, toPgtypeUUID(incidentID),
	).Scan(&pgID, &pgIncID, &rep.RunNumber, &verdict, &rep.Summary, &rep.AffectedServices,
		&report, &cover, &rep.DurationMS, &rep.LLMProvider, &rep.LLMModel,
		&rep.PromptTokens, &rep.CompletionTokens, &rep.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("repository: get latest report: %w", err)
	}
	rep.ID = uuid.UUID(pgID.Bytes)
	rep.IncidentID = uuid.UUID(pgIncID.Bytes)
	rep.Verdict = model.Verdict(verdict)
	rep.Report = report
	rep.LogCoverage = cover
	return &rep, nil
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
		source       string
		inc          model.Incident
	)
	err := s.Scan(
		&pgID, &inc.Title, &inc.Description, &inc.Services, &inc.RequestID,
		&inc.WindowStart, &inc.WindowEnd, &status, &inc.AttemptCount, &inc.RetryCount,
		&inc.NextRunAt, &pgLeaseToken, &inc.LeaseOwner, &inc.LeaseExpiresAt, &inc.LastError,
		&inc.CreatedAt, &inc.UpdatedAt, &source, &inc.AlertGroupKey, &inc.AlertStartedAt,
		&inc.CreatedBy,
	)
	if err != nil {
		return nil, err
	}
	inc.ID = uuid.UUID(pgID.Bytes)
	inc.Status = model.Status(status)
	inc.Source = model.Source(source)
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
		return pageCursor{}, fmt.Errorf("%w: %w", ErrInvalidCursor, err)
	}
	var c pageCursor
	if err := json.Unmarshal(b, &c); err != nil {
		return pageCursor{}, fmt.Errorf("%w: %w", ErrInvalidCursor, err)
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

// QueueState is the active part of the job queue.
type QueueState struct {
	Pending, InProgress int
	OldestDue           time.Duration // oldest PENDING job past its next_run_at; 0 if none
}

// QueueState reads it in one statement, using the database clock (the one
// clock every replica agrees on). It touches only active rows; finished
// incidents, the bulk of the table over time, are not counted here.
func (r *PostgresIncidentRepo) QueueState(ctx context.Context) (QueueState, error) {
	var (
		qs     QueueState
		oldest float64
	)
	err := r.pool.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE status = 'PENDING'),
		       count(*) FILTER (WHERE status = 'IN_PROGRESS'),
		       coalesce(extract(epoch FROM now() - min(next_run_at)
		                FILTER (WHERE status = 'PENDING' AND next_run_at <= now())), 0)::float8
		FROM incidents
		WHERE status IN ('PENDING', 'IN_PROGRESS')`).Scan(&qs.Pending, &qs.InProgress, &oldest)
	if err != nil {
		return QueueState{}, fmt.Errorf("repository: queue state: %w", err)
	}
	qs.OldestDue = time.Duration(oldest * float64(time.Second))
	return qs, nil
}
