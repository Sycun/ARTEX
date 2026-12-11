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

	// The HTTP metadata contract does not permit toggling the approval gate.
	// Reject both values and ensure an unsupported field cannot silently change
	// the persisted policy or its explicit opt-out accounting.
	rejectGatePatch := func(raw string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPatch, "/api/tasks/"+task.ID, bytes.NewBufferString(raw))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("unsupported gate patch %s: %d %s", raw, rec.Code, rec.Body.String())
		}
		check("unsupported gate patch leaves posture unchanged", baseline.UngatedUnfinishedTasks+1, baseline.ExplicitOptOutTasks)
	}
	rejectGatePatch(`{"target_gate":true}`)
	rejectGatePatch(`{"target_gate":false}`)

	// Gate policy is provided at task creation. Exercise the same read route
	// against all supported stored states without introducing a gate-toggle API.
	on, off := true, false
	gated, err := m.CreateTaskWithOptions("posture gate on", "goal", db.TaskCreateOptions{TargetGate: &on})
	if err != nil {
		t.Fatal(err)
	}
	gatedID, _ := strconv.ParseInt(gated.ID, 10, 64)
	defer func() { _ = m.pg.DeleteTask(gatedID) }()
	check("gate-on task excluded", baseline.UngatedUnfinishedTasks+1, baseline.ExplicitOptOutTasks)
	optedOut, err := m.CreateTaskWithOptions("posture explicit opt-out", "goal", db.TaskCreateOptions{TargetGate: &off})
	if err != nil {
		t.Fatal(err)
	}
	optedOutID, _ := strconv.ParseInt(optedOut.ID, 10, 64)
	defer func() { _ = m.pg.DeleteTask(optedOutID) }()
	check("explicit-off task counted separately", baseline.UngatedUnfinishedTasks+2, baseline.ExplicitOptOutTasks+1)
}

func TestTargetGatePostureEnterpriseProjectScoped(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { _ = m.Close() })

	uidA := "u-posture-a-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	uidB := "u-posture-b-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	projA := "p-posture-a-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	projB := "p-posture-b-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	t.Cleanup(func() {
		for _, query := range []string{
			`DELETE FROM ent_members WHERE project_id IN ($1, $2)`,
			`DELETE FROM ent_projects WHERE id IN ($1, $2)`,
		} {
			if _, err := m.pg.Exec(query, projA, projB); err != nil {
				t.Errorf("clean posture project fixture: %v", err)
			}
		}
		if _, err := m.pg.Exec(`DELETE FROM ent_users WHERE id IN ($1, $2)`, uidA, uidB); err != nil {
			t.Errorf("clean posture user fixture: %v", err)
		}
	})
	if _, err := m.pg.Exec(`INSERT INTO ent_users(id, display_name, directory_status, employment)
VALUES ($1, 'A', 'verified', 'active'), ($2, 'B', 'verified', 'active')`, uidA, uidB); err != nil {
		t.Fatal(err)
	}
	if _, err := m.pg.Exec(`INSERT INTO ent_projects(id, code, name, status) VALUES ($1, $1, 'Proj A', 'active'), ($2, $2, 'Proj B', 'active')`, projA, projB); err != nil {
		t.Fatal(err)
	}
	if _, err := m.pg.Exec(`INSERT INTO ent_members(project_id, user_id, role, post)
VALUES ($1, $2, 'member', 'employee'), ($3, $4, 'member', 'employee')`, projA, uidA, projB, uidB); err != nil {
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
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("project posture cache policy = %q", rec.Header().Get("Cache-Control"))
		}
		var got db.TargetGatePosture
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got.ObservedAt.IsZero() {
			t.Fatal("project posture has no database observation time")
		}
		return got
	}

	actorA := enterprise.Actor{User: enterprise.User{ID: uidA, DirectoryStatus: "verified", Employment: "active"}}
	actorB := enterprise.Actor{User: enterprise.User{ID: uidB, DirectoryStatus: "verified", Employment: "active"}}
	gotA := callAs(actorA)
	if gotA.UngatedUnfinishedTasks != 1 || gotA.ExplicitOptOutTasks != 1 {
		t.Fatalf("user A posture = %+v, want (1, 1) without seeing project B", gotA)
	}
	gotB := callAs(actorB)
	if gotB.UngatedUnfinishedTasks != 1 || gotB.ExplicitOptOutTasks != 0 {
		t.Fatalf("user B posture = %+v, want (1, 0) without seeing project A", gotB)
	}
	if _, err := m.pg.Exec(`UPDATE ent_projects SET status='archived' WHERE id=$1`, projA); err != nil {
		t.Fatal(err)
	}
	if got := callAs(actorA); got.UngatedUnfinishedTasks != 0 || got.ExplicitOptOutTasks != 0 {
		t.Fatalf("archived project posture = %+v, want no visible tasks", got)
	}
	if _, err := m.pg.Exec(`DELETE FROM ent_members WHERE project_id=$1 AND user_id=$2`, projB, uidB); err != nil {
		t.Fatal(err)
	}
	if got := callAs(actorB); got.UngatedUnfinishedTasks != 0 || got.ExplicitOptOutTasks != 0 {
		t.Fatalf("revoked membership posture = %+v, want no visible tasks", got)
	}
}
