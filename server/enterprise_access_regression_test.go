package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/enterprise"
)

func enterpriseAccessFixture(t *testing.T) (*Server, enterprise.ReviewPack) {
	t.Helper()
	s := newEnterpriseHTTPTestServer(t)
	pack, err := s.ent.EnsureReviewPack(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ent.EnsureWorkRoster(t.Context()); err != nil {
		t.Fatal(err)
	}
	s.publicOrigin = "http://artex.test"
	s.oidc = newDemoIDP(s.publicOrigin, s.jwtKey)
	return s, pack
}

func enterpriseAccessToken(t *testing.T, s *Server, userID string) string {
	t.Helper()
	sid, exp, err := s.ent.StartSession(t.Context(), userID)
	if err != nil {
		t.Fatal(err)
	}
	actor, err := s.ent.TouchSession(t.Context(), sid)
	if err != nil {
		t.Fatal(err)
	}
	token, err := s.signEnterprise(actor.User, sid, exp)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func enterpriseAccessRequest(s *Server, h http.Handler, token, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Origin", s.publicOrigin)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestEnterpriseWorkbenchRawEvidencePermissions(t *testing.T) {
	s, pack := enterpriseAccessFixture(t)
	const secret = "password=synthetic-evidence-regression"
	if _, err := s.m.pg.Exec(`UPDATE findings SET evidence=$1 WHERE id=$2`, secret, pack.FindingID); err != nil {
		t.Fatal(err)
	}
	raw := []string{
		"/api/exploration/graph?task=%d", "/api/exploration/nodes?task=%d",
		"/api/exploration/intents?task=%d", "/api/exploration/activity?task=%d",
		"/api/exploration/activity/history?task=%d", "/api/exploration/activity/stream?task=%d",
		"/api/exploration/activity/1?task=%d", "/api/exploration/main-sessions?task=%d",
		"/api/report?task=%d", "/api/assets?task_id=%d",
		"/api/exploration/finding-cases?task_id=%d", "/api/exploration/finding-case-suggestions?task_id=%d",
		"/api/tasks/%d/files/read", "/api/tasks/%d/credentials", "/api/tasks/%d/lessons",
		"/api/tasks/%d/intent-assets", "/api/tasks/%d/asset-refs", "/api/intercept/task/%d",
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/exploration/findings", func(w http.ResponseWriter, r *http.Request) {
		actor, _ := currentActor(r)
		findings, err := s.ent.ProjectFindings(r.Context(), actor, pack.TaskID)
		if writeEnt(w, err) {
			return
		}
		writeJSON(w, 200, findings)
	})
	mux.HandleFunc("GET /api/enterprise/reports/{id}", s.enterpriseReport)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(secret)) })
	h := s.requireAuth(mux)
	for _, userID := range []string{enterprise.UserReader, enterprise.UserBiz, enterprise.UserReviewer, enterprise.UserAnalyst} {
		t.Run(userID, func(t *testing.T) {
			token := enterpriseAccessToken(t, s, userID)
			for _, path := range raw {
				rec := enterpriseAccessRequest(s, h, token, http.MethodGet, fmt.Sprintf(path, pack.TaskID), "")
				if userID == enterprise.UserAnalyst {
					if rec.Code != 200 || !strings.Contains(rec.Body.String(), secret) {
						t.Fatalf("employee %s: %d %s", path, rec.Code, rec.Body.String())
					}
				} else if rec.Code != 404 || strings.Contains(rec.Body.String(), secret) {
					t.Fatalf("restricted %s: %d %s", path, rec.Code, rec.Body.String())
				}
			}
			detail := enterpriseAccessRequest(s, h, token, http.MethodGet, fmt.Sprintf("/api/exploration/findings/%d", pack.FindingID), "")
			if userID == enterprise.UserAnalyst {
				if detail.Code != 200 {
					t.Fatalf("employee finding detail: %d", detail.Code)
				}
			} else if detail.Code != 404 || strings.Contains(detail.Body.String(), secret) {
				t.Fatalf("restricted finding detail: %d %s", detail.Code, detail.Body.String())
			}
			rec := enterpriseAccessRequest(s, h, token, http.MethodGet, fmt.Sprintf("/api/exploration/findings?task=%d", pack.TaskID), "")
			if rec.Code != 200 {
				t.Fatalf("findings: %d %s", rec.Code, rec.Body.String())
			}
			if userID != enterprise.UserAnalyst && strings.Contains(rec.Body.String(), secret) {
				t.Fatalf("projection exposed evidence: %s", rec.Body.String())
			}
			if userID == enterprise.UserReader {
				rec = enterpriseAccessRequest(s, h, token, http.MethodGet, "/api/enterprise/reports/"+pack.ReportID, "")
				if rec.Code != 200 || strings.Contains(rec.Body.String(), secret) {
					t.Fatalf("enterprise report: %d %s", rec.Code, rec.Body.String())
				}
			}
		})
	}
	token := enterpriseAccessToken(t, s, enterprise.UserAnalyst)
	rec := enterpriseAccessRequest(s, h, token, http.MethodGet, fmt.Sprintf("/api/assets?task_id=%d&company_id=1", pack.TaskID), "")
	if rec.Code != 400 || strings.Contains(rec.Body.String(), secret) {
		t.Fatalf("company override: %d %s", rec.Code, rec.Body.String())
	}
}

func TestEnterpriseBatchProjectIsolation(t *testing.T) {
	s, pack := enterpriseAccessFixture(t)
	pg := s.m.pg
	ctx := t.Context()
	var projectB string
	if err := pg.QueryRow(`SELECT id FROM ent_projects WHERE code=$1`, enterprise.ProjectB).Scan(&projectB); err != nil {
		t.Fatal(err)
	}
	foreignFinding, err := pg.AddFinding(0, 0, "foreign-batch-marker", "", "high", "", "", "worker", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.DeleteFinding(foreignFinding) })
	if _, err := pg.Exec(`INSERT INTO ent_project_findings(project_id,finding_id) VALUES($1,$2)`, projectB, foreignFinding); err != nil {
		t.Fatal(err)
	}
	foreignTask, err := pg.CreateTask("foreign batch assets", "", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.DeleteTask(foreignTask.ID) })
	if _, err := pg.Exec(`INSERT INTO ent_project_tasks(project_id,task_id) VALUES($1,$2)`, projectB, foreignTask.ID); err != nil {
		t.Fatal(err)
	}
	host := fmt.Sprintf("batch-%d.example.test", time.Now().UnixNano())
	foreignHost := "foreign-" + host
	var ownAsset, foreignAsset, foreignOnlyAsset int64
	for _, item := range []struct {
		kind, host string
		task       int64
		dest       *int64
	}{
		{"subdomain", host, pack.TaskID, &ownAsset}, {"service", host, foreignTask.ID, &foreignAsset}, {"subdomain", foreignHost, foreignTask.ID, &foreignOnlyAsset},
	} {
		if err := pg.QueryRow(`INSERT INTO assets(type,domain,task_ids) VALUES($1,$2,ARRAY[$3::bigint]) RETURNING id`, item.kind, item.host, item.task).Scan(item.dest); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM assets WHERE id=ANY($1::bigint[])`, []int64{ownAsset, foreignAsset, foreignOnlyAsset})
	})
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/batches", s.createBatch)
	mux.HandleFunc("GET /api/batches/{id}", s.getBatch)
	mux.HandleFunc("POST /api/batches/{id}/cancel", s.cancelBatch)
	h := s.requireAuth(mux)
	owner := enterpriseAccessToken(t, s, enterprise.UserAnalyst)
	zone := fmt.Sprintf("access-%d", time.Now().UnixNano())
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM batch_jobs WHERE zone=$1`, zone) })
	create := func(token, kind string, targets []string) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(map[string]any{"project_id": pack.ProjectID, "kind": kind, "targets": targets, "zone": zone, "shard_size": 10})
		return enterpriseAccessRequest(s, h, token, http.MethodPost, "/api/batches", string(raw))
	}
	for _, userID := range []string{enterprise.UserReader, enterprise.UserBiz, enterprise.UserReviewer} {
		rec := create(enterpriseAccessToken(t, s, userID), db.BatchKindFindingRetest, []string{strconv.FormatInt(pack.FindingID, 10)})
		if rec.Code != 403 {
			t.Fatalf("restricted batch creator %s: %d %s", userID, rec.Code, rec.Body.String())
		}
	}
	for _, item := range []struct{ kind, target string }{
		{db.BatchKindFindingRetest, strconv.FormatInt(foreignFinding, 10)}, {db.BatchKindAssetRecon, foreignHost},
	} {
		rec := create(owner, item.kind, []string{item.target})
		if rec.Code != 404 {
			t.Fatalf("foreign target %s: %d %s", item.kind, rec.Code, rec.Body.String())
		}
	}
	rec := create(owner, db.BatchKindAssetRecon, []string{host})
	if rec.Code != 201 {
		t.Fatalf("own asset create: %d %s", rec.Code, rec.Body.String())
	}
	var response struct {
		Batch db.BatchJob `json:"batch"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	shard, err := pg.ClaimBatchShard(ctx, "project-access", zone, time.Minute)
	if err != nil || shard == nil {
		t.Fatalf("claim: %v %v", shard, err)
	}
	// A worker without enterprise HTTP mode must enforce the persisted project.
	worker := &Server{m: &Manager{pg: pg}}
	result, err := worker.executeBatchShard(ctx, *shard)
	if err != nil {
		t.Fatal(err)
	}
	var assetResult struct {
		Items []struct {
			Assets []struct {
				ID int64 `json:"id"`
			} `json:"assets"`
		} `json:"items"`
	}
	if err := json.Unmarshal(result, &assetResult); err != nil {
		t.Fatal(err)
	}
	if len(assetResult.Items) != 1 || len(assetResult.Items[0].Assets) != 1 || assetResult.Items[0].Assets[0].ID != ownAsset {
		t.Fatalf("scoped assets: %s", result)
	}
	if err := pg.CompleteBatchShard(ctx, shard.ID, "project-access", result); err != nil {
		t.Fatal(err)
	}
	if _, _, err := pg.TryFinalizeBatchJob(ctx, response.Batch.ID); err != nil {
		t.Fatal(err)
	}
	// Legacy saved snapshots are rebuilt rather than exposing a foreign row.
	legacy, _ := json.Marshal(map[string]any{"items": []map[string]any{{"target": host, "assets": []map[string]any{{"id": foreignAsset, "marker": "foreign-batch-marker"}}}}})
	if _, err := pg.Exec(`UPDATE batch_jobs SET reduced_summary=$2::jsonb WHERE id=$1`, response.Batch.ID, string(legacy)); err != nil {
		t.Fatal(err)
	}
	reader := enterpriseAccessToken(t, s, enterprise.UserReader)
	rec = enterpriseAccessRequest(s, h, reader, http.MethodGet, "/api/batches/"+response.Batch.ID, "")
	if rec.Code != 200 || bytes.Contains(rec.Body.Bytes(), []byte("foreign-batch-marker")) {
		t.Fatalf("legacy read: %d %s", rec.Code, rec.Body.String())
	}
	var readback struct {
		Batch struct {
			Reduced struct {
				Items []struct {
					Assets []struct {
						ID int64 `json:"id"`
					} `json:"assets"`
				} `json:"items"`
			} `json:"reduced_summary"`
		} `json:"batch"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &readback); err != nil {
		t.Fatal(err)
	}
	if len(readback.Batch.Reduced.Items) != 1 || len(readback.Batch.Reduced.Items[0].Assets) != 1 || readback.Batch.Reduced.Items[0].Assets[0].ID != ownAsset {
		t.Fatalf("legacy scope: %s", rec.Body.String())
	}
	rec = enterpriseAccessRequest(s, h, owner, http.MethodPost, "/api/batches/"+response.Batch.ID+"/cancel", "")
	if rec.Code != 200 || bytes.Contains(rec.Body.Bytes(), []byte("foreign-batch-marker")) {
		t.Fatalf("legacy cancellation read: %d %s", rec.Code, rec.Body.String())
	}
	// Community / non-enterprise servers must not send project_id through wantEnt
	// (401/403). Target membership checks stay enterprise-only.
	standalone := &Server{m: &Manager{pg: pg}}
	body, _ := json.Marshal(map[string]any{"project_id": pack.ProjectID, "kind": db.BatchKindAssetRecon, "targets": []string{host}, "zone": zone, "shard_size": 1})
	nonEnterprise := httptest.NewRecorder()
	standalone.createBatch(nonEnterprise, httptest.NewRequest(http.MethodPost, "/api/batches", bytes.NewReader(body)))
	if nonEnterprise.Code == http.StatusUnauthorized || nonEnterprise.Code == http.StatusForbidden {
		t.Fatalf("community project_id must not take wantEnt: %d %s", nonEnterprise.Code, nonEnterprise.Body.String())
	}
	if nonEnterprise.Code != http.StatusCreated {
		t.Fatalf("standalone project batch: %d %s", nonEnterprise.Code, nonEnterprise.Body.String())
	}
	var communityCreated struct {
		Batch struct {
			ID string `json:"id"`
		} `json:"batch"`
	}
	if err := json.Unmarshal(nonEnterprise.Body.Bytes(), &communityCreated); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM batch_jobs WHERE id=$1`, communityCreated.Batch.ID) })
	// A persisted out-of-project target is rejected again at execution time.
	bad, err := pg.CreateBatchJob(ctx, db.BatchCreate{ProjectID: pack.ProjectID, CreatedBy: enterprise.UserAnalyst, Kind: db.BatchKindFindingRetest, Zone: zone, ShardSize: 1, Targets: []string{strconv.FormatInt(foreignFinding, 10)}})
	if err != nil {
		t.Fatal(err)
	}
	targets, _ := json.Marshal([]string{strconv.FormatInt(foreignFinding, 10)})
	if raw, err := worker.executeBatchShard(ctx, db.BatchShard{BatchID: bad.ID, Targets: targets}); err == nil || len(raw) > 0 {
		t.Fatalf("foreign stored target: %s %v", raw, err)
	}
}

func TestEnterpriseBatchRechecksAccessAndDerivesVerdict(t *testing.T) {
	s, pack := enterpriseAccessFixture(t)
	pg, ctx := s.m.pg, t.Context()
	targets, _ := json.Marshal([]string{strconv.FormatInt(pack.FindingID, 10)})
	job, err := pg.CreateBatchJob(ctx, db.BatchCreate{ProjectID: pack.ProjectID, CreatedBy: enterprise.UserAnalyst, Kind: db.BatchKindFindingRetest, Zone: "access-recheck", ShardSize: 1, Targets: []string{strconv.FormatInt(pack.FindingID, 10)}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM batch_jobs WHERE id=$1`, job.ID) })
	worker := &Server{m: &Manager{pg: pg}}
	shard := db.BatchShard{BatchID: job.ID, Targets: targets}
	for _, tc := range []struct{ status, want string }{
		{"fixed", "passed"}, {"resolved", "passed"}, {"closed", "passed"}, {"已修复", "passed"}, {"pending", "open"},
	} {
		if _, err := pg.Exec(`UPDATE findings SET status=$1 WHERE id=$2`, tc.status, pack.FindingID); err != nil {
			t.Fatal(err)
		}
		raw, err := worker.executeBatchShard(ctx, shard)
		if err != nil {
			t.Fatal(err)
		}
		var result struct {
			Items []struct {
				Verdict string `json:"verdict"`
				Status  string `json:"status"`
			} `json:"items"`
		}
		if err := json.Unmarshal(raw, &result); err != nil {
			t.Fatal(err)
		}
		if len(result.Items) != 1 || result.Items[0].Verdict != tc.want || result.Items[0].Status != tc.status {
			t.Fatalf("status %s: want verdict=%s, got %s", tc.status, tc.want, raw)
		}
	}
	for _, change := range []struct{ name, apply, restore string }{
		{"inactive", `UPDATE ent_users SET employment='inactive' WHERE id='usr-analyst'`, `UPDATE ent_users SET employment='active' WHERE id='usr-analyst'`},
		{"readonly", `UPDATE ent_members SET post='reader' WHERE user_id='usr-analyst'`, `UPDATE ent_members SET post='employee' WHERE user_id='usr-analyst'`},
		{"archived", `UPDATE ent_projects SET status='archived' WHERE id=$1`, `UPDATE ent_projects SET status='active' WHERE id=$1`},
	} {
		t.Run(change.name, func(t *testing.T) {
			args := []any{}
			if change.name == "archived" {
				args = append(args, pack.ProjectID)
			}
			if _, err := pg.Exec(change.apply, args...); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if _, err := pg.Exec(change.restore, args...); err != nil {
					t.Error(err)
				}
			}()
			if raw, err := worker.executeBatchShard(ctx, shard); err == nil || len(raw) > 0 {
				t.Fatalf("revoked job produced result: %s %v", raw, err)
			}
		})
	}
}
