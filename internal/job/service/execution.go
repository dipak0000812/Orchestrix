package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/dipak0000812/orchestrix/internal/job/state"
)

// ErrLeaseLost means the job was cancelled or given to someone else while this
// worker had it. The worker's result must be thrown away.
var ErrLeaseLost = errors.New("job is no longer owned by this worker")

const maxErrorLength = 1000

// StartJob marks a claimed job RUNNING. ok is false if it is no longer claimable.
func (s *JobService) StartJob(ctx context.Context, id string, lease time.Duration) (attempt int, ok bool, err error) {
	return s.exec.StartJob(ctx, id, lease)
}

// Heartbeat keeps a running job's lease alive. false means stop working on it.
func (s *JobService) Heartbeat(ctx context.Context, id string, attempt int, lease time.Duration) (bool, error) {
	return s.exec.Heartbeat(ctx, id, attempt, lease)
}

// Release returns a claimed job that was never started to the queue.
func (s *JobService) Release(ctx context.Context, id string) error {
	return s.exec.RequeueScheduledJob(ctx, id)
}

// CompleteJob records success and unblocks dependent jobs.
func (s *JobService) CompleteJob(ctx context.Context, id string, attempt int) error {
	ok, err := s.exec.CompleteJob(ctx, id, attempt)
	if err != nil {
		return err
	}
	if !ok {
		return ErrLeaseLost
	}
	if s.resolver != nil {
		if err := s.resolver.OnJobSucceeded(ctx, id); err != nil {
			return fmt.Errorf("activate dependent jobs: %w", err)
		}
	}
	return nil
}

// FailJob records why an attempt failed and returns the job's new state.
func (s *JobService) FailJob(ctx context.Context, id string, attempt int, cause error, retryable bool) (state.State, error) {
	reason := strings.ToValidUTF8(cause.Error(), "?")
	if len(reason) > maxErrorLength {
		reason = strings.ToValidUTF8(reason[:maxErrorLength], "")
	}
	next, ok, err := s.exec.FailJob(ctx, id, attempt, reason, retryable, s.retryConfig.CalculateBackoff(attempt))
	if err != nil {
		return "", err
	}
	if !ok {
		return "", ErrLeaseLost
	}
	if next == state.FAILED && s.resolver != nil {
		if err := s.resolver.OnJobFailed(ctx, id); err != nil {
			return next, fmt.Errorf("cancel dependent jobs: %w", err)
		}
	}
	return next, nil
}

// Maintain recovers jobs from workers that died and repairs stranded waiters.
// It returns a short description of anything it changed.
func (s *JobService) Maintain(ctx context.Context) (string, error) {
	reaped, err := s.exec.ReapExpired(ctx)
	if err != nil {
		return "", err
	}
	for _, job := range reaped {
		if job.State == state.FAILED && s.resolver != nil {
			if err := s.resolver.OnJobFailed(ctx, job.ID); err != nil {
				return "", err
			}
		}
	}
	activated, cancelled, err := s.exec.ReconcileWaiting(ctx)
	if err != nil {
		return "", err
	}
	if len(reaped) == 0 && activated == 0 && cancelled == 0 {
		return "", nil
	}
	return fmt.Sprintf("reaped %d, activated %d, cancelled %d", len(reaped), activated, cancelled), nil
}

// QueuedCount is the number of jobs waiting for a worker.
func (s *JobService) QueuedCount(ctx context.Context) (int, error) {
	return s.exec.CountQueued(ctx)
}
