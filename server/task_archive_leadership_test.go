package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

func TestTaskArchiveFollowerPreservesActiveJob(t *testing.T) {
	skipWithoutDSN(t)
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	task, err := m.pg.CreateTask("archive leadership fixture", "state only", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer m.pg.DeleteTask(task.ID)
	defer m.pg.Exec(`DELETE FROM task_archives WHERE task_id=$1`, task.ID)
	if err := m.pg.SetPaused(task.ID, true); err != nil {
		t.Fatal(err)
	}
	queued, err := m.pg.QueueTaskArchive(task.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{db.Archiving, db.Restoring, db.Deleting} {
		t.Run(state, func(t *testing.T) {
			conn, err := tryTaskArchiveLock(t.Context(), m.pg.DB)
			if err != nil || conn == nil {
				t.Fatalf("leader lock=%v err=%v", conn, err)
			}
			guard := newTaskArchiveGuard(t.Context(), conn)
			defer guard.Close()
			if _, err := m.pg.Exec(`UPDATE task_archives SET state=$2 WHERE id=$1`, queued.ID, state); err != nil {
				t.Fatal(err)
			}
			follower := &Server{ctx: t.Context(), m: m}
			if err := follower.runOneTaskArchiveJob(); err != nil {
				t.Fatal(err)
			}
			current, err := m.pg.GetTaskArchive(queued.ID)
			if err != nil || current.State != state {
				t.Fatalf("follower changed active owner: %+v err=%v", current, err)
			}
		})
	}
	// The first successor after ownership is released can recover the orphan.
	conn, err := tryTaskArchiveLock(t.Context(), m.pg.DB)
	if err != nil || conn == nil {
		t.Fatalf("successor lock=%v err=%v", conn, err)
	}
	guard := newTaskArchiveGuard(t.Context(), conn)
	defer guard.Close()
	if err := m.pg.RecoverTaskArchiveJobsOnConnection(t.Context(), conn); err != nil {
		t.Fatal(err)
	}
	current, err := m.pg.GetTaskArchive(queued.ID)
	if err != nil || current.State != db.DeleteQueued {
		t.Fatalf("orphan was not recovered after owner exit: %+v err=%v", current, err)
	}
}

func TestTaskArchiveLeadershipLossCancelsExecutor(t *testing.T) {
	skipWithoutDSN(t)
	dsn, _, _ := db.DSN()
	pg, err := db.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pg.Close()
	conn, err := tryTaskArchiveLock(t.Context(), pg.DB)
	if err != nil || conn == nil {
		t.Fatalf("leader lock=%v err=%v", conn, err)
	}
	guard := newTaskArchiveGuard(t.Context(), conn)
	defer guard.Close()
	var pid int
	if err := conn.QueryRowContext(t.Context(), `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.ExecContext(t.Context(), `SELECT pg_terminate_backend($1)`, pid); err != nil {
		t.Fatal(err)
	}
	select {
	case <-guard.ctx.Done():
		if !errors.Is(context.Cause(guard.ctx), errTaskArchiveLeadershipLost) {
			t.Fatalf("lost connection cause=%v", context.Cause(guard.ctx))
		}
	case <-time.After(4 * time.Second):
		t.Fatal("disconnected archive owner was not canceled")
	}
	if guard.Check() == nil {
		t.Fatal("disconnected owner still passed finalization check")
	}
}

func TestTaskArchiveLostOwnerLeavesSuccessorFilesUntouched(t *testing.T) {
	skipWithoutDSN(t)
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	s := &Server{ctx: t.Context(), m: m, engine: NewEngine(m)}
	task, err := m.CreateTask("archive ownership file fixture", "local files only", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	taskID := mustTaskID(t, task.ID)
	defer m.pg.DeleteTask(taskID)
	defer m.pg.Exec(`DELETE FROM task_archives WHERE task_id=$1`, taskID)
	if err := m.SetTaskPaused(task.ID, true); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(m.dir, "tasks", task.ID, "note.txt")
	writeTestFile(t, path, "original hot file")
	queued, err := m.pg.QueueTaskArchive(taskID)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := tryTaskArchiveLock(t.Context(), m.pg.DB)
	if err != nil || conn == nil {
		t.Fatalf("leader lock=%v err=%v", conn, err)
	}
	guard := newTaskArchiveGuard(t.Context(), conn)
	defer guard.Close()
	var pid int
	if err := conn.QueryRowContext(t.Context(), `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	job, err := m.pg.ClaimTaskArchiveJob(t.Context())
	if err != nil || job == nil || job.ID != queued.ID {
		t.Fatalf("claim=%+v err=%v", job, err)
	}
	blocked, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	taskArchiveBeforeOpenHook = func(name string) {
		if name == "files/tasks/"+strconv.FormatInt(taskID, 10)+"/note.txt" {
			close(blocked)
			<-release
		}
	}
	executor := &taskArchiveExecutor{Server: s, ctx: guard.ctx, check: guard.Check, leadership: conn}
	done := make(chan error, 1)
	workerDone := make(chan struct{})
	go func() { defer close(workerDone); done <- executor.runClaimedTaskArchiveJob(job) }()
	defer func() {
		unblock()
		select {
		case <-workerDone:
		case <-time.After(5 * time.Second):
			t.Error("old archive executor did not drain at teardown")
		}
		taskArchiveBeforeOpenHook = nil
	}()
	select {
	case <-blocked:
	case err := <-done:
		t.Fatalf("archive finished before file pause: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("archive did not reach file pause")
	}
	if _, err := m.pg.ExecContext(t.Context(), `SELECT pg_terminate_backend($1)`, pid); err != nil {
		t.Fatal(err)
	}
	// A new owner recovers the old journal while the original packer is blocked.
	if err := s.runOneTaskArchiveJob(); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, path, "successor file")
	unblock()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("disconnected owner committed an archive")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("old owner did not stop after file I/O resumed")
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "successor file" {
		t.Fatalf("old owner changed successor workspace: %q err=%v", data, err)
	}
}
