package enterprise

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Authorize 是企业会话访问社区接口的唯一判断。
// 治理接口仍走 /api/enterprise。工作台接口必须带上 URL 里的项目，并且调用者在该项目的岗位是员工。
// 注意：比旧白名单更严——领导/复核/只读岗位读社区任务与发现也返回 not_employee；
// 治理台页面只允许调 /api/enterprise，复用社区 API 前必须先在这里显式放行读岗位。
func (s *Service) Authorize(ctx context.Context, a Actor, method, path string, q url.Values) error {
	if enterpriseAPI(path) {
		return nil
	}
	if method == http.MethodGet && (path == "/api/workers" || path == "/api/skill-gaps") {
		if !a.Platform() {
			return fail(http.StatusForbidden, "forbidden", "仅平台管理员可访问", nil)
		}
		return nil
	}
	kind, resource, write := ClassifyWorkbench(method, path, q)
	if kind == "" {
		return fail(http.StatusNotFound, "not_found", "找不到", nil)
	}
	if kind == "browser" && a.Platform() && a.RequestProject == "" {
		return nil
	}
	if a.RequestProject == "" {
		return fail(http.StatusNotFound, "project_required", "请从项目工作台打开", nil)
	}
	acc, err := s.projectAccess(ctx, a, a.RequestProject, false)
	if err != nil {
		return err
	}
	if acc.Post != "employee" {
		return fail(http.StatusForbidden, "not_employee", "当前岗位不能进入员工工作台", nil)
	}
	switch kind {
	case "list", "meta", "browser":
		return nil
	case "task":
		taskID, err := strconv.ParseInt(resource, 10, 64)
		if err != nil || taskID <= 0 {
			return fail(http.StatusNotFound, "not_found", "找不到", nil)
		}
		if strings.HasPrefix(workbenchSubpath(path), "files") && !write {
			return s.AllowsTaskFiles(ctx, a, taskID)
		}
		_, err = s.TaskAccess(ctx, a, taskID, write)
		return err
	case "task-query":
		taskID, err := strconv.ParseInt(resource, 10, 64)
		if err != nil || taskID <= 0 {
			return fail(http.StatusNotFound, "not_found", "找不到", nil)
		}
		_, err = s.TaskAccess(ctx, a, taskID, false)
		return err
	case "finding":
		findingID, err := strconv.ParseInt(resource, 10, 64)
		if err != nil || findingID <= 0 {
			return fail(http.StatusNotFound, "not_found", "找不到", nil)
		}
		_, err = s.FindingAccess(ctx, a, findingID, write)
		return err
	default:
		return fail(http.StatusNotFound, "not_found", "找不到", nil)
	}
}

func enterpriseAPI(path string) bool {
	if strings.HasPrefix(path, "/api/enterprise/") || strings.HasPrefix(path, "/api/demo-idp/") || path == "/api/batches" || strings.HasPrefix(path, "/api/batches/") {
		return true
	}
	switch path {
	case "/api/health", "/api/version", "/api/auth/status", "/api/basic-auth/check":
		return true
	default:
		return false
	}
}

// ClassifyWorkbench 报告这条社区接口是否属于员工工作台，以及它指向的任务或发现。
func ClassifyWorkbench(method, path string, q url.Values) (kind, resource string, write bool) {
	switch {
	case strings.HasPrefix(path, "/api/browser/"):
		return "browser", "", method != http.MethodGet
	case method == http.MethodGet && path == "/api/tasks":
		return "list", "", false
	case method == http.MethodGet && (path == "/api/task-categories" || path == "/api/llm/profiles" || path == "/api/target-gate/posture"):
		return "meta", "", false
	case method == http.MethodGet && path == "/api/stats":
		return "task-query", q.Get("task"), false
	case method == http.MethodGet && path == "/api/report":
		return "task-query", q.Get("task"), false
	case method == http.MethodGet && (path == "/api/assets" || path == "/api/assets/counts"):
		return "task-query", q.Get("task_id"), false
	case method == http.MethodGet && strings.HasPrefix(path, "/api/intercept/task/"):
		return "task", strings.TrimPrefix(path, "/api/intercept/task/"), false
	}
	if rest, ok := strings.CutPrefix(path, "/api/tasks/"); ok && isTaskIDPath(rest) {
		id, sub, _ := strings.Cut(rest, "/")
		switch method {
		case http.MethodGet:
			if sub == "" || taskReadAllowed(sub) {
				return "task", id, false
			}
		case http.MethodPatch:
			if sub == "" {
				return "task", id, true
			}
		case http.MethodPost, http.MethodDelete:
			if sub == "credentials" || strings.HasPrefix(sub, "credentials/") || sub == "retarget" || sub == "extend" {
				return "task", id, true
			}
		}
		return "", "", false
	}
	switch {
	case method == http.MethodGet && path == "/api/exploration/findings":
		return "task-query", q.Get("task"), false
	case method == http.MethodPatch && strings.HasPrefix(path, "/api/exploration/findings/"):
		id := strings.TrimPrefix(path, "/api/exploration/findings/")
		if isDigits(id) {
			return "finding", id, true
		}
	case method == http.MethodGet && strings.HasPrefix(path, "/api/exploration/findings/"):
		id := strings.TrimPrefix(path, "/api/exploration/findings/")
		if isDigits(id) {
			return "finding", id, false
		}
	case method == http.MethodGet && (path == "/api/exploration/finding-cases" || path == "/api/exploration/finding-case-suggestions"):
		return "task-query", q.Get("task_id"), false
	case method == http.MethodGet && path == "/api/exploration/finding-case-review":
		return "list", "", false
	case method == http.MethodGet && taskQueryPath(path):
		return "task-query", q.Get("task"), false
	}
	return "", "", false
}

func taskQueryPath(path string) bool {
	switch path {
	case "/api/exploration/intents",
		"/api/exploration/graph",
		"/api/exploration/nodes",
		"/api/exploration/activity",
		"/api/exploration/activity/history",
		"/api/exploration/activity/stream",
		"/api/exploration/main-sessions",
		"/api/exploration/tokens":
		return true
	}
	return strings.HasPrefix(path, "/api/exploration/activity/") &&
		path != "/api/exploration/activity/history" &&
		path != "/api/exploration/activity/stream"
}

func taskReadAllowed(sub string) bool {
	switch sub {
	case "scope", "goals", "constraints", "coverage", "coverage-graph",
		"intercept-rules", "chat/status", "intent-assets", "asset-refs", "llm/resolution",
		"topology-mapping/status", "asset-mapping/status",
		"credentials", "outcome", "lessons",
		"files", "files/all", "files/read", "files/download", "files/preview":
		return true
	default:
		return false
	}
}

func workbenchSubpath(path string) string {
	rest, ok := strings.CutPrefix(path, "/api/tasks/")
	if !ok {
		return ""
	}
	_, sub, _ := strings.Cut(rest, "/")
	return sub
}

func isTaskIDPath(rest string) bool {
	id, _, _ := strings.Cut(rest, "/")
	return isDigits(id)
}

func isDigits(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
