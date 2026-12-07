package enterprise

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// BootstrapAdmin is an offline, one-time grant to the configured issuer and subject.
// An exact repeat is harmless. A disabled or revoked grant cannot be revived here.
func (s *Service) BootstrapAdmin(ctx context.Context, issuer, subject, name string) error {
	name = strings.TrimSpace(name)
	if issuer == "" || strings.TrimSpace(subject) == "" || name == "" {
		return errors.New("必须指定正式身份源、OIDC subject 和管理员姓名")
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `LOCK TABLE ent_init_grants IN SHARE ROW EXCLUSIVE MODE`); err != nil {
			return err
		}
		u, err := bindIdentity(ctx, tx, issuer, subject)
		if err != nil {
			return err
		}
		u, err = scanUser(tx.QueryRowContext(ctx, `SELECT `+userCols+` FROM ent_users WHERE id=$1 FOR UPDATE`, u.ID))
		if err != nil {
			return err
		}
		var grantedID string
		err = tx.QueryRowContext(ctx, `SELECT grantee_id FROM ent_init_grants WHERE id='oidc-bootstrap' AND status='approved'`).Scan(&grantedID)
		if err == nil {
			if grantedID == u.ID && u.Platform() && u.Gate() == "ready" {
				if u.Name == name {
					return nil
				}
				return errors.New("首次管理员已预置但姓名不一致；首次 SSO 前请使用 -replace-issuer 与 -replace-subject 更正")
			}
			return errors.New("首次管理员授权已使用")
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var hasAdmin, otherIdentity bool
		if err := tx.QueryRowContext(ctx, `SELECT (EXISTS(SELECT 1 FROM ent_users WHERE platform_role='admin') OR EXISTS(SELECT 1 FROM ent_audit WHERE action='admin_bootstrapped')),
			EXISTS(SELECT 1 FROM ent_identities WHERE user_id=$1 AND (issuer<>$2 OR subject<>$3))`,
			u.ID, issuer, subject).Scan(&hasAdmin, &otherIdentity); err != nil {
			return err
		}
		if hasAdmin || u.Gate() == "disabled" || otherIdentity {
			return errors.New("已有管理员，或指定账号已停用或绑定了其他 OIDC 身份")
		}
		prior, err := activateBootstrapUser(ctx, tx, u, name)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO ent_init_grants
			(id,status,approved_by,grantee_id,note,bootstrap_assigned_at,previous_directory)
			VALUES ('oidc-bootstrap','approved','deployment',$1,'本机部署管理员预置实名 OIDC 身份',clock_timestamp(),$2::jsonb)`, u.ID, prior); err != nil {
			return err
		}
		return s.audit(ctx, tx, "", "deployment", "admin_bootstrapped", "本机初始化", "预置首位平台管理员", "user", u.ID, "", nil)
	})
}

// Keep the previous directory state so transferring an unused grant does not
// invalidate an existing employee or leave a newly verified typo active.
func activateBootstrapUser(ctx context.Context, tx *sql.Tx, user User, name string) (string, error) {
	prior, err := json.Marshal(map[string]string{"display_name": user.Name, "directory_status": user.DirectoryStatus, "employment": user.Employment})
	if err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE ent_users SET display_name=$2,directory_status='verified',
		employment='active',platform_role='admin',directory_version=directory_version+1 WHERE id=$1`, user.ID, name); err != nil {
		return "", err
	}
	_, err = tx.ExecContext(ctx, `UPDATE ent_sessions SET revoked_at=clock_timestamp() WHERE user_id=$1 AND revoked_at IS NULL`, user.ID)
	return string(prior), err
}

type OIDCIdentity struct {
	Issuer  string `json:"issuer"`
	Subject string `json:"subject"`
}

// CorrectBootstrapAdmin is an offline compare-and-swap on the unused grant.
// It also permits correcting a display-name typo on the same identity before first SSO.
func (s *Service) CorrectBootstrapAdmin(ctx context.Context, old, next OIDCIdentity, name string) error {
	name = strings.TrimSpace(name)
	old.Subject = strings.TrimSpace(old.Subject)
	next.Subject = strings.TrimSpace(next.Subject)
	if old.Issuer == "" || old.Subject == "" || next.Issuer == "" || next.Subject == "" || name == "" {
		return errors.New("请指定原身份和更正后的完整 OIDC 身份及实名")
	}
	change, err := json.Marshal(struct {
		From OIDCIdentity
		To   OIDCIdentity
		Name string `json:"name,omitempty"`
	}{From: old, To: next, Name: name})
	if err != nil {
		return err
	}
	legacyChange, err := json.Marshal(struct{ From, To OIDCIdentity }{old, next})
	if err != nil {
		return err
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `LOCK TABLE ent_init_grants IN SHARE ROW EXCLUSIVE MODE`); err != nil {
			return err
		}
		var sourceID, sourceName string
		var consumed bool
		err := tx.QueryRowContext(ctx, `SELECT g.grantee_id, u.display_name, g.first_sso_at IS NOT NULL OR EXISTS (
			SELECT 1 FROM ent_sessions s WHERE s.user_id=g.grantee_id AND s.created_at>=COALESCE(g.bootstrap_assigned_at,g.created_at))
			FROM ent_init_grants g JOIN ent_users u ON u.id=g.grantee_id
			WHERE g.id='oidc-bootstrap' AND g.status='approved' AND u.platform_role='admin'
			AND u.directory_status='verified' AND u.employment='active' FOR UPDATE OF g,u`).Scan(&sourceID, &sourceName, &consumed)
		if errors.Is(err, sql.ErrNoRows) || consumed {
			return errors.New("首次管理员已登录或预置授权失效，更正未执行")
		}
		if err != nil {
			return err
		}
		var current OIDCIdentity
		// Bootstrap accepts a single exact identity. Ambiguous legacy rows need directory review.
		var identities int
		if err := tx.QueryRowContext(ctx, `SELECT count(*),COALESCE(min(issuer),''),COALESCE(min(subject),'')
			FROM ent_identities WHERE user_id=$1`, sourceID).Scan(&identities, &current.Issuer, &current.Subject); err != nil {
			return err
		}
		if identities != 1 {
			return errors.New("预置账号的 OIDC 绑定不唯一")
		}
		if current == next && sourceName == name {
			if old == next {
				return nil
			}
			var repeated bool
			err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM ent_audit WHERE action='admin_bootstrap_corrected'
				AND subject_id=$1 AND structured_reason IN ($2,$3))`, sourceID, string(change), string(legacyChange)).Scan(&repeated)
			if err != nil {
				return err
			}
			if repeated {
				return nil
			}
		}
		if current != old {
			return errors.New("原 issuer 与 subject 没有匹配当前预置身份")
		}
		if old == next {
			if _, err := tx.ExecContext(ctx, `UPDATE ent_users SET display_name=$2,directory_version=directory_version+1 WHERE id=$1`, sourceID, name); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE ent_sessions SET revoked_at=clock_timestamp() WHERE user_id=$1 AND revoked_at IS NULL`, sourceID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE ent_init_grants SET bootstrap_assigned_at=clock_timestamp() WHERE id='oidc-bootstrap'`); err != nil {
				return err
			}
			return s.audit(ctx, tx, "", "deployment", "admin_bootstrap_corrected", string(change), "首次 SSO 前更正预置管理员姓名", "user", sourceID, "", nil)
		}
		dest, err := bindIdentity(ctx, tx, next.Issuer, next.Subject)
		if err != nil {
			return err
		}
		dest, err = scanUser(tx.QueryRowContext(ctx, `SELECT `+userCols+` FROM ent_users WHERE id=$1 FOR UPDATE`, dest.ID))
		if err != nil {
			return err
		}
		var aliases bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM ent_identities WHERE user_id=$1 AND (issuer<>$2 OR subject<>$3))`, dest.ID, next.Issuer, next.Subject).Scan(&aliases); err != nil {
			return err
		}
		if dest.Platform() || dest.Gate() == "disabled" || aliases {
			return errors.New("目标账号已停用、已有平台职责或绑定了其他身份")
		}
		// Older grants lack previous_directory. Preserve existing directory rows;
		// a standalone bootstrap identity returns to pending verification.
		if _, err := tx.ExecContext(ctx, `UPDATE ent_users u SET platform_role='',directory_version=directory_version+1,
			display_name=COALESCE(g.previous_directory->>'display_name',CASE WHEN u.external_id IS NULL THEN '未核验用户' ELSE u.display_name END),
			directory_status=COALESCE(g.previous_directory->>'directory_status',CASE WHEN u.external_id IS NULL THEN 'pending_bind' ELSE u.directory_status END),
			employment=COALESCE(g.previous_directory->>'employment',CASE WHEN u.external_id IS NULL THEN 'inactive' ELSE u.employment END)
			FROM ent_init_grants g WHERE g.id='oidc-bootstrap' AND u.id=g.grantee_id`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE ent_sessions SET revoked_at=clock_timestamp() WHERE user_id=$1 AND revoked_at IS NULL`, sourceID); err != nil {
			return err
		}
		prior, err := activateBootstrapUser(ctx, tx, dest, name)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE ent_init_grants SET grantee_id=$1,previous_directory=$2::jsonb,
			bootstrap_assigned_at=clock_timestamp() WHERE id='oidc-bootstrap'`, dest.ID, prior); err != nil {
			return err
		}
		return s.audit(ctx, tx, "", "deployment", "admin_bootstrap_corrected", string(change), "首次 SSO 前更正预置管理员身份", "user", dest.ID, "", nil)
	})
}

type NewProject struct {
	Code         string `json:"code"`
	Name         string `json:"name"`
	OwnerSubject string `json:"owner_subject"`
	OwnerName    string `json:"owner_name"`
}

func (s *Service) CreateProject(ctx context.Context, actor Actor, issuer string, in NewProject) (ProjectBrief, error) {
	if !actor.Platform() || actor.Gate() != "ready" {
		return ProjectBrief{}, fail(403, "forbidden", "仅平台管理员可以创建项目", nil)
	}
	code, name, ownerName := normalizeCode(in.Code), strings.TrimSpace(in.Name), strings.TrimSpace(in.OwnerName)
	if issuer == "" || code == "" || name == "" || ownerName == "" || strings.TrimSpace(in.OwnerSubject) == "" {
		return ProjectBrief{}, fail(400, "invalid_request", "项目编号、名称、负责人姓名及 OIDC subject 均为必填", nil)
	}
	project := ProjectBrief{ID: newID(), Code: code, Name: name}
	err := s.tx(ctx, func(tx *sql.Tx) error {
		// Serialize the first-project decision with other project inserts, including
		// the sample importer. Acquire the grant lock in the same order as login.
		if _, err := tx.ExecContext(ctx, `LOCK TABLE ent_init_grants,ent_projects IN SHARE ROW EXCLUSIVE MODE`); err != nil {
			return err
		}
		// Keep a concurrent directory revocation ordered with this grant.
		var adminID string
		err := tx.QueryRowContext(ctx, `SELECT id FROM ent_users WHERE id=$1 AND platform_role='admin'
			AND directory_status='verified' AND employment='active' FOR SHARE`, actor.ID).Scan(&adminID)
		if errors.Is(err, sql.ErrNoRows) {
			return fail(403, "forbidden", "平台管理员授权已失效", nil)
		}
		if err != nil {
			return err
		}
		// The owner must already have proved control of this identity by signing in.
		owner, err := scanUser(tx.QueryRowContext(ctx, `SELECT `+userCols+` FROM ent_users WHERE id=(
			SELECT user_id FROM ent_identities WHERE issuer=$1 AND subject=$2 AND last_sso_at IS NOT NULL) FOR UPDATE`, issuer, in.OwnerSubject))
		if errors.Is(err, sql.ErrNoRows) {
			return fail(409, "unknown_owner", "请负责人先用企业 SSO 登录一次，再核对其 subject", nil)
		}
		if err != nil {
			return err
		}
		if owner.Platform() {
			var firstSelf bool
			if owner.ID == actor.ID {
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM ent_init_grants
					WHERE id='oidc-bootstrap' AND status='approved' AND grantee_id=$1 AND first_sso_at IS NOT NULL
					AND first_project_at IS NULL) AND NOT EXISTS(SELECT 1 FROM ent_projects)
					AND NOT EXISTS(SELECT 1 FROM ent_audit WHERE action='project_created')`, actor.ID).Scan(&firstSelf); err != nil {
					return err
				}
			}
			if !firstSelf {
				return fail(409, "invalid_owner", "仅首次开通时预置管理员可兼任首个项目负责人", nil)
			}
		}
		if owner.Gate() == "disabled" {
			return fail(409, "invalid_owner", "请选择在职的非平台管理员作为负责人", nil)
		}
		if owner.Gate() == "pending_bind" {
			if _, err := tx.ExecContext(ctx, `UPDATE ent_users SET display_name=$2,directory_status='verified',
				employment='active',directory_version=directory_version+1 WHERE id=$1`, owner.ID, ownerName); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE ent_sessions SET revoked_at=now() WHERE user_id=$1 AND revoked_at IS NULL`, owner.ID); err != nil {
				return err
			}
		} else if owner.Name != ownerName {
			return fail(409, "owner_name_mismatch", "负责人姓名与企业目录不符", nil)
		}
		err = tx.QueryRowContext(ctx, `INSERT INTO ent_projects (id,code,name,status) VALUES ($1,$2,$3,'active')
			ON CONFLICT (code) DO NOTHING RETURNING id`, project.ID, code, name).Scan(&project.ID)
		if errors.Is(err, sql.ErrNoRows) {
			return fail(409, "duplicate_code", "项目编号已存在", nil)
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO ent_members(project_id,user_id,role) VALUES ($1,$2,'owner')`, project.ID, owner.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO ent_duties(id,project_id,user_id,duty,granted_by,grant_ref)
			VALUES ($1,$2,$3,'approve',$4,'project-created')`, newID(), project.ID, owner.ID, actor.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE ent_init_grants SET first_project_at=clock_timestamp()
			WHERE id='oidc-bootstrap' AND first_project_at IS NULL`); err != nil {
			return err
		}
		return s.audit(ctx, tx, project.ID, actor.ID, "project_created", "平台管理员任命", "创建项目并任命负责人", "user", owner.ID, "", nil)
	})
	if err != nil {
		return ProjectBrief{}, err
	}
	return project, nil
}

type DirectoryAccount struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	Subject         string `json:"subject"`
	DirectoryStatus string `json:"directory_status"`
	Employment      string `json:"employment"`
	Gate            string `json:"gate"`
	LastSSOAt       string `json:"last_sso_at,omitempty"`
}

type VerifyUserInput struct {
	Subject string `json:"subject"`
	Name    string `json:"name"`
	Status  string `json:"status"`
}

func (s *Service) ListDirectoryUsers(ctx context.Context, actor Actor, issuer string) ([]DirectoryAccount, error) {
	if !actor.Platform() || actor.Gate() != "ready" {
		return nil, fail(403, "forbidden", "仅平台管理员可以管理企业目录", nil)
	}
	if issuer == "" {
		return nil, fail(400, "invalid_request", "未配置正式企业身份源", nil)
	}
	rows, err := s.DB.QueryContext(ctx, `
		SELECT u.id, u.display_name, i.subject, u.directory_status, u.employment, i.last_sso_at
		FROM ent_users u
		JOIN ent_identities i ON i.user_id=u.id AND i.issuer=$1
		WHERE u.platform_role=''
		ORDER BY CASE u.directory_status WHEN 'pending_bind' THEN 0 WHEN 'verified' THEN 1 ELSE 2 END,
		         i.last_sso_at DESC NULLS LAST, u.display_name, u.id
		LIMIT 200`, issuer)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DirectoryAccount{}
	for rows.Next() {
		var u User
		var subject string
		var lastSSO sql.NullTime
		if err := rows.Scan(&u.ID, &u.Name, &subject, &u.DirectoryStatus, &u.Employment, &lastSSO); err != nil {
			return nil, err
		}
		acc := DirectoryAccount{
			ID:              u.ID,
			Name:            u.Name,
			Subject:         subject,
			DirectoryStatus: u.DirectoryStatus,
			Employment:      u.Employment,
			Gate:            u.Gate(),
		}
		if lastSSO.Valid {
			acc.LastSSOAt = lastSSO.Time.UTC().Format(time.RFC3339)
		}
		out = append(out, acc)
	}
	return out, rows.Err()
}

// VerifyDirectoryUser lets a platform administrator verify a pending SSO employee,
// disable a departed employee, or restore a disabled employee in production OIDC mode.
func (s *Service) VerifyDirectoryUser(ctx context.Context, actor Actor, issuer string, in VerifyUserInput) (DirectoryAccount, error) {
	if !actor.Platform() || actor.Gate() != "ready" {
		return DirectoryAccount{}, fail(403, "forbidden", "仅平台管理员可以管理企业目录", nil)
	}
	subject := strings.TrimSpace(in.Subject)
	name := strings.TrimSpace(in.Name)
	status := strings.TrimSpace(in.Status)
	if status == "" {
		status = "active"
	}
	if issuer == "" || subject == "" || (status != "active" && status != "disabled") {
		return DirectoryAccount{}, fail(400, "invalid_request", "请指定有效的 OIDC subject 与目录状态", nil)
	}
	if status == "active" && name == "" {
		return DirectoryAccount{}, fail(400, "invalid_request", "核验或恢复在职身份时必须填写实名", nil)
	}
	var out DirectoryAccount
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var adminID string
		err := tx.QueryRowContext(ctx, `SELECT id FROM ent_users WHERE id=$1 AND platform_role='admin'
			AND directory_status='verified' AND employment='active' FOR SHARE`, actor.ID).Scan(&adminID)
		if errors.Is(err, sql.ErrNoRows) {
			return fail(403, "forbidden", "平台管理员授权已失效", nil)
		}
		if err != nil {
			return err
		}
		var target User
		var lastSSO sql.NullTime
		err = tx.QueryRowContext(ctx, `SELECT u.id, u.display_name, u.directory_status, u.employment, u.platform_role, i.last_sso_at
			FROM ent_users u
			JOIN ent_identities i ON i.user_id=u.id
			WHERE i.issuer=$1 AND i.subject=$2 AND i.last_sso_at IS NOT NULL
			FOR UPDATE OF u`, issuer, subject).Scan(
			&target.ID, &target.Name, &target.DirectoryStatus, &target.Employment, &target.PlatformRole, &lastSSO,
		)
		if errors.Is(err, sql.ErrNoRows) {
			return fail(409, "unknown_subject", "请该员工先用企业 SSO 登录一次，再核对其 subject", nil)
		}
		if err != nil {
			return err
		}
		if target.Platform() {
			return fail(409, "invalid_subject", "不能在此变更平台管理员状态", nil)
		}
		if status == "active" {
			if target.DirectoryStatus == "verified" && target.Employment == "active" && target.Name == name {
				out = DirectoryAccount{
					ID: target.ID, Name: target.Name, Subject: subject,
					DirectoryStatus: target.DirectoryStatus, Employment: target.Employment, Gate: target.Gate(),
				}
				if lastSSO.Valid {
					out.LastSSOAt = lastSSO.Time.UTC().Format(time.RFC3339)
				}
				return nil
			}
			action, summary := "directory_user_verified", "核验企业 SSO 员工身份 "+name
			if target.Gate() == "disabled" {
				action, summary = "directory_user_restored", "恢复企业目录员工在职状态 "+name
			} else if target.DirectoryStatus == "verified" {
				action, summary = "directory_user_updated", "更新企业目录员工实名 "+name
			}
			if _, err := tx.ExecContext(ctx, `UPDATE ent_users SET display_name=$2,directory_status='verified',
				employment='active',directory_version=directory_version+1 WHERE id=$1`, target.ID, name); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE ent_sessions SET revoked_at=clock_timestamp() WHERE user_id=$1 AND revoked_at IS NULL`, target.ID); err != nil {
				return err
			}
			target.Name, target.DirectoryStatus, target.Employment = name, "verified", "active"
			out = DirectoryAccount{
				ID: target.ID, Name: target.Name, Subject: subject,
				DirectoryStatus: target.DirectoryStatus, Employment: target.Employment, Gate: target.Gate(),
			}
			if lastSSO.Valid {
				out.LastSSOAt = lastSSO.Time.UTC().Format(time.RFC3339)
			}
			return s.audit(ctx, tx, "", actor.ID, action, subject, summary, "user", target.ID, "", nil)
		}
		if target.Gate() == "pending_bind" && name == "" {
			name = target.Name
		} else if name == "" {
			name = target.Name
		}
		if target.DirectoryStatus == "disabled" && target.Employment == "inactive" {
			out = DirectoryAccount{
				ID: target.ID, Name: target.Name, Subject: subject,
				DirectoryStatus: target.DirectoryStatus, Employment: target.Employment, Gate: target.Gate(),
			}
			if lastSSO.Valid {
				out.LastSSOAt = lastSSO.Time.UTC().Format(time.RFC3339)
			}
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE ent_users SET display_name=$2,directory_status='disabled',
			employment='inactive',directory_version=directory_version+1 WHERE id=$1`, target.ID, name); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE ent_sessions SET revoked_at=clock_timestamp() WHERE user_id=$1 AND revoked_at IS NULL`, target.ID); err != nil {
			return err
		}
		target.Name, target.DirectoryStatus, target.Employment = name, "disabled", "inactive"
		out = DirectoryAccount{
			ID: target.ID, Name: target.Name, Subject: subject,
			DirectoryStatus: target.DirectoryStatus, Employment: target.Employment, Gate: target.Gate(),
		}
		if lastSSO.Valid {
			out.LastSSOAt = lastSSO.Time.UTC().Format(time.RFC3339)
		}
		return s.audit(ctx, tx, "", actor.ID, "directory_user_disabled", subject, "停用企业目录账号 "+target.Name, "user", target.ID, "", nil)
	})
	if err != nil {
		return DirectoryAccount{}, err
	}
	return out, nil
}
