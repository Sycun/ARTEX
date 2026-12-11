package server

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

type fakeExecutionDB struct {
	mu       sync.Mutex
	claims   int
	paused   []int64
	canceled []int64
	heart    []string
	revoked  bool
	finishes []string
}

func (f *fakeExecutionDB) ClaimExecutionJob(ctx context.Context, workerID, zone string, leaseTTL time.Duration) (*db.ExecutionJob, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.claims++
	if f.claims > 1 {
		return nil, nil
	}
	return &db.ExecutionJob{ID: 9, TaskID: 42, Zone: zone, Status: "running", Attempt: 1, LeaseOwner: workerID}, nil
}

func (f *fakeExecutionDB) OwnsExecutionJobAttempt(ctx context.Context, _ int64, _ string, _ int) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.revoked, nil
}

func (f *fakeExecutionDB) RenewExecutionJobAttempt(context.Context, int64, string, int, time.Duration) error {
	return nil
}

func (f *fakeExecutionDB) FinishExecutionJobAttempt(_ context.Context, id int64, _ string, _ int, status, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.revoked {
		return db.ErrExecutionLeaseLost
	}
	f.finishes = append(f.finishes, status)
	switch status {
	case "paused":
		f.paused = append(f.paused, 42)
	case "canceled":
		f.canceled = append(f.canceled, 42)
	}
	return nil
}

func (f *fakeExecutionDB) UpsertWorkerHeartbeat(_ context.Context, node db.WorkerNode) error {
	f.mu.Lock()
	f.heart = append(f.heart, node.Status)
	f.mu.Unlock()
	return nil
}

func TestWorkerRunnerControlCancelsInflight(t *testing.T) {
	for _, kind := range []ControlEventKind{ControlTaskPause, ControlTaskCancel} {
		t.Run(string(kind), func(t *testing.T) {
			store := &fakeExecutionDB{}
			bus := &MemoryBus{}
			started := make(chan struct{})
			finished := make(chan struct{})
			runner := &WorkerRunner{
				db:             store,
				bus:            bus,
				id:             "worker-a",
				zone:           "default",
				concurrency:    1,
				leaseTTL:       30 * time.Second,
				heartbeatEvery: time.Hour,
				claimWait:      10 * time.Millisecond,
				exec: func(ctx context.Context, job db.ExecutionJob) error {
					close(started)
					<-ctx.Done()
					close(finished)
					return ctx.Err()
				},
			}
			stop, cancel := context.WithCancel(context.Background())
			defer cancel()
			errCh := make(chan error, 1)
			go func() { errCh <- runner.Run(stop) }()

			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("job did not start")
			}
			if err := bus.PublishControl(ControlEvent{Kind: kind, TaskID: "99"}); err != nil {
				t.Fatal(err)
			}
			select {
			case <-finished:
				t.Fatal("unrelated task control canceled the job")
			case <-time.After(40 * time.Millisecond):
			}
			if err := bus.PublishControl(ControlEvent{Kind: kind, TaskID: "42", JobID: 9, Attempt: 1}); err != nil {
				t.Fatal(err)
			}
			select {
			case <-finished:
			case <-time.After(2 * time.Second):
				t.Fatal("in-flight job was not canceled")
			}
			cancel()
			select {
			case err := <-errCh:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("runner did not stop after the claim loop closed")
			}
			store.mu.Lock()
			defer store.mu.Unlock()
			switch kind {
			case ControlTaskPause:
				if len(store.paused) != 1 || store.paused[0] != 42 || len(store.canceled) != 0 {
					t.Fatalf("paused=%v canceled=%v", store.paused, store.canceled)
				}
			case ControlTaskCancel:
				if len(store.canceled) != 1 || store.canceled[0] != 42 || len(store.paused) != 0 {
					t.Fatalf("paused=%v canceled=%v", store.paused, store.canceled)
				}
			}
		})
	}
}

func newControlTestRunner(store *fakeExecutionDB) *WorkerRunner {
	return &WorkerRunner{db: store, id: "worker-b", leaseTTL: 30 * time.Second,
		inflight: map[string]*runningJob{}, pending: map[string]ControlEvent{},
		exec: func(ctx context.Context, _ db.ExecutionJob) error { return ctx.Err() }}
}

func TestWorkerRunnerResumeDoesNotReplayPriorStop(t *testing.T) {
	for _, kind := range []ControlEventKind{ControlTaskPause, ControlTaskCancel, ControlTaskDelete} {
		t.Run(string(kind), func(t *testing.T) {
			for _, resumeFirst := range []bool{false, true} {
				store := &fakeExecutionDB{}
				runner := newControlTestRunner(store)
				stop := ControlEvent{Kind: kind, TaskID: "42", JobID: 9, Attempt: 1}
				resume := ControlEvent{Kind: ControlTaskResume, TaskID: "42", JobID: 9, Attempt: 1}
				if resumeFirst {
					runner.onControl(resume)
					runner.onControl(stop)
				} else {
					runner.onControl(stop)
					runner.onControl(resume)
				}
				called := false
				runner.exec = func(ctx context.Context, _ db.ExecutionJob) error {
					called = true
					if ctx.Err() != nil {
						t.Fatalf("new attempt canceled by stale control: %v", ctx.Err())
					}
					return nil
				}
				if err := runner.runOne(db.ExecutionJob{ID: 9, TaskID: 42, Attempt: 2}); err != nil {
					t.Fatal(err)
				}
				if !called || len(store.paused) != 0 || len(store.canceled) != 0 || len(store.finishes) != 1 || store.finishes[0] != "done" {
					t.Fatalf("called=%t paused=%v canceled=%v finishes=%v", called, store.paused, store.canceled, store.finishes)
				}
			}
		})
	}
}

func TestWorkerRunnerControlsMatchClaimedGeneration(t *testing.T) {
	store := &fakeExecutionDB{}
	runner := newControlTestRunner(store)
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	runner.track(db.ExecutionJob{ID: 10, TaskID: 42, Attempt: 2}, cancel)
	for _, event := range []ControlEvent{
		{Kind: ControlTaskPause, TaskID: "42", JobID: 9, Attempt: 2},
		{Kind: ControlTaskPause, TaskID: "42", JobID: 10, Attempt: 1},
		{Kind: ControlTaskPause, TaskID: "42"},
	} {
		runner.onControl(event)
		if ctx.Err() != nil {
			t.Fatalf("unrelated or stale event canceled current lease: %+v", event)
		}
	}
	runner.onControl(ControlEvent{Kind: ControlTaskPause, TaskID: "42", JobID: 10, Attempt: 2})
	if ctx.Err() == nil || runner.outcome("42") != ControlTaskPause {
		t.Fatal("matching event did not cancel current attempt")
	}
}

func TestWorkerRunnerLegacyStopOnlyHonorsRevokedLease(t *testing.T) {
	store := &fakeExecutionDB{revoked: true}
	runner := newControlTestRunner(store)
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	runner.track(db.ExecutionJob{ID: 9, TaskID: 42, Attempt: 1}, cancel)
	runner.onControl(ControlEvent{Kind: ControlTaskPause, TaskID: "42"})
	if ctx.Err() == nil {
		t.Fatal("legacy API pause did not cancel revoked lease")
	}
}

func TestWorkerRunnerDoesNotExecuteRevokedClaim(t *testing.T) {
	store := &fakeExecutionDB{revoked: true}
	runner := newControlTestRunner(store)
	runner.exec = func(context.Context, db.ExecutionJob) error {
		t.Fatal("revoked claim executed")
		return errors.New("unreachable")
	}
	if err := runner.runOne(db.ExecutionJob{ID: 9, TaskID: 42, Attempt: 1}); err != nil {
		t.Fatal(err)
	}
	if len(store.finishes) > 0 {
		t.Fatal("revoked claim changed job state")
	}
}

func TestWorkerRunnerWaitsForPreviousTaskAttemptToDrain(t *testing.T) {
	store := &fakeExecutionDB{}
	runner := newControlTestRunner(store)
	firstStarted := make(chan struct{})
	firstDraining := make(chan struct{})
	allowDrain := make(chan struct{})
	secondStarted := make(chan struct{})
	runner.exec = func(ctx context.Context, job db.ExecutionJob) error {
		if job.Attempt == 1 {
			close(firstStarted)
			<-ctx.Done()
			close(firstDraining)
			<-allowDrain // Models StopTask and process teardown still in progress.
			return ctx.Err()
		}
		close(secondStarted)
		return nil
	}
	firstDone, secondDone := make(chan error, 1), make(chan error, 1)
	go func() { firstDone <- runner.runOne(db.ExecutionJob{ID: 9, TaskID: 42, Attempt: 1}) }()
	<-firstStarted
	runner.onControl(ControlEvent{Kind: ControlTaskPause, TaskID: "42", JobID: 9, Attempt: 1})
	<-firstDraining
	runner.onControl(ControlEvent{Kind: ControlTaskResume, TaskID: "42", JobID: 9, Attempt: 1})
	go func() { secondDone <- runner.runOne(db.ExecutionJob{ID: 9, TaskID: 42, Attempt: 2}) }()
	select {
	case <-secondStarted:
		t.Fatal("resumed task overlapped the previous runtime's teardown")
	case <-time.After(40 * time.Millisecond):
	}
	close(allowDrain)
	for _, done := range []chan error{firstDone, secondDone} {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("task attempts did not drain")
		}
	}
}

func TestWorkerRunnerOldUntrackKeepsSuccessor(t *testing.T) {
	runner := newControlTestRunner(&fakeExecutionDB{})
	_, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	runner.track(db.ExecutionJob{ID: 9, TaskID: 42, Attempt: 2}, cancel)
	runner.untrack(db.ExecutionJob{ID: 9, TaskID: 42, Attempt: 1})
	if current := runner.inflight["42"]; current == nil || current.job.Attempt != 2 {
		t.Fatal("old attempt removed successor tracking")
	}
}
