package worker

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dipak0000812/orchestrix/internal/executor"
	"github.com/dipak0000812/orchestrix/internal/job/model"
	"github.com/dipak0000812/orchestrix/internal/job/service"
	"github.com/dipak0000812/orchestrix/internal/job/state"
	"github.com/dipak0000812/orchestrix/internal/metrics"
)

// WorkerPool manages a pool of workers that execute jobs.
type WorkerPool struct {
	numWorkers          int
	jobChannel          chan *model.Job
	executors           *executor.ExecutorRegistry
	service             *service.JobService
	metrics             *metrics.Metrics
	jobTimeout          time.Duration
	shutdownGracePeriod time.Duration
	// forceStopTimeout bounds how long Stop() waits after force-cancelling
	// in-flight job contexts. Cancellation only helps executors that
	// actually check ctx.Done(); Go cannot forcibly kill a goroutine stuck
	// in a call that ignores its context, so this is a hard ceiling on how
	// long Stop() itself will block, accepting that a truly hung worker's
	// goroutine may be left running (leaked) rather than ever blocking
	// process shutdown indefinitely.
	forceStopTimeout time.Duration

	// A running job's lease lasts leaseDuration and is renewed every
	// heartbeatEvery. The heartbeat is also how a worker learns that its job
	// was cancelled.
	leaseDuration  time.Duration
	heartbeatEvery time.Duration
	// onIdle, if set, is called when a worker is ready for more work.
	onIdle func()

	// stopCh signals workers to stop picking up new jobs. It is separate
	// from hardCtx so that Stop() does not immediately cancel in-flight
	// job execution.
	stopCh   chan struct{}
	stopOnce sync.Once

	// hardCtx is the parent context for in-flight job execution. It is
	// only cancelled if shutdownGracePeriod elapses without all workers
	// finishing on their own, so a graceful shutdown gives running jobs a
	// real chance to complete instead of aborting them immediately.
	hardCtx    context.Context
	hardCancel context.CancelFunc

	wg sync.WaitGroup
}

// NewWorkerPool creates a new worker pool.
func NewWorkerPool(
	numWorkers int,
	jobChannel chan *model.Job,
	executors *executor.ExecutorRegistry,
	jobService *service.JobService,
	m *metrics.Metrics,
	jobTimeout time.Duration,
) *WorkerPool {
	hardCtx, hardCancel := context.WithCancel(context.Background())

	return &WorkerPool{
		numWorkers: numWorkers,
		jobChannel: jobChannel,
		executors:  executors,
		service:    jobService,
		metrics:    m,
		jobTimeout: jobTimeout,
		// Give an in-flight job at least its own full timeout to finish
		// naturally before the pool force-cancels it on shutdown.
		shutdownGracePeriod: jobTimeout,
		// After force-cancelling, allow a further bounded window for
		// cooperative executors to actually unwind before giving up.
		forceStopTimeout: 5 * time.Second,
		leaseDuration:    15 * time.Second,
		heartbeatEvery:   time.Second,
		stopCh:           make(chan struct{}),
		hardCtx:          hardCtx,
		hardCancel:       hardCancel,
	}
}

// Start spawns worker goroutines.
func (p *WorkerPool) Start() {
	for i := 0; i < p.numWorkers; i++ {
		p.wg.Add(1)
		go p.worker(i)
	}
	log.Printf("Worker pool started with %d workers", p.numWorkers)
}

// Stop gracefully stops all workers. It stops handing out new jobs
// immediately, then waits up to shutdownGracePeriod for in-flight jobs to
// finish on their own. If that elapses, it cancels in-flight job contexts
// (which only helps executors that actually check ctx.Done()) and waits
// one further bounded window (forceStopTimeout). If a worker is still not
// done after that -- e.g. it's blocked in a call that ignores context
// entirely -- Stop() logs a warning and returns anyway rather than risking
// an indefinite block on process shutdown; that worker's goroutine is
// leaked until it eventually finishes on its own.
func (p *WorkerPool) Stop() {
	log.Println("Worker pool stopping...")
	p.stopOnce.Do(func() { close(p.stopCh) })

	done := make(chan struct{})
	go func() {
		p.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		log.Println("Worker pool stopped (all in-flight jobs completed)")
		return
	case <-time.After(p.shutdownGracePeriod):
		log.Printf("Worker pool: shutdown grace period (%v) exceeded, cancelling in-flight job contexts", p.shutdownGracePeriod)
		p.hardCancel()
	}

	select {
	case <-done:
		log.Println("Worker pool stopped (forced)")
	case <-time.After(p.forceStopTimeout):
		log.Printf("Worker pool: still waiting on workers after the forced-shutdown window (%v); they are likely blocked in non-cancellable work and will be abandoned", p.forceStopTimeout)
	}
}

// SetIdleNotifier registers a callback run after each job, so the scheduler can
// refill the queue without waiting for its next tick. Call before Start.
func (p *WorkerPool) SetIdleNotifier(fn func()) {
	p.onIdle = fn
}

// worker is the main worker loop.
func (p *WorkerPool) worker(id int) {
	defer p.wg.Done()

	log.Printf("Worker %d started", id)
	defer log.Printf("Worker %d stopping", id)

	for {
		// Checked on its own first: a select with both channels ready picks
		// at random and could start a new job during shutdown.
		select {
		case <-p.stopCh:
			return
		default:
		}

		select {
		case <-p.stopCh:
			return
		case job := <-p.jobChannel:
			select {
			case <-p.stopCh:
				p.release(job)
				return
			default:
			}
			p.executeJob(id, job)
			if p.onIdle != nil {
				p.onIdle()
			}
		}
	}
}

// recordTimeout bounds the writes that save a job's outcome.
const recordTimeout = 5 * time.Second

func (p *WorkerPool) release(job *model.Job) {
	ctx, cancel := context.WithTimeout(context.Background(), recordTimeout)
	defer cancel()
	if err := p.service.Release(ctx, job.ID); err != nil {
		log.Printf("Failed to release job %s: %v", job.ID, err)
	}
}

// executeJob runs one claimed job under a lease and records the outcome.
func (p *WorkerPool) executeJob(workerID int, job *model.Job) {
	startCtx, cancelStart := context.WithTimeout(context.Background(), recordTimeout)
	attempt, ok, err := p.service.StartJob(startCtx, job.ID, p.leaseDuration)
	cancelStart()
	if err != nil {
		log.Printf("Worker %d failed to start job %s: %v", workerID, job.ID, err)
		return
	}
	if !ok {
		log.Printf("Worker %d skipping job %s: no longer SCHEDULED", workerID, job.ID)
		return
	}
	log.Printf("Worker %d executing job %s (type: %s, attempt: %d)", workerID, job.ID, job.Type, attempt)

	ctx, cancel := context.WithTimeout(p.hardCtx, p.jobTimeout)
	defer cancel()

	var lost atomic.Bool
	heartbeatDone := make(chan struct{})
	heartbeatStopped := make(chan struct{})
	go func() {
		defer close(heartbeatStopped)
		ticker := time.NewTicker(p.heartbeatEvery)
		defer ticker.Stop()
		for {
			select {
			case <-heartbeatDone:
				return
			case <-ticker.C:
				hbCtx, hbCancel := context.WithTimeout(context.Background(), recordTimeout)
				alive, err := p.service.Heartbeat(hbCtx, job.ID, attempt, p.leaseDuration)
				hbCancel()
				if err != nil {
					log.Printf("Heartbeat for job %s failed: %v", job.ID, err)
					continue
				}
				if !alive {
					lost.Store(true)
					cancel()
					return
				}
			}
		}
	}()

	started := time.Now()
	execErr := p.run(ctx, job)
	duration := time.Since(started)
	close(heartbeatDone)
	<-heartbeatStopped
	p.metrics.JobDuration.Observe(duration.Seconds())

	if lost.Load() {
		log.Printf("Worker %d: job %s was cancelled or reassigned, result discarded", workerID, job.ID)
		return
	}

	// The outcome gets its own context. The job's context may be the very
	// thing that just expired.
	recordCtx, cancelRecord := context.WithTimeout(context.Background(), recordTimeout)
	defer cancelRecord()

	if execErr == nil {
		if err := p.service.CompleteJob(recordCtx, job.ID, attempt); err != nil {
			log.Printf("Failed to record success of job %s: %v", job.ID, err)
			return
		}
		log.Printf("Worker %d: job %s succeeded in %v", workerID, job.ID, duration)
		p.metrics.JobsSucceeded.Inc()
		return
	}

	log.Printf("Worker %d: job %s failed after %v: %v", workerID, job.ID, duration, execErr)
	var permErr *executor.PermanentError
	next, err := p.service.FailJob(recordCtx, job.ID, attempt, execErr, !errors.As(execErr, &permErr))
	if err != nil {
		log.Printf("Failed to record failure of job %s: %v", job.ID, err)
		return
	}
	if next == state.FAILED {
		p.metrics.JobsFailed.Inc()
	}
}

// run calls the executor, turning a panic into a permanent failure.
func (p *WorkerPool) run(ctx context.Context, job *model.Job) (err error) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("PANIC during job %s: %v", job.ID, r)
			err = executor.NewPermanentError(fmt.Errorf("panic: %v", r))
		}
	}()
	exec, err := p.executors.Get(job.Type)
	if err != nil {
		return executor.NewPermanentError(err)
	}
	return exec.Execute(ctx, job.Payload)
}
