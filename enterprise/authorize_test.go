package enterprise

import (
	"net/http"
	"net/url"
	"testing"
)

func TestClassifyWorkbenchKeepsTheEmployeeAllowlist(t *testing.T) {
	kind, id, write := ClassifyWorkbench(http.MethodGet, "/api/tasks/15", nil)
	if kind != "task" || id != "15" || write {
		t.Fatalf("open task kind=%s id=%s write=%v", kind, id, write)
	}
	kind, _, write = ClassifyWorkbench(http.MethodGet, "/api/tasks", nil)
	if kind != "list" || write {
		t.Fatalf("task list kind=%s write=%v", kind, write)
	}
	for _, path := range []string{"/api/tasks/15/control", "/api/active", "/api/workspace", "/api/tasks/15/intelligence"} {
		kind, _, _ = ClassifyWorkbench(http.MethodPost, path, nil)
		if kind != "" {
			t.Fatalf("%s was opened as %s", path, kind)
		}
	}
	kind, id, write = ClassifyWorkbench(http.MethodGet, "/api/exploration/findings", url.Values{"task": {"15"}})
	if kind != "task-query" || id != "15" || write {
		t.Fatalf("findings kind=%s id=%s write=%v", kind, id, write)
	}
	kind, id, write = ClassifyWorkbench(http.MethodPatch, "/api/exploration/findings/4", nil)
	if kind != "finding" || id != "4" || !write {
		t.Fatalf("finding patch kind=%s id=%s write=%v", kind, id, write)
	}
	kind, _, _ = ClassifyWorkbench(http.MethodGet, "/api/exploration/activity/stream", url.Values{"task": {"15"}})
	if kind != "task-query" {
		t.Fatalf("activity stream kind=%s", kind)
	}
	for _, path := range []string{
		"/api/task-categories",
		"/api/llm/profiles",
		"/api/target-gate/posture",
		"/api/exploration/graph",
		"/api/exploration/nodes",
		"/api/exploration/intents",
		"/api/exploration/main-sessions",
		"/api/exploration/tokens",
		"/api/exploration/finding-cases",
		"/api/exploration/finding-case-suggestions",
		"/api/exploration/finding-case-review",
	} {
		if kind, _, _ = ClassifyWorkbench(http.MethodGet, path, url.Values{"task": {"15"}, "task_id": {"15"}}); kind == "" {
			t.Fatalf("%s dropped out of the workbench allowlist", path)
		}
	}
	if kind, _, _ = ClassifyWorkbench(http.MethodGet, "/api/browser/tabs", nil); kind != "browser" {
		t.Fatalf("browser kind=%s", kind)
	}
	if kind, _, _ = ClassifyWorkbench(http.MethodGet, "/api/enterprise/me", nil); kind != "" {
		t.Fatalf("enterprise API classified as workbench: %s", kind)
	}
}

func TestAuthorizeUsesTheRequestProject(t *testing.T) {
	svc := testService(t)
	ctx := t.Context()
	if _, err := svc.EnsureReviewPack(ctx); err != nil {
		t.Fatal(err)
	}
	if err := svc.EnsureWorkRoster(ctx); err != nil {
		t.Fatal(err)
	}
	analyst := svc.mustSession(t, UserAnalyst)
	home, err := svc.Entry(ctx, analyst)
	if err != nil {
		t.Fatal(err)
	}
	analyst.RequestProject = ""
	if err := svc.Authorize(ctx, analyst, http.MethodGet, "/api/tasks", nil); err == nil || failCode(err) != "project_required" {
		t.Fatalf("missing project: %v", err)
	}
	analyst.RequestProject = home.ProjectID
	if err := svc.Authorize(ctx, analyst, http.MethodGet, "/api/tasks", nil); err != nil {
		t.Fatal(err)
	}
	if err := svc.Authorize(ctx, analyst, http.MethodPost, "/api/tasks/15/control", nil); err == nil || failCode(err) != "not_found" {
		t.Fatalf("run control: %v", err)
	}
	if err := svc.Authorize(ctx, analyst, http.MethodGet, "/api/enterprise/me", nil); err != nil {
		t.Fatal(err)
	}
	leader := svc.mustSession(t, UserBiz)
	leader.RequestProject = home.ProjectID
	if err := svc.Authorize(ctx, leader, http.MethodGet, "/api/tasks", nil); err == nil || failCode(err) != "not_employee" {
		t.Fatalf("leader workbench: %v", err)
	}
	other := svc.mustSession(t, UserMemberB)
	otherHome, err := svc.Entry(ctx, other)
	if err != nil {
		t.Fatal(err)
	}
	analyst.RequestProject = otherHome.ProjectID
	if err := svc.Authorize(ctx, analyst, http.MethodGet, "/api/tasks", nil); err == nil {
		t.Fatal("employee of another project was allowed into this workbench")
	}
}

func failCode(err error) string {
	fail, ok := err.(*Fail)
	if !ok || fail == nil {
		return ""
	}
	return fail.Code
}
