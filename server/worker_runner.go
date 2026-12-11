package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Autumn-27/artex/db"
)

const (
	executionLeaseTTL    = 30 * time.Second
	workerHeartbeatEvery = 5 * time.Second
	workerStaleAfter     = 20 * time.Second
	workerClaimWait      = 200 * time.Millisecond
)

var errTaskPaused = errors.New("task paused")

type executionDB interface {
	ClaimExecutionJob(ctx context.Context, workerID, zone string, leaseTTL time.Duration) (*db.ExecutionJob, error)
	OwnsExecutionJobAttempt(ctx context.Context, id int64, workerID string, attempt int) (bool, error)
	RenewExecutionJobAttempt(ctx context.Context, id int64, workerID string, attempt int, leaseTTL time.Duration) error
	FinishExecutionJobAttempt(ctx context.Context, id int64, workerID string, attempt int, status, lastError string) error
	UpsertWorkerHeartbeat(ctx context.Context, node db.WorkerNode) error
}

// WorkerRunner claims execution jobs and drives them until the stop context
// closes. In-flight jobs keep running after stop so the process can drain.
type WorkerRunner struct {
	db             executionDB
	bus            EventBus
	id             string
	zone           string
	concurrency    int
	leaseTTL       time.Duration
	heartbeatEvery time.Duration
	claimWait      time.Duration
	exec           func(context.Context, db.ExecutionJob) error
	batches        *BatchRunner

	active   atomic.Int32
	draining atomic.Bool
	started  time.Time

	mu       sync.Mutex
	inflight map[string]*runningJob
	pending  map[string]ControlEvent
	runs     map[string]chan struct{}
}

type runningJob struct {
	job    db.ExecutionJob
	cancel context.CancelCauseFunc
	kind   ControlEventKind
}

func (s *Server) RunWorker(stop context.Context) error {
	if s.mode != ModeWorker {
		return fmt.Errorf("server mode %q cannot run the worker loop", s.mode)
	}
	if s.m == nil || s.m.pg == nil {
		return fmt.Errorf("worker requires postgres")
	}
	if s.workerID == "" {
		return fmt.Errorf("worker id is empty")
	}
	zone := s.workerZone
	if zone == "" {
		zone = db.ExecutionZoneName
	}
	n := s.workerConcurrency
	if n < 1 {
		n = 4
	}
	runner := &WorkerRunner{
		db:             s.m.pg,
		bus:            s.EventBus(),
		id:             s.workerID,
		zone:           zone,
		concurrency:    n,
		leaseTTL:       executionLeaseTTL,
		heartbeatEvery: workerHeartbeatEvery,
		claimWait:      workerClaimWait,
		exec:           s.executeClaimedJob,
		batches: &BatchRunner{
			db:       s.m.pg,
			id:       s.workerID,
			zone:     zone,
			leaseTTL: executionLeaseTTL,
			exec:     s.executeBatchShard,
		},
	}
	return runner.Run(stop)
}

func (s *Server) executeClaimedJob(ctx context.Context, job db.ExecutionJob) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	task, err := s.m.EnsureTask(job.TaskID)
	if err != nil {
		return err
	}
	mode := "resume"
	snap := task.lifecycleSnapshot()
	if snap.QueueMode == "bootstrap" && snap.FirstRunAt == 0 {
		mode = "bootstrap"
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.runAdmittedTask(task, mode)
	err = waitTaskExecution(ctx, task)
	// The job may have been reassigned to a different worker. A task-ID-wide
	// sandbox kill would also stop that successor; drain only our local runtime.
	s.engine.StopTaskLocal(task.ID)
	return err
}

func waitTaskExecution(ctx context.Context, task *Task) error {
	tick := time.NewTicker(300 * time.Millisecond)
	defer tick.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		state := task.lifecycleSnapshot()
		switch {
		case isTerminalStatus(state.Status):
			return nil
		case state.Paused:
			return errTaskPaused
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

func (w *WorkerRunner) Run(stop context.Context) error {
	if w.db == nil || w.bus == nil || w.exec == nil {
		return fmt.Errorf("worker runner is incomplete")
	}
	if w.concurrency < 1 {
		w.concurrency = 1
	}
	if w.leaseTTL <= 0 {
		w.leaseTTL = executionLeaseTTL
	}
	if w.heartbeatEvery <= 0 {
		w.heartbeatEvery = workerHeartbeatEvery
	}
	if w.claimWait <= 0 {
		w.claimWait = workerClaimWait
	}
	if w.zone == "" {
		w.zone = db.ExecutionZoneName
	}
	w.started = time.Now()
	w.inflight = map[string]*runningJob{}
	w.pending = map[string]ControlEvent{}

	life, cancelLife := context.WithCancel(context.Background())
	defer cancelLife()
	if err := w.beat(life); err != nil {
		return err
	}
	heartErr := make(chan error, 1)
	go w.heartbeat(life, heartErr)

	events, unsub := w.bus.SubscribeControl()
	defer unsub()
	go func() {
		for {
			select {
			case <-life.Done():
				return
			case event, ok := <-events:
				if !ok {
					return
				}
				w.onControl(event)
			}
		}
	}()

	claimErr := w.claimLoop(stop, heartErr)
	w.draining.Store(true)
	_ = w.beat(context.Background())
	w.waitIdle()
	cancelLife()
	return claimErr
}

func (w *WorkerRunner) heartbeat(ctx context.Context, heartErr chan<- error) {
	tick := time.NewTicker(w.heartbeatEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if err := w.beat(ctx); err != nil && ctx.Err() == nil {
				heartErr <- err
				return
			}
		}
	}
}

func (w *WorkerRunner) beat(ctx context.Context) error {
	status := "online"
	if w.draining.Load() {
		status = "draining"
	}
	return w.db.UpsertWorkerHeartbeat(ctx, db.WorkerNode{
		ID:          w.id,
		Zone:        w.zone,
		Concurrency: w.concurrency,
		ActiveJobs:  int(w.active.Load()),
		Status:      status,
		StartedAt:   w.started,
	})
}

func (w *WorkerRunner) claimLoop(stop context.Context, heartErr <-chan error) error {
	slots := make(chan struct{}, w.concurrency)
	var wg sync.WaitGroup
	defer func() {
		w.draining.Store(true)
		wg.Wait()
	}()
	for {
		select {
		case <-stop.Done():
			return nil
		case err := <-heartErr:
			return err
		case slots <- struct{}{}:
		}
		job, err := w.db.ClaimExecutionJob(stop, w.id, w.zone, w.leaseTTL)
		if err != nil {
			<-slots
			if stop.Err() != nil {
				return nil
			}
			return err
		}
		if job == nil {
			if w.batches != nil {
				shard, err := w.batches.db.ClaimBatchShard(stop, w.id, w.zone, w.leaseTTL)
				if err != nil {
					<-slots
					if stop.Err() != nil {
						return nil
					}
					return err
				}
				if shard != nil {
					wg.Add(1)
					w.active.Add(1)
					go func(shard db.BatchShard) {
						defer wg.Done()
						defer w.active.Add(-1)
						defer func() { <-slots }()
						if err := w.batches.finish(shard); err != nil {
							log.Printf("[batch] shard %d batch %s: %v", shard.ID, shard.BatchID, err)
						}
					}(*shard)
					continue
				}
			}
			<-slots
			if !waitClaim(stop, w.claimWait) {
				return nil
			}
			continue
		}
		wg.Add(1)
		w.active.Add(1)
		go func(job db.ExecutionJob) {
			defer wg.Done()
			defer w.active.Add(-1)
			defer func() { <-slots }()
			if err := w.runOne(job); err != nil {
				log.Printf("[worker] job %d task %d: %v", job.ID, job.TaskID, err)
			}
		}(*job)
	}
}

func waitClaim(stop context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-stop.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (w *WorkerRunner) waitIdle() {
	for {
		if w.active.Load() == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (w *WorkerRunner) runOne(job db.ExecutionJob) error {
	taskID := strconv.FormatInt(job.TaskID, 10)
	jobCtx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	renewCtx, stopRenew := context.WithCancel(jobCtx)
	defer stopRenew()
	go w.renew(renewCtx, job, cancel)
	// Resume may be claimed while this process is still draining the prior
	// attempt. Keep the new lease alive, but do not share the task runtime until
	// the old executor (including StopTask) has returned.
	release, err := w.acquireTaskRun(jobCtx, taskID)
	if err != nil {
		return nil
	}
	defer release()
	w.track(job, cancel)
	defer w.untrack(job)

	// The durable state may have changed between claim and track. Do not start
	// an attempt whose lease was paused, canceled or reassigned in that window.
	owned, err := w.db.OwnsExecutionJobAttempt(jobCtx, job.ID, w.id, job.Attempt)
	if err != nil {
		if jobCtx.Err() != nil {
			return nil
		}
		return err
	}
	if !owned {
		return nil
	}

	err = w.exec(jobCtx, job)
	kind := w.outcome(taskID)
	status := "done"
	switch kind {
	case ControlTaskPause:
		status = "paused"
	case ControlTaskCancel, ControlTaskDelete:
		status = "canceled"
	default:
		if errors.Is(err, errTaskPaused) {
			status = "paused"
		} else if errors.Is(err, db.ErrExecutionLeaseLost) || errors.Is(context.Cause(jobCtx), db.ErrExecutionLeaseLost) {
			return nil
		} else if err != nil {
			status = "failed"
		}
	}
	lastError := ""
	if err != nil && status == "failed" {
		lastError = err.Error()
	}
	// A control request can already have paused and requeued this same job.
	// Fence every outcome by the claimed attempt as well as the owner so an old
	// run cannot park or finish its successor, including on the same worker ID.
	if finishErr := w.db.FinishExecutionJobAttempt(context.Background(), job.ID, w.id, job.Attempt, status, lastError); finishErr != nil {
		if errors.Is(finishErr, db.ErrExecutionLeaseLost) {
			return nil
		}
		return finishErr
	}
	if status == "failed" {
		return err
	}
	return nil
}

func (w *WorkerRunner) renew(ctx context.Context, job db.ExecutionJob, cancel context.CancelCauseFunc) {
	every := w.leaseTTL / 3
	if every < time.Second {
		every = time.Second
	}
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if err := w.db.RenewExecutionJobAttempt(ctx, job.ID, w.id, job.Attempt, w.leaseTTL); err != nil {
				cancel(err)
				return
			}
		}
	}
}

// versionedControl restricts stop events to the exact execution attempt that
// the API changed. Events from older servers have neither field.
func versionedControl(event ControlEvent) bool { return event.JobID > 0 && event.Attempt > 0 }

func controlMatchesJob(event ControlEvent, job db.ExecutionJob) bool {
	return versionedControl(event) && event.JobID == job.ID && event.Attempt == job.Attempt
}

func (w *WorkerRunner) onControl(event ControlEvent) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if event.Kind == ControlTaskResume {
		// Resume never revives an already-canceled context. It only removes a
		// stop cached before tracking; its successor is a new leased attempt.
		if pending, ok := w.pending[event.TaskID]; ok && (!versionedControl(event) ||
			pending.JobID < event.JobID || pending.JobID == event.JobID && pending.Attempt <= event.Attempt) {
			delete(w.pending, event.TaskID)
		}
		return
	}
	switch event.Kind {
	case ControlTaskPause, ControlTaskCancel, ControlTaskDelete:
	default:
		return
	}
	running := w.inflight[event.TaskID]
	if running == nil {
		// Unversioned best-effort notifications are never allowed to affect a
		// future run. Its durable lease check closes the pre-track race.
		if versionedControl(event) {
			if pending, ok := w.pending[event.TaskID]; !ok || pending.JobID < event.JobID ||
				pending.JobID == event.JobID && pending.Attempt <= event.Attempt {
				w.pending[event.TaskID] = event
			}
		}
		return
	}
	if versionedControl(event) {
		if !controlMatchesJob(event, running.job) {
			return
		}
	} else {
		// During rolling upgrades an old server may send an unversioned stop.
		// Only honor it after its durable pause/cancel has revoked our lease;
		// an old notification cannot stop a currently owned new attempt.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		owned, err := w.db.OwnsExecutionJobAttempt(ctx, running.job.ID, w.id, running.job.Attempt)
		cancel()
		if err != nil || owned {
			return
		}
	}
	running.kind = event.Kind
	running.cancel(errors.New(string(event.Kind)))
}

func (w *WorkerRunner) track(job db.ExecutionJob, cancel context.CancelCauseFunc) {
	w.mu.Lock()
	defer w.mu.Unlock()
	taskID := strconv.FormatInt(job.TaskID, 10)
	running := &runningJob{job: job, cancel: cancel}
	if pending, ok := w.pending[taskID]; ok {
		delete(w.pending, taskID)
		if controlMatchesJob(pending, job) {
			running.kind = pending.Kind
			cancel(errors.New(string(pending.Kind)))
		}
	}
	w.inflight[taskID] = running
}

func (w *WorkerRunner) untrack(job db.ExecutionJob) {
	w.mu.Lock()
	taskID := strconv.FormatInt(job.TaskID, 10)
	if running := w.inflight[taskID]; running != nil && running.job.ID == job.ID && running.job.Attempt == job.Attempt {
		delete(w.inflight, taskID)
	}
	w.mu.Unlock()
}

func (w *WorkerRunner) acquireTaskRun(ctx context.Context, taskID string) (func(), error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		w.mu.Lock()
		if w.runs == nil {
			w.runs = map[string]chan struct{}{}
		}
		prior := w.runs[taskID]
		if prior == nil {
			done := make(chan struct{})
			w.runs[taskID] = done
			w.mu.Unlock()
			return sync.OnceFunc(func() {
				w.mu.Lock()
				delete(w.runs, taskID)
				close(done)
				w.mu.Unlock()
			}), nil
		}
		w.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-prior:
		}
	}
}

func (w *WorkerRunner) outcome(taskID string) ControlEventKind {
	w.mu.Lock()
	defer w.mu.Unlock()
	if running := w.inflight[taskID]; running != nil {
		return running.kind
	}
	return ""
}
