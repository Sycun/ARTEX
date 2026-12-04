package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/enterprise"
	"github.com/golang-jwt/jwt/v5"
)

func postureGET(s *Server, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/api/target-gate/posture", nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

func TestTargetGatePostureRequiresCurrentSession(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	s := &Server{m: &Manager{}, jwtKey: key}
	expiredTok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.RegisteredClaims{
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(-time.Minute)),
	})
	expired, err := expiredTok.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, token string }{
		{"missing", ""},
		{"expired", expired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := postureGET(s, tc.token)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401: %s", rec.Code, rec.Body.String())
			}
			if rec.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("Cache-Control = %q, want no-store", rec.Header().Get("Cache-Control"))
			}
			if strings.Contains(rec.Body.String(), "ungated_unfinished_tasks") ||
				strings.Contains(rec.Body.String(), "explicit_opt_out_tasks") ||
				strings.Contains(rec.Body.String(), "observed_at") {
				t.Fatalf("unauthorized response leaks posture: %s", rec.Body.String())
			}
		})
	}
}

func TestTargetGatePostureDatabaseFailureIsUnavailable(t *testing.T) {
	sqlDB, err := sql.Open("pgx", "postgres://localhost/postgres")
	if err != nil {
		t.Fatal(err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatal(err)
	}
	key := []byte("0123456789abcdef0123456789abcdef")
	s := &Server{m: &Manager{pg: &db.DB{DB: sqlDB}}, jwtKey: key}
	token, err := signJWT(key)
	if err != nil {
		t.Fatal(err)
	}
	var rec *httptest.ResponseRecorder
	logged := captureLog(t, func() { rec = postureGET(s, token) })
	if !strings.Contains(logged, "[target-gate] posture query failed") {
		t.Fatalf("database error was not logged: %q", logged)
	}
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503: %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", rec.Header().Get("Cache-Control"))
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if _, ok := body["error"]; !ok {
		t.Fatalf("missing unavailable error: %v", body)
	}
	for _, k := range []string{"ungated_unfinished_tasks", "explicit_opt_out_tasks", "observed_at"} {
		if _, ok := body[k]; ok {
			t.Fatalf("database error exposed %s: %v", k, body)
		}
	}
}

func TestTargetGatePostureRouteFollowsGatePatch(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	defer m.Close()
	s := New(context.Background(), m, t.TempDir(), t.TempDir(), t.TempDir())
	defer s.Close()
	token, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	baseline, err := m.pg.GetTargetGatePosture(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	task, err := m.CreateTask("posture patch", "goal", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	taskID, _ := strconv.ParseInt(task.ID, 10, 64)
	defer func() { _ = m.pg.DeleteTask(taskID) }()

	check := func(label string, ungated, optedOut int) {
		t.Helper()
		rec := postureGET(s, token)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d: %s", label, rec.Code, rec.Body.String())
		}
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: Cache-Control = %q", label, rec.Header().Get("Cache-Control"))
		}
		var got db.TargetGatePosture
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got.UngatedUnfinishedTasks != ungated || got.ExplicitOptOutTasks != optedOut || got.ObservedAt.IsZero() {
			t.Fatalf("%s: posture = %+v, want counts (%d, %d) and observation time", label, got, ungated, optedOut)
		}
	}

	check("new implicit-off task", baseline.UngatedUnfinishedTasks+1, baseline.ExplicitOptOutTasks)

	patch := func(raw string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPatch, "/api/tasks/"+task.ID, bytes.NewBufferString(raw))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("patch %s: %d %s", raw, rec.Code, rec.Body.String())
		}
	}
	patch(`{"target_gate":true}`)
	check("gate on", baseline.UngatedUnfinishedTasks, baseline.ExplicitOptOutTasks)

	patch(`{"target_gate":false}`)
	check("explicit off", baseline.UngatedUnfinishedTasks+1, baseline.ExplicitOptOutTasks+1)
}

func TestTargetGatePostureEnterpriseProjectScoped(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	defer m.Close()

	uidA := "u-posture-a-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	uidB := "u-posture-b-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	projA := "p-posture-a-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	projB := "p-posture-b-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	t.Cleanup(func() {
		_, _ = m.pg.Exec(`DELETE FROM ent_projects WHERE id IN ($1, $2)`, projA, projB)
		_, _ = m.pg.Exec(`DELETE FROM ent_users WHERE id IN ($1, $2)`, uidA, uidB)
	})
	if _, err := m.pg.Exec(`INSERT INTO ent_users(id, sub, email, name, platform_role) VALUES ($1, $1, $1||'@t', 'A', 'user'), ($2, $2, $2||'@t', 'B', 'user')`, uidA, uidB); err != nil {
		t.Fatal(err)
	}
	if _, err := m.pg.Exec(`INSERT INTO ent_projects(id, code, name, status) VALUES ($1, $1, 'Proj A', 'active'), ($2, $2, 'Proj B', 'active')`, projA, projB); err != nil {
		t.Fatal(err)
	}
	if _, err := m.pg.Exec(`INSERT INTO ent_members(project_id, user_id, role) VALUES ($1, $2, 'operator'), ($3, $4, 'operator')`, projA, uidA, projB, uidB); err != nil {
		t.Fatal(err)
	}

	falseVal := false
	taskA, err := m.pg.CreateTaskWithOptions("task A", "g", db.TaskCreateOptions{TargetGate: &falseVal})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.pg.DeleteTask(taskA.ID) }()
	taskB, err := m.pg.CreateTaskWithOptions("task B", "g", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.pg.DeleteTask(taskB.ID) }()

	if _, err := m.pg.Exec(`INSERT INTO ent_project_tasks(project_id, task_id) VALUES ($1, $2), ($3, $4)`, projA, taskA.ID, projB, taskB.ID); err != nil {
		t.Fatal(err)
	}

	s := &Server{m: m, entMode: true}
	callAs := func(actor enterprise.Actor) db.TargetGatePosture {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/target-gate/posture", nil)
		req = req.WithContext(context.WithValue(req.Context(), actorKey{}, actor))
		rec := httptest.NewRecorder()
		s.targetGatePosture(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
		}
		var got db.TargetGatePosture
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		return got
	}

	gotA := callAs(enterprise.Actor{User: enterprise.User{ID: uidA, PlatformRole: "user"}})
	if gotA.UngatedUnfinishedTasks != 1 || gotA.ExplicitOptOutTasks != 1 {
		t.Fatalf("user A posture = %+v, want (1, 1) without seeing project B", gotA)
	}
	gotB := callAs(enterprise.Actor{User: enterprise.User{ID: uidB, PlatformRole: "user"}})
	if gotB.UngatedUnfinishedTasks != 1 || gotB.ExplicitOptOutTasks != 0 {
		t.Fatalf("user B posture = %+v, want (1, 0) without seeing project A", gotB)
	}
}
