package repository

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/dipak0000812/orchestrix/internal/job/model"
	"github.com/dipak0000812/orchestrix/internal/job/state"
)

// PostgresJobRepository implements JobRepository using PostgreSQL.
type PostgresJobRepository struct {
	pool *pgxpool.Pool
}

// NewPostgresJobRepository creates a new PostgreSQL-backed job repository.
func NewPostgresJobRepository(pool *pgxpool.Pool) *PostgresJobRepository {
	return &PostgresJobRepository{
		pool: pool,
	}
}

// Create inserts a new job into the database.
func (r *PostgresJobRepository) Create(ctx context.Context, job *model.Job) error {
	return insertJob(ctx, r.pool, job)
}

type execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

func insertJob(ctx context.Context, db execer, job *model.Job) error {
	query := `
		INSERT INTO jobs (
			id, type, payload, state, attempt, max_attempts, last_error,
			next_run_at, created_at, scheduled_at, started_at, completed_at,
			owner_key_id
		) VALUES (
			$1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13
		)
	`

	_, err := db.Exec(
		ctx,
		query,
		job.ID,
		job.Type,
		job.Payload,
		job.State,
		job.Attempt,
		job.MaxAttempts,
		job.LastError,
		job.NextRunAt,
		job.CreatedAt,
		job.ScheduledAt,
		job.StartedAt,
		job.CompletedAt,
		job.OwnerKeyID,
	)
	if err != nil {
		return fmt.Errorf("failed to create job: %w", err)
	}
	return nil
}

// GetByID retrieves a job by its ID.
func (r *PostgresJobRepository) GetByID(ctx context.Context, id string) (*model.Job, error) {
	query := `
		SELECT 
			id, type, payload, state, attempt, max_attempts, last_error,
			next_run_at, created_at, scheduled_at, started_at, completed_at,
			owner_key_id
		FROM jobs
		WHERE id = $1
	`

	var job model.Job
	err := r.pool.QueryRow(ctx, query, id).Scan(
		&job.ID,
		&job.Type,
		&job.Payload,
		&job.State,
		&job.Attempt,
		&job.MaxAttempts,
		&job.LastError,
		&job.NextRunAt,
		&job.CreatedAt,
		&job.ScheduledAt,
		&job.StartedAt,
		&job.CompletedAt,
		&job.OwnerKeyID,
	)

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil // Job not found, return nil without error
		}
		return nil, fmt.Errorf("failed to get job by ID: %w", err)
	}

	return &job, nil
}

// UpdateState updates only the state field of a job.
func (r *PostgresJobRepository) UpdateState(ctx context.Context, id string, newState state.State) error {
	query := `
		UPDATE jobs
		SET state = $1
		WHERE id = $2
	`

	result, err := r.pool.Exec(ctx, query, newState, id)
	if err != nil {
		return fmt.Errorf("failed to update job state: %w", err)
	}

	if result.RowsAffected() == 0 {
		return fmt.Errorf("job not found: %s", id)
	}

	return nil
}

// Update modifies all fields of an existing job.
func (r *PostgresJobRepository) Update(ctx context.Context, job *model.Job) error {
	query := `
		UPDATE jobs
		SET 
			type = $2,
			payload = $3,
			state = $4,
			attempt = $5,
			max_attempts = $6,
			last_error = $7,
			next_run_at = $8,
			created_at = $9,
			scheduled_at = $10,
			started_at = $11,
			completed_at = $12
		WHERE id = $1
	`

	result, err := r.pool.Exec(
		ctx,
		query,
		job.ID,
		job.Type,
		job.Payload,
		job.State,
		job.Attempt,
		job.MaxAttempts,
		job.LastError,
		job.NextRunAt,
		job.CreatedAt,
		job.ScheduledAt,
		job.StartedAt,
		job.CompletedAt,
	)

	if err != nil {
		return fmt.Errorf("failed to update job: %w", err)
	}

	if result.RowsAffected() == 0 {
		return fmt.Errorf("job not found: %s", job.ID)
	}

	return nil
}

// UpdateIfState writes a job only when its persisted state still matches the
// state observed by the caller. This prevents stale workers from overwriting a
// concurrent cancellation or another terminal transition.
func (r *PostgresJobRepository) UpdateIfState(ctx context.Context, job *model.Job, expectedState state.State) error {
	query := `
		UPDATE jobs
		SET
			type = $2,
			payload = $3,
			state = $4,
			attempt = $5,
			max_attempts = $6,
			last_error = $7,
			next_run_at = $8,
			created_at = $9,
			scheduled_at = $10,
			started_at = $11,
			completed_at = $12
		WHERE id = $1 AND state = $13
	`

	result, err := r.pool.Exec(
		ctx,
		query,
		job.ID,
		job.Type,
		job.Payload,
		job.State,
		job.Attempt,
		job.MaxAttempts,
		job.LastError,
		job.NextRunAt,
		job.CreatedAt,
		job.ScheduledAt,
		job.StartedAt,
		job.CompletedAt,
		expectedState,
	)
	if err != nil {
		return fmt.Errorf("conditionally update job: %w", err)
	}
	if result.RowsAffected() == 0 {
		return fmt.Errorf("%w: job %s was no longer %s", ErrStateConflict, job.ID, expectedState)
	}
	return nil
}

// ListByState returns jobs with a specific state, ordered by creation time.
func (r *PostgresJobRepository) ListByState(ctx context.Context, jobState state.State, limit int) ([]*model.Job, error) {
	query := `
		SELECT 
			id, type, payload, state, attempt, max_attempts, last_error,
			next_run_at, created_at, scheduled_at, started_at, completed_at
		FROM jobs
		WHERE state = $1
		ORDER BY created_at ASC
		LIMIT $2
	`

	rows, err := r.pool.Query(ctx, query, jobState, limit)
	if err != nil {
		return nil, fmt.Errorf("failed to list jobs by state: %w", err)
	}
	defer rows.Close()

	var jobs []*model.Job
	for rows.Next() {
		var job model.Job
		err := rows.Scan(
			&job.ID,
			&job.Type,
			&job.Payload,
			&job.State,
			&job.Attempt,
			&job.MaxAttempts,
			&job.LastError,
			&job.NextRunAt,
			&job.CreatedAt,
			&job.ScheduledAt,
			&job.StartedAt,
			&job.CompletedAt,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan job: %w", err)
		}
		jobs = append(jobs, &job)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating jobs: %w", err)
	}

	return jobs, nil
}

// ListByStateAndOwner returns jobs in a specific state, owned by the given
// API key, ordered by creation time. See interface doc comment for why
// this filters in SQL rather than in application code after ListByState.
func (r *PostgresJobRepository) ListByStateAndOwner(ctx context.Context, jobState state.State, ownerKeyID string, limit int) ([]*model.Job, error) {
	query := `
		SELECT 
			id, type, payload, state, attempt, max_attempts, last_error,
			next_run_at, created_at, scheduled_at, started_at, completed_at,
			owner_key_id
		FROM jobs
		WHERE state = $1 AND owner_key_id = $2
		ORDER BY created_at ASC
		LIMIT $3
	`

	rows, err := r.pool.Query(ctx, query, jobState, ownerKeyID, limit)
	if err != nil {
		return nil, fmt.Errorf("failed to list jobs by state and owner: %w", err)
	}
	defer rows.Close()

	var jobs []*model.Job
	for rows.Next() {
		var job model.Job
		err := rows.Scan(
			&job.ID,
			&job.Type,
			&job.Payload,
			&job.State,
			&job.Attempt,
			&job.MaxAttempts,
			&job.LastError,
			&job.NextRunAt,
			&job.CreatedAt,
			&job.ScheduledAt,
			&job.StartedAt,
			&job.CompletedAt,
			&job.OwnerKeyID,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan job: %w", err)
		}
		jobs = append(jobs, &job)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating jobs: %w", err)
	}

	return jobs, nil
}

// CountByState returns the number of jobs currently in the given state,
// via a single aggregate COUNT query. Exists specifically so callers that
// only need a count (e.g. progress monitoring during a large backlog
// drain) aren't forced to fetch every matching row's full payload via
// ListByState -- at real scale (hundreds of thousands+ of terminal jobs),
// polling with ListByState would itself pull that much JSONB data into
// memory repeatedly, distorting whatever it's trying to measure.
func (r *PostgresJobRepository) CountByState(ctx context.Context, jobState state.State) (int, error) {
	var count int
	err := r.pool.QueryRow(ctx, `SELECT count(*) FROM jobs WHERE state = $1`, jobState).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("failed to count jobs by state: %w", err)
	}
	return count, nil
}

// Delete removes a job from the database.
func (r *PostgresJobRepository) Delete(ctx context.Context, id string) error {
	query := `DELETE FROM jobs WHERE id = $1`

	result, err := r.pool.Exec(ctx, query, id)
	if err != nil {
		return fmt.Errorf("failed to delete job: %w", err)
	}

	if result.RowsAffected() == 0 {
		return fmt.Errorf("job not found: %s", id)
	}

	return nil
}

// claimSQL claims runnable jobs in one statement, taking turns between API keys.
//
// ready reads at most $1 PENDING and $1 RETRYING jobs per key through
// (owner_key_id, state, created_at), so the cost grows with the number of keys,
// not with the size of the backlog. picked orders them by their position within
// their own key, which is what stops one large backlog from blocking others.
// SKIP LOCKED lets several schedulers claim at once without taking the same row.
const claimSQL = `
WITH ready AS (
	SELECT c.id, c.created_at, c.turn
	FROM api_keys k
	CROSS JOIN LATERAL (
		SELECT q.id, q.created_at, row_number() OVER (ORDER BY q.created_at, q.id) AS turn
		FROM (
			(SELECT id, created_at FROM jobs
			  WHERE owner_key_id = k.id AND state = 'PENDING'
			  ORDER BY created_at LIMIT $1)
			UNION ALL
			(SELECT id, created_at FROM jobs
			  WHERE owner_key_id = k.id AND state = 'RETRYING' AND next_run_at <= now()
			  ORDER BY created_at LIMIT $1)
		) q
	) c
	WHERE c.turn <= $1
	UNION ALL
	(SELECT id, created_at, row_number() OVER (ORDER BY created_at, id)
	   FROM jobs
	  WHERE owner_key_id IS NULL
	    AND (state = 'PENDING' OR (state = 'RETRYING' AND next_run_at <= now()))
	  ORDER BY created_at LIMIT $1)
),
picked AS MATERIALIZED (
	SELECT j.id
	FROM jobs j
	JOIN ready r ON r.id = j.id
	WHERE j.state = 'PENDING' OR (j.state = 'RETRYING' AND j.next_run_at <= now())
	ORDER BY r.turn, r.created_at, r.id
	LIMIT $1
	FOR UPDATE OF j SKIP LOCKED
)
UPDATE jobs SET state = 'SCHEDULED', scheduled_at = now(), next_run_at = NULL
FROM picked
WHERE jobs.id = picked.id
RETURNING jobs.id, jobs.type, jobs.payload, jobs.state, jobs.attempt, jobs.max_attempts,
	jobs.last_error, jobs.next_run_at, jobs.created_at, jobs.scheduled_at,
	jobs.started_at, jobs.completed_at, jobs.owner_key_id`

// ClaimPendingJobs moves up to limit runnable jobs to SCHEDULED and returns them.
func (r *PostgresJobRepository) ClaimPendingJobs(ctx context.Context, limit int) ([]*model.Job, error) {
	rows, err := r.pool.Query(ctx, claimSQL, limit)
	if err != nil {
		return nil, fmt.Errorf("claim jobs: %w", err)
	}
	defer rows.Close()

	jobs := []*model.Job{}
	for rows.Next() {
		job := &model.Job{}
		if err := rows.Scan(
			&job.ID, &job.Type, &job.Payload, &job.State, &job.Attempt,
			&job.MaxAttempts, &job.LastError, &job.NextRunAt, &job.CreatedAt,
			&job.ScheduledAt, &job.StartedAt, &job.CompletedAt, &job.OwnerKeyID,
		); err != nil {
			return nil, fmt.Errorf("scan claimed job: %w", err)
		}
		jobs = append(jobs, job)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("claim jobs: %w", err)
	}
	sort.Slice(jobs, func(i, j int) bool { return jobs[i].CreatedAt.Before(jobs[j].CreatedAt) })
	return jobs, nil
}

// RequeueScheduledJob returns a claimed job to PENDING when it could not be
// delivered to the in-memory worker channel. The state predicate prevents an
// already-running job from being accidentally requeued.
func (r *PostgresJobRepository) RequeueScheduledJob(ctx context.Context, id string) error {
	query := `
		UPDATE jobs
		SET state = $1, scheduled_at = NULL
		WHERE id = $2 AND state = $3
	`
	result, err := r.pool.Exec(ctx, query, state.PENDING, id, state.SCHEDULED)
	if err != nil {
		return fmt.Errorf("requeue scheduled job: %w", err)
	}
	if result.RowsAffected() == 0 {
		return fmt.Errorf("%w: job %s was no longer SCHEDULED", ErrStateConflict, id)
	}
	return nil
}

// RecoverStaleScheduledJobs returns jobs that were claimed but never picked up
// by a worker, for example after a process exits between DB claim and channel
// dispatch. RUNNING jobs are deliberately excluded because they require a
// heartbeat-based recovery protocol to reclaim safely.
func (r *PostgresJobRepository) RecoverStaleScheduledJobs(ctx context.Context, staleBefore time.Time) (int64, error) {
	query := `
		UPDATE jobs
		SET state = $1, scheduled_at = NULL
		WHERE state = $2 AND scheduled_at < $3
	`
	result, err := r.pool.Exec(ctx, query, state.PENDING, state.SCHEDULED, staleBefore)
	if err != nil {
		return 0, fmt.Errorf("recover stale scheduled jobs: %w", err)
	}
	return result.RowsAffected(), nil
}

// GetParents returns all parent job IDs for a given job.
func (r *PostgresJobRepository) GetParents(ctx context.Context, jobID string) ([]string, error) {
	query := `
		SELECT parent_job_id 
		FROM job_dependencies 
		WHERE child_job_id = $1
	`
	rows, err := r.pool.Query(ctx, query, jobID)
	if err != nil {
		return nil, fmt.Errorf("failed to get parents of %s: %w", jobID, err)
	}
	defer rows.Close()

	var parents []string
	for rows.Next() {
		var parentID string
		if err := rows.Scan(&parentID); err != nil {
			return nil, fmt.Errorf("failed to scan parent ID: %w", err)
		}
		parents = append(parents, parentID)
	}
	return parents, rows.Err()
}

// GetChildren returns all child job IDs for a given job.
func (r *PostgresJobRepository) GetChildren(ctx context.Context, jobID string) ([]string, error) {
	query := `
		SELECT child_job_id 
		FROM job_dependencies 
		WHERE parent_job_id = $1
	`
	rows, err := r.pool.Query(ctx, query, jobID)
	if err != nil {
		return nil, fmt.Errorf("failed to get children of %s: %w", jobID, err)
	}
	defer rows.Close()

	var children []string
	for rows.Next() {
		var childID string
		if err := rows.Scan(&childID); err != nil {
			return nil, fmt.Errorf("failed to scan child ID: %w", err)
		}
		children = append(children, childID)
	}
	return children, rows.Err()
}

// AddDependency creates a parent → child relationship in the database.
func (r *PostgresJobRepository) AddDependency(ctx context.Context, parentID, childID string) error {
	query := `
		INSERT INTO job_dependencies (parent_job_id, child_job_id)
		VALUES ($1, $2)
		ON CONFLICT (parent_job_id, child_job_id) DO NOTHING
	`
	_, err := r.pool.Exec(ctx, query, parentID, childID)
	if err != nil {
		return fmt.Errorf("failed to add dependency %s → %s: %w", parentID, childID, err)
	}
	return nil
}

// UpdateJobStateIfCurrent conditionally applies a dependency transition.
// Used by the dependency resolver to transition WAITING → PENDING or CANCELLED.
func (r *PostgresJobRepository) UpdateJobStateIfCurrent(ctx context.Context, jobID string, expectedState, newState state.State) (bool, error) {
	query := `
		UPDATE jobs
		SET state = $1,
			completed_at = CASE WHEN $1 = $4 THEN NOW() ELSE completed_at END
		WHERE id = $2 AND state = $3
	`
	result, err := r.pool.Exec(ctx, query, newState, jobID, expectedState, state.CANCELLED)
	if err != nil {
		return false, fmt.Errorf("conditionally update state of job %s to %s: %w", jobID, newState, err)
	}
	if result.RowsAffected() == 0 {
		return false, nil
	}
	return true, nil
}
