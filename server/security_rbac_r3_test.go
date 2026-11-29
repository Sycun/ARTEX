package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/enterprise"
)

func TestSharedBrowserEnterpriseScopeIsolation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sb := newSharedBrowser(ctx, sharedBrowserConfig{})
	sb.mu.Lock()
	sb.profileScope = "operator"
	sb.pages = map[string]*sbPage{
		"tab-1": {ID: "tab-1", URL: "https://internal.corp.secret/admin", Title: "Secret Console"},
	}
	sb.mu.Unlock()

	srv := &Server{
		entMode: true,
		browser: sb,
	}

	employee := enterprise.Actor{User: enterprise.User{ID: "emp-1", PlatformRole: "user"}}
	withEmp := func(r *http.Request) *http.Request {
		return r.WithContext(context.WithValue(r.Context(), actorKey{}, employee))
	}

	// 1) Status redacts active tabs/scope for unauthorized enterprise employee
	statusRec := httptest.NewRecorder()
	srv.browserStatus(statusRec, withEmp(httptest.NewRequest(http.MethodGet, "/api/browser/status", nil)))
	if statusRec.Code != http.StatusOK {
		t.Fatalf("status code = %d", statusRec.Code)
	}
	var st SharedBrowserStatus
	if err := json.Unmarshal(statusRec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st.Running || len(st.Tabs) != 0 || st.ProfileScope != "" {
		t.Fatalf("expected sanitized browser status, got %+v", st)
	}

	// 2) Stream refuses unauthorized employee
	streamRec := httptest.NewRecorder()
	srv.browserStream(streamRec, withEmp(httptest.NewRequest(http.MethodGet, "/api/browser/stream", nil)))
	if streamRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on unauthorized browser stream, got %d", streamRec.Code)
	}

	// 3) Control & Input refuse unauthorized employee
	ctrlRec := httptest.NewRecorder()
	srv.browserControl(ctrlRec, withEmp(httptest.NewRequest(http.MethodPost, "/api/browser/control", strings.NewReader(`{"action":"take"}`))))
	if ctrlRec.Code != http.StatusConflict && ctrlRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403/409 on unauthorized browser control, got %d", ctrlRec.Code)
	}
}

func TestGetTaskReviewEnterpriseFailClosedWithoutActor(t *testing.T) {
	m := &Manager{tasks: map[string]*Task{
		"1": {ID: "1", Status: "done", Store: &db.ExplorationStore{}},
	}}
	srv := &Server{
		m:       m,
		entMode: true,
	}
	tool := srv.toolGetTaskReview()
	res, err := tool.Call(context.Background(), json.RawMessage(`{"task_id":"1"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError {
		t.Fatalf("expected fail-closed error when enterprise actor is missing, got %+v", res)
	}
}
