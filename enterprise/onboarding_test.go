package enterprise

import (
	"errors"
	"sync"
	"testing"
)

func TestProductionOnboarding(t *testing.T) {
	s := emptyTestService(t)
	ctx := t.Context()
	const issuer = "https://sso.example.test"
	pending, err := s.BindLogin(ctx, issuer, "admin-id")
	if err != nil || pending.Gate() != "pending_bind" {
		t.Fatalf("first login: %v %v", pending, err)
	}
	oldSession, _, err := s.StartSession(ctx, pending.ID)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.BootstrapAdmin(ctx, issuer, "admin-id", "平台管理员"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if _, err := s.TouchSession(ctx, oldSession); err == nil {
		t.Fatal("old session inherited bootstrap grant")
	}
	admin, err := s.BindLogin(ctx, issuer, "admin-id")
	if err != nil || !admin.Platform() || admin.ID != pending.ID {
		t.Fatalf("admin: %v %v", admin, err)
	}
	if err := s.BootstrapAdmin(ctx, issuer, "other", "其他员工"); err == nil {
		t.Fatal("second bootstrap succeeded")
	}
	other, err := s.BindLogin(ctx, "https://other.example.test", "admin-id")
	if err != nil || other.Platform() {
		t.Fatalf("wrong issuer: %v %v", other, err)
	}
	in := NewProject{Code: "proj-1", Name: "试点项目", OwnerSubject: "owner-id", OwnerName: "负责人"}
	if _, err := s.CreateProject(ctx, Actor{User: admin}, issuer, in); err == nil {
		t.Fatal("assigned an unbound owner")
	}
	owner, _, _, err := s.StartSSOSession(ctx, issuer, in.OwnerSubject)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateProject(ctx, Actor{User: owner}, issuer, in); err == nil {
		t.Fatal("non-admin created project")
	}
	p, err := s.CreateProject(ctx, Actor{User: admin}, issuer, in)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateProject(ctx, Actor{User: admin}, issuer, in); err == nil {
		t.Fatal("duplicate project accepted")
	}
	if _, err := s.ProjectByID(ctx, Actor{User: admin}, p.ID); err == nil {
		t.Fatal("platform admin received project membership")
	}
	owner, err = s.BindLogin(ctx, issuer, in.OwnerSubject)
	if err != nil || owner.Gate() != "ready" {
		t.Fatalf("owner: %v %v", owner, err)
	}
	view, err := s.ProjectByID(ctx, Actor{User: owner}, p.ID)
	if err != nil || view.Role != "owner" {
		t.Fatalf("owner project: %v %v", view, err)
	}
	var audits int
	if err := s.DB.QueryRowContext(ctx, `SELECT count(*) FROM ent_audit WHERE action IN ('admin_bootstrapped','project_created')`).Scan(&audits); err != nil || audits != 2 {
		t.Fatalf("audit count=%d err=%v", audits, err)
	}
	if _, err := s.DB.ExecContext(ctx, `UPDATE ent_users SET directory_status='disabled' WHERE id=$1`, owner.ID); err != nil {
		t.Fatal(err)
	}
	in.Code = "project-2"
	var failure *Fail
	if _, err := s.CreateProject(ctx, Actor{User: admin}, issuer, in); !errors.As(err, &failure) || failure.Code != "invalid_owner" {
		t.Fatalf("disabled owner: %v", err)
	}
	if _, err := s.DB.ExecContext(ctx, `UPDATE ent_users SET platform_role='' WHERE id=$1`, admin.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.BootstrapAdmin(ctx, issuer, "admin-id", "平台管理员"); err == nil {
		t.Fatal("bootstrap restored revoked privileges")
	}
}

func TestBootstrapKeepsLegacyDirectoryBinding(t *testing.T) {
	s := emptyTestService(t)
	ctx := t.Context()
	const issuer, subject = "https://idp.example.test", "directory-id"
	if _, err := s.DB.ExecContext(ctx, `INSERT INTO ent_users(id,display_name,directory_status,employment,external_id)
		VALUES ('directory-user','管理员','verified','active',$1)`, subject); err != nil {
		t.Fatal(err)
	}
	if err := s.BootstrapAdmin(ctx, issuer, subject, "管理员"); err != nil {
		t.Fatal(err)
	}
	user, err := s.BindLogin(ctx, issuer, subject)
	if err != nil || user.ID != "directory-user" || user.ExternalID != subject || !user.Platform() {
		t.Fatalf("directory admin: %v %v", user, err)
	}
	other, err := s.BindLogin(ctx, "https://elsewhere.example.test", subject)
	if err != nil || other.ID == user.ID || other.Gate() != "pending_bind" {
		t.Fatalf("unrelated issuer: %v %v", other, err)
	}
}

func TestBootstrapCorrection(t *testing.T) {
	s := emptyTestService(t)
	ctx := t.Context()
	old := OIDCIdentity{"https://idp-old.test", "mistyped"}
	next := OIDCIdentity{"https://idp.test", "employee"}
	if err := s.BootstrapAdmin(ctx, old.Issuer, old.Subject, "管理员"); err != nil {
		t.Fatal(err)
	}
	target, sid, _, err := s.StartSSOSession(ctx, next.Issuer, next.Subject)
	if err != nil || target.Platform() {
		t.Fatalf("pending target: %v %v", target, err)
	}
	if err := s.CorrectBootstrapAdmin(ctx, OIDCIdentity{old.Issuer, "outdated"}, next, "管理员"); err == nil {
		t.Fatal("stale expectation transferred grant")
	}
	for range 2 {
		if err := s.CorrectBootstrapAdmin(ctx, old, next, "管理员"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.TouchSession(ctx, sid); err == nil {
		t.Fatal("existing session inherited corrected grant")
	}
	wrong, err := s.BindLogin(ctx, old.Issuer, old.Subject)
	if err != nil || wrong.Platform() || wrong.Gate() != "pending_bind" {
		t.Fatalf("old principal: %v %v", wrong, err)
	}
	var events int
	err = s.DB.QueryRowContext(ctx, `SELECT count(*) FROM ent_audit WHERE action='admin_bootstrap_corrected' AND actor_id='deployment'
		AND structured_reason::jsonb->'From'->>'subject'=$1 AND structured_reason::jsonb->'To'->>'issuer'=$2`, old.Subject, next.Issuer).Scan(&events)
	if err != nil || events != 1 {
		t.Fatalf("audit events=%d err=%v", events, err)
	}
	for range 2 {
		if err := s.CorrectBootstrapAdmin(ctx, next, next, "更正姓名管理员"); err != nil {
			t.Fatalf("same-identity name correction: %v", err)
		}
	}
	renamed, err := s.BindLogin(ctx, next.Issuer, next.Subject)
	if err != nil || renamed.Name != "更正姓名管理员" {
		t.Fatalf("renamed bootstrap user: %+v err=%v", renamed, err)
	}
	if err := s.BootstrapAdmin(ctx, next.Issuer, next.Subject, "不一致姓名"); err == nil {
		t.Fatal("bootstrap ignored mismatched name without replace flags")
	}
	if _, err := s.DB.ExecContext(ctx, `UPDATE ent_users SET platform_role='' WHERE id=$1`, target.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.CorrectBootstrapAdmin(ctx, next, old, "管理员"); err == nil {
		t.Fatal("transferred revoked grant")
	}
	if err := s.CorrectBootstrapAdmin(ctx, old, next, "管理员"); err == nil {
		t.Fatal("replayed revoked grant")
	}
}

func TestBootstrapCorrectionRacesLogin(t *testing.T) {
	s := emptyTestService(t)
	ctx := t.Context()
	old := OIDCIdentity{"https://idp.test", "old"}
	next := OIDCIdentity{old.Issuer, "new"}
	if err := s.BootstrapAdmin(ctx, old.Issuer, old.Subject, "管理员"); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	corrected := make(chan error, 1)
	go func() { <-start; corrected <- s.CorrectBootstrapAdmin(ctx, old, next, "管理员") }()
	close(start)
	user, _, _, err := s.StartSSOSession(ctx, old.Issuer, old.Subject)
	if err != nil {
		t.Fatal(err)
	}
	correctionErr := <-corrected
	if user.Platform() != (correctionErr != nil) {
		t.Fatalf("login/correction both won or neither won: role=%q err=%v", user.PlatformRole, correctionErr)
	}
	dest, err := s.BindLogin(ctx, next.Issuer, next.Subject)
	if err != nil || dest.Platform() != (correctionErr == nil) {
		t.Fatalf("destination: %v %v", dest, err)
	}
}

func TestSingleAdminFirstProjectIsOneTime(t *testing.T) {
	s := emptyTestService(t)
	ctx := t.Context()
	const issuer = "https://idp.test"
	if err := s.BootstrapAdmin(ctx, issuer, "solo", "管理员"); err != nil {
		t.Fatal(err)
	}
	admin, adminSID, _, err := s.StartSSOSession(ctx, issuer, "solo")
	if err != nil {
		t.Fatal(err)
	}
	beforeEntry, err := s.Entry(ctx, Actor{User: admin, SessionID: adminSID})
	if err != nil || beforeEntry.Kind != "admin" || beforeEntry.Href != "/enterprise/admin" {
		t.Fatalf("entry before first project: %+v err=%v", beforeEntry, err)
	}
	results := make(chan error, 2)
	for _, code := range []string{"A", "B"} {
		go func() {
			_, e := s.CreateProject(ctx, Actor{User: admin}, issuer, NewProject{Code: code, Name: code, OwnerName: admin.Name, OwnerSubject: "solo"})
			results <- e
		}()
	}
	var successes int
	for range 2 {
		e := <-results
		if e == nil {
			successes++
			continue
		}
		var fail *Fail
		if !errors.As(e, &fail) || fail.Code != "invalid_owner" {
			t.Fatal(e)
		}
	}
	if successes != 1 {
		t.Fatalf("self-owned projects=%d", successes)
	}
	afterEntry, err := s.Entry(ctx, Actor{User: admin, SessionID: adminSID})
	if err != nil || afterEntry.Kind != "admin" || afterEntry.Href != "/enterprise/admin" || afterEntry.Post != "admin" {
		t.Fatalf("platform admin entry after self-owned project=%+v err=%v", afterEntry, err)
	}
	if _, err := s.DB.ExecContext(ctx, `UPDATE ent_projects SET status='archived'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateProject(ctx, Actor{User: admin}, issuer, NewProject{Code: "C", Name: "第三个", OwnerName: admin.Name, OwnerSubject: "solo"}); err == nil {
		t.Fatal("archiving the first project reopened exception")
	}
}

func TestBootstrapCorrectionRequiresUnusedApprovedGrant(t *testing.T) {
	for _, mode := range []string{"revoked", "legacy session", "persistent login marker"} {
		t.Run(mode, func(t *testing.T) {
			s := emptyTestService(t)
			ctx := t.Context()
			original := OIDCIdentity{"https://idp.test", "original"}
			if err := s.BootstrapAdmin(ctx, original.Issuer, original.Subject, "管理员"); err != nil {
				t.Fatal(err)
			}
			user, err := s.BindLogin(ctx, original.Issuer, original.Subject)
			if err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "revoked":
				_, err = s.DB.ExecContext(ctx, `UPDATE ent_init_grants SET status='pending' WHERE id='oidc-bootstrap'`)
			case "legacy session":
				// The previous callback inserted a session without a first_sso_at column.
				_, _, err = s.StartSession(ctx, user.ID)
			case "persistent login marker":
				_, _, _, err = s.StartSSOSession(ctx, original.Issuer, original.Subject)
				if err == nil {
					_, err = s.DB.ExecContext(ctx, `DELETE FROM ent_sessions WHERE user_id=$1`, user.ID)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := s.CorrectBootstrapAdmin(ctx, original, OIDCIdentity{original.Issuer, "new"}, "新管理员"); err == nil {
				t.Fatal("protected grant was reassigned")
			}
			var changes int
			if err := s.DB.QueryRowContext(ctx, `SELECT count(*) FROM ent_audit WHERE action='admin_bootstrap_corrected'`).Scan(&changes); err != nil || changes != 0 {
				t.Fatalf("unexpected transfer: %d %v", changes, err)
			}
		})
	}
}
