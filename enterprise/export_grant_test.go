package enterprise

import (
	"context"
	"testing"
	"time"
)

func TestHasExportOriginalGrantsRequiresExportIntersection(t *testing.T) {
	now := time.Now()
	active := func(action string) OriginalGrant {
		return OriginalGrant{Action: action, Status: "active", ExpiresAt: now.Add(time.Hour)}
	}

	if hasExportOriginalGrants([]OriginalGrant{active(ViewOriginal), active(ViewCredential)}, true, now) {
		t.Fatal("view grants alone must not authorize export")
	}
	if hasExportOriginalGrants([]OriginalGrant{active(ExportOriginal)}, false, now) {
		t.Fatal("export without view_original must fail")
	}
	if hasExportOriginalGrants([]OriginalGrant{active(ExportOriginal), active(ViewOriginal)}, true, now) {
		t.Fatal("credentialed original still needs view_credential for export")
	}
	if !hasExportOriginalGrants([]OriginalGrant{active(ExportOriginal), active(ViewOriginal)}, false, now) {
		t.Fatal("export∩view should allow non-credential original")
	}
	if !hasExportOriginalGrants([]OriginalGrant{
		active(ExportOriginal), active(ViewOriginal), active(ViewCredential),
	}, true, now) {
		t.Fatal("full intersection should allow credentialed export")
	}
	if hasOriginalGrants([]OriginalGrant{active(ViewOriginal)}, false, now) &&
		hasExportOriginalGrants([]OriginalGrant{active(ViewOriginal)}, false, now) {
		t.Fatal("view-only must not satisfy export grants")
	}
}

func TestFilterFindingsAuthorizedForExportSubset(t *testing.T) {
	svc := testService(t)
	ctx := context.Background()
	admin := svc.as(t, UserAdmin)
	sample, err := svc.ImportSample(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.EnsureWorkRoster(ctx); err != nil {
		t.Fatal(err)
	}
	analyst := svc.as(t, UserAnalyst)

	var plainFinding, viewOnlyFinding, exportOKFinding, noOrigFinding int64
	for _, dest := range []*int64{&plainFinding, &viewOnlyFinding, &exportOKFinding, &noOrigFinding} {
		if err := svc.DB.QueryRowContext(ctx, `
			INSERT INTO findings (name, severity, status, summary) VALUES ('export-filter','info','open','t')
			RETURNING id`).Scan(dest); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.DB.ExecContext(ctx, `
			INSERT INTO ent_project_findings (project_id, finding_id) VALUES ($1,$2)`,
			sample.ProjectAID, *dest); err != nil {
			t.Fatal(err)
		}
	}

	insertOriginal := func(id string, findingID int64, requiresCred bool) {
		t.Helper()
		path := svc.Restricted + "/" + id + ".bin"
		if _, err := svc.DB.ExecContext(ctx, `
			INSERT INTO ent_originals (id, project_id, finding_id, filename, sha256, storage_path, contains_credentials)
			VALUES ($1,$2,$3,'x.bin',$4,$5,$6)`,
			id, sample.ProjectAID, findingID, Hash([]byte(id)), path, requiresCred); err != nil {
			t.Fatal(err)
		}
	}
	insertOriginal("orig-view-only", viewOnlyFinding, false)
	insertOriginal("orig-export-ok", exportOKFinding, false)
	insertOriginal("orig-plain-cred", plainFinding, true)

	grant := func(originalID string, actions ...string) {
		t.Helper()
		exp := time.Now().Add(2 * time.Hour)
		for _, action := range actions {
			if _, err := svc.DB.ExecContext(ctx, `
				INSERT INTO ent_original_grants (id, request_id, original_id, user_id, action, expires_at)
				VALUES ($1,$2,$3,$4,$5,$6)`,
				newID(), "req-"+originalID+"-"+action, originalID, analyst.ID, action, exp); err != nil {
				t.Fatal(err)
			}
		}
	}
	grant("orig-view-only", ViewOriginal)
	grant("orig-export-ok", ViewOriginal, ExportOriginal)
	grant("orig-plain-cred", ViewOriginal, ViewCredential) // view only, no export

	allowed, err := svc.FilterFindingsAuthorizedForExport(ctx, analyst, []int64{
		viewOnlyFinding, exportOKFinding, plainFinding, noOrigFinding,
	})
	if err != nil {
		t.Fatal(err)
	}
	got := map[int64]bool{}
	for _, id := range allowed {
		got[id] = true
	}
	if !got[exportOKFinding] {
		t.Fatal("export∩view finding missing from authorized set")
	}
	if !got[noOrigFinding] {
		t.Fatal("finding without originals should remain exportable")
	}
	if got[viewOnlyFinding] || got[plainFinding] {
		t.Fatalf("view-only findings leaked into export set: %v", allowed)
	}

	if err := svc.AuthorizeFindingTrafficExport(ctx, analyst, exportOKFinding); err != nil {
		t.Fatalf("traffic export should allow export∩view finding: %v", err)
	}
	if err := svc.AuthorizeFindingTrafficExport(ctx, analyst, viewOnlyFinding); err == nil {
		t.Fatal("traffic export must reject view-only grant")
	}
	if err := svc.AuthorizeFindingTrafficExport(ctx, analyst, noOrigFinding); err != nil {
		t.Fatalf("traffic export should allow finding without originals: %v", err)
	}
}
