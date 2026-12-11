package server

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestTaskArchiveStagingStopsMutatingAfterOwnershipLoss(t *testing.T) {
	data := t.TempDir()
	writeTestFile(t, filepath.Join(data, "tasks", "42", "note.txt"), "original")
	writeTestFile(t, filepath.Join(data, "transcripts", "exp7-main.jsonl"), "history")
	staged := filepath.Join(taskArchiveRoot(data), ".staging", "9", "payload", "files", "tasks", "42", "note.txt")
	lost := false
	check := func() error {
		if lost {
			return errTaskArchiveLeadershipLost
		}
		if _, err := os.Stat(staged); err == nil {
			// The owner changes between the first and second recorded rename.
			writeTestFile(t, staged, "successor staged file")
			lost = true
			return errTaskArchiveLeadershipLost
		}
		return nil
	}
	if _, err := stageTaskArchiveFilesOwned(data, 9, "42", 7, check); !errors.Is(err, errTaskArchiveLeadershipLost) {
		t.Fatalf("lost owner staging returned %v", err)
	}
	if data, err := os.ReadFile(staged); err != nil || string(data) != "successor staged file" {
		t.Fatalf("old owner rolled back successor staging: %q err=%v", data, err)
	}
	if _, err := os.Stat(filepath.Join(data, "tasks", "42")); !os.IsNotExist(err) {
		t.Fatalf("old owner moved staging back into the hot workspace: %v", err)
	}
}

func TestTaskArchiveInstallStopsMutatingAfterOwnershipLoss(t *testing.T) {
	data, extracted := t.TempDir(), t.TempDir()
	writeTestFile(t, filepath.Join(extracted, "files", "tasks", "42", "note.txt"), "original")
	writeTestFile(t, filepath.Join(extracted, "files", "transcripts", "exp7-main.jsonl"), "history")
	installed := filepath.Join(data, "tasks", "42", "note.txt")
	lost := false
	check := func() error {
		if lost {
			return errTaskArchiveLeadershipLost
		}
		if _, err := os.Stat(installed); err == nil {
			writeTestFile(t, installed, "successor installed file")
			lost = true
			return errTaskArchiveLeadershipLost
		}
		return nil
	}
	if _, err := installTaskArchiveFilesOwned(data, extracted, "42", 9, check); !errors.Is(err, errTaskArchiveLeadershipLost) {
		t.Fatalf("lost owner install returned %v", err)
	}
	if body, err := os.ReadFile(installed); err != nil || string(body) != "successor installed file" {
		t.Fatalf("old owner moved successor files back into extraction: %q err=%v", body, err)
	}
}
