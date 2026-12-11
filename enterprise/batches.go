package enterprise

import (
	"context"
	"strconv"
	"strings"

	"github.com/Autumn-27/artex/db"
)

// AuthorizeBatchTargets rejects a whole batch when any target is outside its
// project. Handlers also scope their actual queries, so a later association
// change cannot make a global lookup disclose another project's records.
func (s *Service) AuthorizeBatchTargets(ctx context.Context, a Actor, projectID, kind string, targets []string) error {
	if err := s.AuthorizeBatch(ctx, a, projectID, true); err != nil {
		return err
	}
	for _, raw := range targets {
		target := strings.TrimSpace(raw)
		if target == "" {
			continue // CreateBatchJob drops empty entries before fan-out.
		}
		var allowed bool
		switch kind {
		case db.BatchKindFindingRetest:
			id, err := strconv.ParseInt(target, 10, 64)
			if err != nil || id <= 0 {
				return fail(400, "invalid_target", "批次目标格式无效", nil)
			}
			if err := s.DB.QueryRowContext(ctx, `SELECT EXISTS (
SELECT 1 FROM ent_project_findings p
JOIN findings f ON f.id=p.finding_id
WHERE p.project_id=$1 AND f.id=$2)`, projectID, id).Scan(&allowed); err != nil {
				return err
			}
		case db.BatchKindAssetRecon:
			if err := s.DB.QueryRowContext(ctx, `SELECT EXISTS (
SELECT 1 FROM assets a
JOIN task_asset_links link ON link.asset_id=a.id
JOIN ent_project_tasks p ON p.task_id=link.task_id AND p.project_id=$1
JOIN tasks t ON t.id=p.task_id AND t.deleted_at IS NULL
WHERE a.domain=$2 OR a.root_domain=$2 OR a.ip=$2 OR a.url=$2)`, projectID, target).Scan(&allowed); err != nil {
				return err
			}
		default:
			return fail(400, "invalid_kind", "批次类型无效", nil)
		}
		if !allowed {
			return fail(404, "not_found", "找不到批次目标", nil)
		}
	}
	return nil
}

// AuthorizeBatchExecution re-checks a persisted job without relying on an HTTP
// session or the worker's ARTEX_ENTERPRISE setting. Revoked employees, archived
// projects and reassigned targets must not keep receiving queued results.
func (s *Service) AuthorizeBatchExecution(ctx context.Context, actorID, projectID, kind string, targets []string) error {
	return s.AuthorizeBatchTargets(ctx, Actor{User: User{ID: actorID}, SessionProject: projectID}, projectID, kind, targets)
}
