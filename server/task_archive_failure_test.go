package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	pgdb "github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/enterprise"
	"github.com/Autumn-27/artex/sandbox"
)

type archiveCleanupClient struct {
	stubSandboxClient
	err error
}

func (c *archiveCleanupClient) Delete(ctx context.Context, id string) (sandbox.DeleteResponse, error) {
	if c.err != nil {
		return sandbox.DeleteResponse{}, c.err
	}
	return c.stubSandboxClient.Delete(ctx, id)
}

func TestEnterpriseArchiveFailurePreservesTask(t *testing.T) {
	skipWithoutDSN(t)
	var mu sync.Mutex
	objects := map[string][]byte{}
	var gets, deletes int
	corrupt := true
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case "PUT":
			data, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}
			if corrupt && len(data) > 0 {
				data[0] ^= 1
			}
			objects[r.URL.Path] = data
		case "GET":
			gets++
			data, ok := objects[r.URL.Path]
			if !ok {
				w.WriteHeader(404)
				return
			}
			_, _ = w.Write(data)
		case "DELETE":
			deletes++
			delete(objects, r.URL.Path)
		default:
			w.WriteHeader(405)
		}
	}))
	defer store.Close()
	t.Setenv("ARTEX_S3_ENDPOINT", store.URL)
	t.Setenv("ARTEX_S3_BUCKET", "archive")
	t.Setenv("ARTEX_S3_ACCESS_KEY", "test")
	t.Setenv("ARTEX_S3_SECRET_KEY", "test")
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	ent, err := enterprise.New(m.pg.DB, m.dir)
	if err != nil {
		t.Fatal(err)
	}
	client := &archiveCleanupClient{err: errors.New("cleanup timeout")}
	s := &Server{ctx: t.Context(), m: m, ent: ent, engine: NewEngine(m), sandboxClient: client, sandboxMode: sandbox.ModeRequired}
	task, err := m.CreateTask("archive retention fixture", "", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	id := mustTaskID(t, task.ID)
	t.Cleanup(func() {
		s.engine.StopTask(task.ID)
		m.pg.Exec(`DELETE FROM task_archives WHERE task_id=$1`, id)
		m.pg.DeleteTask(id)
	})
	if err := m.SetTaskPaused(task.ID, true); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(m.dir, "tasks", task.ID, "original.txt")
	const evidence = "archive readback fixture"
	writeTestFile(t, path, evidence)
	requireHot := func() {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil || string(data) != evidence {
			t.Fatalf("hot evidence: %q %v", data, err)
		}
		row, err := m.pg.GetTask(id)
		if err != nil || row == nil {
			t.Fatalf("hot task missing: %v", err)
		}
	}
	queue := func() *pgdb.TaskArchive {
		t.Helper()
		job, err := m.pg.QueueTaskArchive(id)
		if err != nil {
			t.Fatal(err)
		}
		return job
	}
	job1 := queue()
	if err := s.runOneTaskArchiveJob(); !errors.Is(err, client.err) {
		t.Fatalf("sandbox failure: %v", err)
	}
	requireHot()
	client.err = sandbox.ErrNotFound
	job2 := queue()
	if job2.ID <= job1.ID {
		t.Fatalf("retry reused archive job ID: first=%d second=%d", job1.ID, job2.ID)
	}
	if err := s.runOneTaskArchiveJob(); err == nil {
		t.Fatal("corrupt object accepted")
	}
	requireHot()
	mu.Lock()
	if len(objects) != 0 || deletes == 0 {
		mu.Unlock()
		t.Fatalf("corrupt S3 object not cleaned up: remaining=%d deletes=%d", len(objects), deletes)
	}
	corrupt = false
	mu.Unlock()
	job := queue()
	if job.ID <= job2.ID {
		t.Fatalf("retry after corrupt object reused archive job ID: second=%d third=%d", job2.ID, job.ID)
	}
	if err := s.runOneTaskArchiveJob(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("archived workspace still present: %v", err)
	}
	mu.Lock()
	getsBeforeBlockedRestore := gets
	mu.Unlock()
	client.err = errors.New("old mount still present")
	if _, err := m.pg.QueueTaskArchiveRestore(job.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.runOneTaskArchiveJob(); !errors.Is(err, client.err) {
		t.Fatalf("restore sandbox failure: %v", err)
	}
	mu.Lock()
	getsAfterBlockedRestore := gets
	mu.Unlock()
	if getsAfterBlockedRestore != getsBeforeBlockedRestore {
		t.Fatalf("restore downloaded blob before releasing sandbox: gets %d -> %d", getsBeforeBlockedRestore, getsAfterBlockedRestore)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("restore touched the occupied workspace: %v", err)
	}
	client.err = nil
	if _, err := m.pg.QueueTaskArchiveRestore(job.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.runOneTaskArchiveJob(); err != nil {
		t.Fatal(err)
	}
	requireHot()
}
