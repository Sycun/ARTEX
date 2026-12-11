package server

import (
	"context"
	"testing"

	"github.com/Autumn-27/artex/sandbox"
)

func TestExecutionAttemptLocalDrainPreservesSharedSandbox(t *testing.T) {
	for _, local := range []bool{true, false} {
		name := "explicit_task_stop"
		if local {
			name = "attempt_local_drain"
		}
		t.Run(name, func(t *testing.T) {
			runner := &stubSandboxClient{}
			e := NewEngine(nil)
			e.SetSandbox(runner, sandbox.ModeRequired, t.TempDir())
			const taskID = "42"
			rt := e.registerTaskRoutines(context.Background(), taskID, 1)
			e.started.Store(taskID, true)
			stopped := make(chan struct{})
			runTaskRoutine(rt, func(ctx context.Context) {
				<-ctx.Done()
				close(stopped)
			})
			if local {
				e.StopTaskLocal(taskID)
			} else {
				e.StopTask(taskID)
			}
			select {
			case <-stopped:
			default:
				t.Fatal("local runtime was not drained")
			}
			if e.Started(taskID) || e.IsDeleting(taskID) {
				t.Fatal("local task state survived cleanup")
			}
			runner.mu.Lock()
			kills := len(runner.kills)
			runner.mu.Unlock()
			want := 1
			if local {
				want = 0
			}
			if kills != want {
				t.Fatalf("task-wide sandbox kills=%d, want %d", kills, want)
			}
		})
	}
}
