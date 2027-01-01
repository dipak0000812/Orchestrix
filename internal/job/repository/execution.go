package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/dipak0000812/orchestrix/internal/job/model"
	"github.com/dipak0000812/orchestrix/internal/job/state"
)

var (
	// ErrParentNotFound means a dependency does not exist for this owner.
	ErrParentNotFound = errors.New("parent job not found")
	// ErrParentDead means a dependency can never succeed.
	ErrParentDead = errors.New("parent job already failed or was cancelled")
)

// ReapedJob is a RUNNING job that was taken back from a silent worker.
type ReapedJob struct {
	ID    string
	State state.State
}

// ExecutionRepository is what running jobs needs on top of plain storage.
// Every write is conditional on the job still being in the expected state and
// on the same attempt, so a worker that lost its job cannot overwrite it.
type ExecutionRepository interface {
	StartJob(ctx context.Context, id string, lease time.Duration) (attempt int, ok bool, err error)
	Heartbeat(ctx context.Context, id string, attempt int, lease time.Duration) (bool, error)
	CompleteJob(ctx context.Context, id string, attempt int) (bool, error)
	FailJob(ctx context.Context, id string, attempt int, reason string, retry bool, delay time.Duration) (state.State, bool, error)
	RequeueScheduledJob(ctx context.Context, id string) error
	ReapExpired(ctx context.Context) ([]ReapedJob, error)
	ReconcileWaiting(ctx context.Context) (activated, cancelled int64, err error)
	CountQueued(ctx context.Context) (int, error)
}

// CreateWithParents saves a job and its dependency edges in one transaction.
// Parents are share-locked, so none of them can change state until commit: a
// parent finishing concurrently will see every edge, or none of the job.
func (r *PostgresJobRepository) CreateWithParents(ctx context.Context, job *model.Job, parentIDs []string) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	rows, err := tx.Query(ctx, `
		SELECT state FROM jobs
		WHERE id = ANY($1) AND owner_key_id IS NOT DISTINCT FROM $2
		ORDER BY id
		FOR SHARE`, parentIDs, job.OwnerKeyID)
	if err != nil {
		return fmt.Errorf("lock parents: %w", err)
	}
	states, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("read parents: %w", err)
	}
	if len(states) != len(parentIDs) {
		return ErrParentNotFound
	}

	job.State = state.PENDING
	for _, s := range states {
		switch state.State(s) {
		case state.FAILED, state.CANCELLED:
			return ErrParentDead
		case state.SUCCEEDED:
		default:
			job.State = state.WAITING
		}
	}

	if err := insertJob(ctx, tx, job); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO job_dependencies (parent_job_id, child_job_id)
		SELECT unnest($1::text[]), $2`, parentIDs, job.ID); err != nil {
		return fmt.Errorf("save dependencies: %w", err)
	}
	return tx.Commit(ctx)
}

// ParentsOf loads the dependencies of many jobs with a single query.
func (r *PostgresJobRepository) ParentsOf(ctx context.Context, childIDs []string) (map[string][]string, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT child_job_id, parent_job_id FROM job_dependencies
		WHERE child_job_id = ANY($1)
		ORDER BY child_job_id, parent_job_id`, childIDs)
	if err != nil {
		return nil, fmt.Errorf("load dependencies: %w", err)
	}
	defer rows.Close()

	parents := make(map[string][]string)
	for rows.Next() {
		var child, parent string
		if err := rows.Scan(&child, &parent); err != nil {
			return nil, fmt.Errorf("scan dependency: %w", err)
		}
		parents[child] = append(parents[child], parent)
	}
	return parents, rows.Err()
}

// StartJob moves a SCHEDULED job to RUNNING and gives the caller a lease on it.
func (r *PostgresJobRepository) StartJob(ctx context.Context, id string, lease time.Duration) (int, bool, error) {
	var attempt int
	err := r.pool.QueryRow(ctx, `
		UPDATE jobs
		SET state = 'RUNNING', started_at = now(),
		    lease_expires_at = now() + make_interval(secs => $2)
		WHERE id = $1 AND state = 'SCHEDULED'
		RETURNING attempt`, id, lease.Seconds()).Scan(&attempt)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("start job: %w", err)
	}
	return attempt, true, nil
}

// Heartbeat extends the lease. false means the job is no longer ours.
func (r *PostgresJobRepository) Heartbeat(ctx context.Context, id string, attempt int, lease time.Duration) (bool, error) {
	tag, err := r.pool.Exec(ctx, `
		UPDATE jobs SET lease_expires_at = now() + make_interval(secs => $3)
		WHERE id = $1 AND attempt = $2 AND state = 'RUNNING'`, id, attempt, lease.Seconds())
	if err != nil {
		return false, fmt.Errorf("heartbeat: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// CompleteJob records success for the attempt that was started.
func (r *PostgresJobRepository) CompleteJob(ctx context.Context, id string, attempt int) (bool, error) {
	tag, err := r.pool.Exec(ctx, `
		UPDATE jobs SET state = 'SUCCEEDED', completed_at = now(), lease_expires_at = NULL
		WHERE id = $1 AND attempt = $2 AND state = 'RUNNING'`, id, attempt)
	if err != nil {
		return false, fmt.Errorf("complete job: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// FailJob records a failure and either schedules a retry or ends the job. The
// retry time comes from the database clock, the same clock that reads it.
func (r *PostgresJobRepository) FailJob(ctx context.Context, id string, attempt int, reason string, retry bool, delay time.Duration) (state.State, bool, error) {
	var next string
	err := r.pool.QueryRow(ctx, `
		UPDATE jobs SET
			state        = CASE WHEN $4 AND attempt < max_attempts THEN 'RETRYING' ELSE 'FAILED' END,
			attempt      = CASE WHEN $4 AND attempt < max_attempts THEN attempt + 1 ELSE attempt END,
			next_run_at  = CASE WHEN $4 AND attempt < max_attempts THEN now() + make_interval(secs => $5) END,
			completed_at = CASE WHEN $4 AND attempt < max_attempts THEN NULL ELSE now() END,
			last_error   = $3,
			lease_expires_at = NULL
		WHERE id = $1 AND attempt = $2 AND state = 'RUNNING'
		RETURNING state`, id, attempt, reason, retry, delay.Seconds()).Scan(&next)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("fail job: %w", err)
	}
	return state.State(next), true, nil
}

// ReapExpired takes back RUNNING jobs whose worker stopped renewing the lease.
func (r *PostgresJobRepository) ReapExpired(ctx context.Context) ([]ReapedJob, error) {
	rows, err := r.pool.Query(ctx, `
		UPDATE jobs SET
			state        = CASE WHEN attempt < max_attempts THEN 'RETRYING' ELSE 'FAILED' END,
			next_run_at  = CASE WHEN attempt < max_attempts THEN now() END,
			completed_at = CASE WHEN attempt < max_attempts THEN NULL ELSE now() END,
			attempt      = LEAST(attempt + 1, max_attempts),
			last_error   = 'worker stopped renewing its lease (crash or stall)',
			lease_expires_at = NULL
		WHERE state = 'RUNNING' AND (lease_expires_at IS NULL OR lease_expires_at < now())
		RETURNING id, state`)
	if err != nil {
		return nil, fmt.Errorf("reap expired leases: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[ReapedJob])
}

// ReconcileWaiting repairs WAITING jobs whose parents have already finished,
// which happens if the process dies between a parent finishing and the update
// of its children.
func (r *PostgresJobRepository) ReconcileWaiting(ctx context.Context) (int64, int64, error) {
	cancelled, err := r.pool.Exec(ctx, `
		UPDATE jobs c SET state = 'CANCELLED', completed_at = now(),
		       last_error = 'a parent job failed or was cancelled'
		WHERE c.state = 'WAITING' AND EXISTS (
			SELECT 1 FROM job_dependencies d JOIN jobs p ON p.id = d.parent_job_id
			WHERE d.child_job_id = c.id AND p.state IN ('FAILED', 'CANCELLED'))`)
	if err != nil {
		return 0, 0, fmt.Errorf("cancel stranded jobs: %w", err)
	}
	activated, err := r.pool.Exec(ctx, `
		UPDATE jobs c SET state = 'PENDING'
		WHERE c.state = 'WAITING'
		  AND EXISTS (SELECT 1 FROM job_dependencies d WHERE d.child_job_id = c.id)
		  AND NOT EXISTS (
			SELECT 1 FROM job_dependencies d JOIN jobs p ON p.id = d.parent_job_id
			WHERE d.child_job_id = c.id AND p.state <> 'SUCCEEDED')`)
	if err != nil {
		return 0, cancelled.RowsAffected(), fmt.Errorf("activate stranded jobs: %w", err)
	}
	return activated.RowsAffected(), cancelled.RowsAffected(), nil
}

// CountQueued is the number of jobs waiting for a worker.
func (r *PostgresJobRepository) CountQueued(ctx context.Context) (int, error) {
	var n int
	err := r.pool.QueryRow(ctx,
		`SELECT count(*) FROM jobs WHERE state IN ('PENDING', 'SCHEDULED', 'RETRYING')`).Scan(&n)
	return n, err
}
