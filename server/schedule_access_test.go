package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/enterprise"
)

func TestEnterpriseScheduleAccessRejectsForeignProject(t *testing.T) {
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

	ptA, err := s.m.pg.CreateTask("sched-rbac-a", "goal-a", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	ptB, err := s.m.pg.CreateTask("sched-rbac-b", "goal-b", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	taskA, taskB := ptA.ID, ptB.ID
	t.Cleanup(func() {
		_, _ = s.m.pg.Exec(`DELETE FROM task_schedule_tasks WHERE task_id IN ($1,$2)`, taskA, taskB)
		_, _ = s.m.pg.Exec(`DELETE FROM task_schedules WHERE name LIKE 'sched-rbac-%'`)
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

	s.m.tasks = map[string]*Task{
		strconv.FormatInt(taskA, 10): {ID: strconv.FormatInt(taskA, 10)},
		strconv.FormatInt(taskB, 10): {ID: strconv.FormatInt(taskB, 10)},
	}

	foreign, err := s.m.pg.CreateTaskSchedule(db.TaskScheduleInput{
		Name: "sched-rbac-foreign", Enabled: true, TimezoneMode: "beijing",
		ScheduleType: "once", RunDate: "2030-01-01", StartTime: "09:00", TaskIDs: []int64{taskB},
	})
	if err != nil {
		t.Fatal(err)
	}
	own, err := s.m.pg.CreateTaskSchedule(db.TaskScheduleInput{
		Name: "sched-rbac-own", Enabled: true, TimezoneMode: "beijing",
		ScheduleType: "once", RunDate: "2030-01-02", StartTime: "10:00", TaskIDs: []int64{taskA},
	})
	if err != nil {
		t.Fatal(err)
	}

	analyst := entActor(enterprise.UserAnalyst, "")

	getReq := httptest.NewRequest(http.MethodGet, "/api/schedules/"+strconv.FormatInt(foreign.ID, 10), nil)
	getReq.SetPathValue("id", strconv.FormatInt(foreign.ID, 10))
	getReq = getReq.WithContext(context.WithValue(getReq.Context(), actorKey{}, analyst))
	getRec := httptest.NewRecorder()
	s.getSchedule(getRec, getReq)
	if getRec.Code != http.StatusNotFound {
		t.Fatalf("get foreign schedule status=%d body=%s", getRec.Code, getRec.Body.String())
	}

	ownGet := httptest.NewRequest(http.MethodGet, "/api/schedules/"+strconv.FormatInt(own.ID, 10), nil)
	ownGet.SetPathValue("id", strconv.FormatInt(own.ID, 10))
	ownGet = ownGet.WithContext(context.WithValue(ownGet.Context(), actorKey{}, analyst))
	ownRec := httptest.NewRecorder()
	s.getSchedule(ownRec, ownGet)
	if ownRec.Code != http.StatusOK {
		t.Fatalf("get own schedule status=%d body=%s", ownRec.Code, ownRec.Body.String())
	}

	listReq := httptest.NewRequest(http.MethodGet, "/api/schedules", nil)
	listReq = listReq.WithContext(context.WithValue(listReq.Context(), actorKey{}, analyst))
	listRec := httptest.NewRecorder()
	s.listSchedules(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("list status=%d body=%s", listRec.Code, listRec.Body.String())
	}
	var page struct {
		Schedules []map[string]any `json:"schedules"`
		Total     int              `json:"total"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	seenOwn, seenForeign := false, false
	for _, row := range page.Schedules {
		id, _ := row["id"].(float64)
		if int64(id) == own.ID {
			seenOwn = true
		}
		if int64(id) == foreign.ID {
			seenForeign = true
		}
	}
	if !seenOwn {
		t.Fatal("list omitted own-project schedule")
	}
	if seenForeign {
		t.Fatalf("list leaked foreign schedule #%d", foreign.ID)
	}

	createBody := fmt.Sprintf(
		`{"name":"sched-rbac-create","timezone_mode":"beijing","schedule_type":"once","run_date":"2030-01-03","start_time":"11:00","task_ids":[%d]}`,
		taskB,
	)
	createReq := httptest.NewRequest(http.MethodPost, "/api/schedules", strings.NewReader(createBody))
	createReq = createReq.WithContext(context.WithValue(createReq.Context(), actorKey{}, analyst))
	createRec := httptest.NewRecorder()
	s.createSchedule(createRec, createReq)
	if createRec.Code != http.StatusNotFound {
		t.Fatalf("create foreign schedule status=%d body=%s", createRec.Code, createRec.Body.String())
	}

	updBody := fmt.Sprintf(`{"name":"sched-rbac-hijack","timezone_mode":"beijing","schedule_type":"once","run_date":"2030-01-04","start_time":"12:00","task_ids":[%d],"enabled":true}`, taskA)
	updReq := httptest.NewRequest(http.MethodPut, "/api/schedules/"+strconv.FormatInt(foreign.ID, 10), strings.NewReader(updBody))
	updReq.SetPathValue("id", strconv.FormatInt(foreign.ID, 10))
	updReq = updReq.WithContext(context.WithValue(updReq.Context(), actorKey{}, analyst))
	updRec := httptest.NewRecorder()
	s.updateSchedule(updRec, updReq)
	if updRec.Code != http.StatusNotFound {
		t.Fatalf("update foreign schedule status=%d body=%s", updRec.Code, updRec.Body.String())
	}

	delReq := httptest.NewRequest(http.MethodDelete, "/api/schedules/"+strconv.FormatInt(foreign.ID, 10), nil)
	delReq.SetPathValue("id", strconv.FormatInt(foreign.ID, 10))
	delReq = delReq.WithContext(context.WithValue(delReq.Context(), actorKey{}, analyst))
	delRec := httptest.NewRecorder()
	s.deleteSchedule(delRec, delReq)
	if delRec.Code != http.StatusNotFound {
		t.Fatalf("delete foreign schedule status=%d body=%s", delRec.Code, delRec.Body.String())
	}

	tool := s.toolListTaskSchedules()
	res, err := tool.Call(context.WithValue(ctx, actorKey{}, analyst), json.RawMessage(`{}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("list_task_schedules error: %+v", res)
	}
	text := ""
	for _, b := range res.Content {
		text += b.Text
	}
	var toolPage struct {
		Schedules []map[string]any `json:"schedules"`
	}
	if err := json.Unmarshal([]byte(text), &toolPage); err != nil {
		t.Fatalf("decode list_task_schedules: %v (%s)", err, text)
	}
	toolOwn, toolForeign := false, false
	for _, row := range toolPage.Schedules {
		id, _ := row["id"].(float64)
		if int64(id) == own.ID {
			toolOwn = true
		}
		if int64(id) == foreign.ID {
			toolForeign = true
		}
	}
	if toolForeign {
		t.Fatalf("list_task_schedules leaked foreign schedule: %s", text)
	}
	if !toolOwn {
		t.Fatalf("list_task_schedules omitted own schedule: %s", text)
	}
}

func TestListTaskSchedulesPageScopedRequiresAllLinkedTasksVisible(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("ARTEX_PG_DSN"))
	if dsn == "" {
		dsn = "postgres://sycpro@127.0.0.1:5432/artex_test?sslmode=disable"
	}
	store, err := db.Open(dsn)
	if err != nil {
		t.Skipf("postgres unavailable: %v", err)
	}
	t.Cleanup(func() { store.Close() })

	ptVisible, err := store.CreateTask("scope-vis", "goal-vis", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	ptHidden, err := store.CreateTask("scope-hid", "goal-hid", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	taskVisible, taskHidden := ptVisible.ID, ptHidden.ID
	t.Cleanup(func() {
		_, _ = store.Exec(`DELETE FROM task_schedule_tasks WHERE task_id IN ($1,$2)`, taskVisible, taskHidden)
		_, _ = store.Exec(`DELETE FROM task_schedules WHERE name LIKE 'scope-sched-%'`)
		_ = store.DeleteTask(taskVisible)
		_ = store.DeleteTask(taskHidden)
	})

	okSched, err := store.CreateTaskSchedule(db.TaskScheduleInput{
		Name: "scope-sched-ok", Enabled: true, TimezoneMode: "beijing",
		ScheduleType: "once", RunDate: "2030-06-01", StartTime: "08:00", TaskIDs: []int64{taskVisible},
	})
	if err != nil {
		t.Fatal(err)
	}
	mixed, err := store.CreateTaskSchedule(db.TaskScheduleInput{
		Name: "scope-sched-mixed", Enabled: true, TimezoneMode: "beijing",
		ScheduleType: "once", RunDate: "2030-06-02", StartTime: "09:00", TaskIDs: []int64{taskVisible, taskHidden},
	})
	if err != nil {
		t.Fatal(err)
	}
	hiddenOnly, err := store.CreateTaskSchedule(db.TaskScheduleInput{
		Name: "scope-sched-hidden", Enabled: true, TimezoneMode: "beijing",
		ScheduleType: "once", RunDate: "2030-06-03", StartTime: "10:00", TaskIDs: []int64{taskHidden},
	})
	if err != nil {
		t.Fatal(err)
	}

	items, total, err := store.ListTaskSchedulesPageScoped("scope-sched-", 50, 0, []int64{taskVisible})
	if err != nil {
		t.Fatal(err)
	}
	if total != 1 || len(items) != 1 || items[0].ID != okSched.ID {
		t.Fatalf("scoped page = total=%d items=%v want only #%d", total, scheduleIDs(items), okSched.ID)
	}

	empty, emptyTotal, err := store.ListTaskSchedulesPageScoped("", 50, 0, []int64{})
	if err != nil {
		t.Fatal(err)
	}
	if emptyTotal != 0 || len(empty) != 0 {
		t.Fatalf("empty visible set should yield empty page, got total=%d n=%d", emptyTotal, len(empty))
	}

	unscoped, _, err := store.ListTaskSchedulesPageScoped("scope-sched-", 50, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[int64]bool{}
	for _, item := range unscoped {
		ids[item.ID] = true
	}
	if !ids[okSched.ID] || !ids[mixed.ID] || !ids[hiddenOnly.ID] {
		t.Fatalf("unscoped missing fixtures: %v", scheduleIDs(unscoped))
	}
}

func entActor(id, platformRole string) enterprise.Actor {
	return enterprise.Actor{User: enterprise.User{
		ID: id, PlatformRole: platformRole, DirectoryStatus: "verified", Employment: "active",
	}}
}

func scheduleIDs(items []*db.TaskSchedule) []int64 {
	out := make([]int64, len(items))
	for i, item := range items {
		out[i] = item.ID
	}
	return out
}
