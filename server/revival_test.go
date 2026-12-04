package server

import "testing"

func TestRevivalBlocked(t *testing.T) {
	if err := revivalBlocked("running", true, false, false); err == nil {
		t.Fatal("a settling task was admitted")
	}
	if err := revivalBlocked("timeout", false, true, false); err == nil {
		t.Fatal("an agent revived a timed-out task")
	}
	if err := revivalBlocked("timeout", false, false, false); err != nil {
		t.Fatalf("operator revive of a timed-out task: %v", err)
	}
	if err := revivalBlocked("done", false, false, true); err == nil {
		t.Fatal("a budget-exhausted task was admitted")
	}
	if err := revivalBlocked("running", false, true, false); err != nil {
		t.Fatalf("agent wake of a running task: %v", err)
	}
	if err := revivalBlocked("timeout", true, false, false); err != nil {
		t.Fatalf("settling flag on an already terminal task blocked the operator: %v", err)
	}
}
