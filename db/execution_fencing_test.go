package db

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestExecutionAttemptFencesResumedJob(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		SkipPGUnavailable(t, err)
	}
	defer d.Close()
	task, err := d.CreateTask("execution fencing", "local state fixture", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer d.DeleteTask(task.ID)
	zone := fmt.Sprintf("fence_%d", task.ID)
	if _, err := d.EnqueueExecutionJob(t.Context(), task.ID, "", zone); err != nil {
		t.Fatal(err)
	}
	first, err := d.ClaimExecutionJob(t.Context(), "same-worker", zone, time.Minute)
	if err != nil || first == nil {
		t.Fatalf("first claim=%+v err=%v", first, err)
	}
	controlled, err := d.ControlExecutionJobByTask(t.Context(), task.ID, "paused")
	if err != nil || controlled.ID != first.ID || controlled.Attempt != first.Attempt {
		t.Fatalf("controlled generation=%+v err=%v", controlled, err)
	}
	if _, err := d.EnqueueExecutionJob(t.Context(), task.ID, "", zone); err != nil {
		t.Fatal(err)
	}
	second, err := d.ClaimExecutionJob(t.Context(), "same-worker", zone, time.Minute)
	if err != nil || second == nil || second.ID != first.ID || second.Attempt <= first.Attempt {
		t.Fatalf("resumed claim=%+v err=%v", second, err)
	}
	for _, status := range []string{"paused", "canceled", "done", "failed"} {
		if err := d.FinishExecutionJobAttempt(t.Context(), first.ID, "same-worker", first.Attempt, status, "stale outcome"); !errors.Is(err, ErrExecutionLeaseLost) {
			t.Fatalf("old attempt %s returned %v", status, err)
		}
	}
	if err := d.RenewExecutionJobAttempt(t.Context(), first.ID, "same-worker", first.Attempt, time.Minute); !errors.Is(err, ErrExecutionLeaseLost) {
		t.Fatalf("old attempt renewed successor: %v", err)
	}
	current, err := d.ExecutionJobForTask(t.Context(), task.ID)
	if err != nil || current.Attempt != second.Attempt || current.Status != "running" || current.LastError != "" {
		t.Fatalf("successor changed by stale outcome: %+v err=%v", current, err)
	}
	if err := d.FinishExecutionJobAttempt(t.Context(), second.ID, "same-worker", second.Attempt, "done", ""); err != nil {
		t.Fatalf("current owner could not finish: %v", err)
	}
}
