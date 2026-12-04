package server

import (
	"context"
	"log"
	"net/http"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/enterprise"
)

const targetGatePostureQueryTimeout = 5 * time.Second

// targetGatePosture reports current committed task counts to a signed-in operator.
// In Enterprise mode, non-admin project members receive posture scoped strictly
// to active projects they belong to (zero cross-tenant task-count disclosure).
func (s *Server) targetGatePosture(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	pg := s.pg(w)
	if pg == nil {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), targetGatePostureQueryTimeout)
	defer cancel()

	if s.entMode {
		actor, ok := r.Context().Value(actorKey{}).(enterprise.Actor)
		if !ok {
			writeErr(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		if !actor.Platform() {
			var posture db.TargetGatePosture
			err := pg.QueryRowContext(ctx, `
SELECT COUNT(DISTINCT t.id), COUNT(DISTINCT t.id) FILTER (WHERE t.target_gate_opt_out), CURRENT_TIMESTAMP
FROM tasks t
JOIN ent_project_tasks pt ON pt.task_id = t.id
JOIN ent_members m ON m.project_id = pt.project_id AND m.user_id = $1
JOIN ent_projects p ON p.id = pt.project_id AND p.status = 'active'
WHERE t.deleted_at IS NULL
  AND t.status NOT IN ('done', 'failed', 'timeout')
  AND t.target_gate = false`, actor.ID).Scan(
				&posture.UngatedUnfinishedTasks,
				&posture.ExplicitOptOutTasks,
				&posture.ObservedAt,
			)
			if err != nil {
				log.Printf("[target-gate] posture query failed: %v", err)
				writeErr(w, http.StatusServiceUnavailable, "target-gate posture unavailable")
				return
			}
			writeJSON(w, http.StatusOK, posture)
			return
		}
	}

	posture, err := pg.GetTargetGatePosture(ctx)
	if err != nil {
		log.Printf("[target-gate] posture query failed: %v", err)
		writeErr(w, http.StatusServiceUnavailable, "target-gate posture unavailable")
		return
	}
	writeJSON(w, http.StatusOK, posture)
}
