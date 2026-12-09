package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"

	"github.com/Autumn-27/artex/enterprise"
)

func TestManagerListByIDsDoesNotMaterializeFullSet(t *testing.T) {
	m := &Manager{tasks: map[string]*Task{}}
	for i := 1; i <= 20; i++ {
		id := itoa(i)
		m.tasks[id] = &Task{ID: id, CreatedAt: int64(i)}
	}
	got := m.ListByIDs([]string{"3", "7", "3", "999", ""})
	if len(got) != 2 {
		t.Fatalf("got %d tasks, want 2", len(got))
	}
	if got[0].ID != "7" || got[1].ID != "3" {
		t.Fatalf("order = [%s %s], want [7 3] (id desc)", got[0].ID, got[1].ID)
	}
	if full := m.List(); len(full) != 20 {
		t.Fatalf("List still returns full set: %d", len(full))
	}
}

func TestListTasksUsesVisibleTaskIDsNotFullList(t *testing.T) {
	if os.Getenv("ARTEX_ENT_PG_DSN") == "" {
		t.Setenv("ARTEX_ENT_PG_DSN", "postgres://sycpro@127.0.0.1:5432/artex_ent_test?sslmode=disable")
	}
	s := newEnterpriseHTTPTestServer(t)
	ctx := context.Background()
	admin := entActor(enterprise.UserAdmin, "admin")
	sample, err := s.ent.ImportSample(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ent.EnsureWorkRoster(ctx); err != nil {
		t.Fatal(err)
	}

	ptA, err := s.m.pg.CreateTask("list-vis-a", "goal-a", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	ptB, err := s.m.pg.CreateTask("list-vis-b", "goal-b", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	taskA, taskB := ptA.ID, ptB.ID
	t.Cleanup(func() {
		_, _ = s.m.pg.Exec(`DELETE FROM ent_project_tasks WHERE task_id IN ($1,$2)`, taskA, taskB)
		_ = s.m.pg.DeleteTask(taskA)
		_ = s.m.pg.DeleteTask(taskB)
	})
	if _, err := s.m.pg.Exec(`INSERT INTO ent_project_tasks (project_id, task_id) VALUES ($1,$2)`, sample.ProjectAID, taskA); err != nil {
		t.Fatal(err)
	}
	if _, err := s.m.pg.Exec(`INSERT INTO ent_project_tasks (project_id, task_id) VALUES ($1,$2)`, sample.ProjectBID, taskB); err != nil {
		t.Fatal(err)
	}

	idA, idB := strconv.FormatInt(taskA, 10), strconv.FormatInt(taskB, 10)
	s.m.tasks = map[string]*Task{
		idA:      {ID: idA, Name: "list-vis-a", Status: "created"},
		idB:      {ID: idB, Name: "list-vis-b", Status: "created"},
		"999001": {ID: "999001", Name: "orphan-in-memory", Status: "created"},
	}
	s.engine = &Engine{m: s.m}

	analyst := entActor(enterprise.UserAnalyst, "")
	req := httptest.NewRequest(http.MethodGet, "/api/tasks?limit=50", nil)
	req = req.WithContext(context.WithValue(req.Context(), actorKey{}, analyst))
	rec := httptest.NewRecorder()
	s.listTasks(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("listTasks status=%d body=%s", rec.Code, rec.Body.String())
	}
	var body struct {
		Tasks []map[string]any `json:"tasks"`
		Total int              `json:"total"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	seenA, seenB, seenOrphan := false, false, false
	for _, row := range body.Tasks {
		switch row["id"] {
		case idA:
			seenA = true
		case idB:
			seenB = true
		case "999001":
			seenOrphan = true
		}
	}
	if !seenA {
		t.Fatal("visible project-A task missing from listTasks")
	}
	if seenB || seenOrphan {
		t.Fatalf("listTasks leaked non-visible tasks: body=%s", rec.Body.String())
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
