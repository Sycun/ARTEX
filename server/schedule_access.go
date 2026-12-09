package server

import (
	"context"
	"net/http"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/enterprise"
)

// enterpriseScheduleAccess enforces the same project boundary as tasks: every
// linked task must pass TaskAccess. Platform admins are unrestricted. Schedules
// with no tasks are invisible/unwritable to non-platform enterprise users.
func (s *Server) enterpriseScheduleAccess(ctx context.Context, actor enterprise.Actor, taskIDs []int64, write bool) error {
	if !s.entMode || s.ent == nil || actor.Platform() {
		return nil
	}
	if len(taskIDs) == 0 {
		return &enterprise.Fail{Status: 404, Code: "not_found", Message: "找不到"}
	}
	for _, taskID := range taskIDs {
		if taskID <= 0 {
			return &enterprise.Fail{Status: 404, Code: "not_found", Message: "找不到"}
		}
		if _, err := s.ent.TaskAccess(ctx, actor, taskID, write); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) requireScheduleHTTPAccess(w http.ResponseWriter, r *http.Request, item *db.TaskSchedule, write bool) bool {
	actor, ok := currentActor(r)
	if !ok || !s.entMode || s.ent == nil {
		return true
	}
	taskIDs := []int64(nil)
	if item != nil {
		taskIDs = item.TaskIDs
	}
	if err := s.enterpriseScheduleAccess(r.Context(), actor, taskIDs, write); err != nil {
		writeEnt(w, err)
		return false
	}
	return true
}

func (s *Server) requireScheduleTaskIDsHTTPAccess(w http.ResponseWriter, r *http.Request, taskIDs []int64, write bool) bool {
	actor, ok := currentActor(r)
	if !ok || !s.entMode || s.ent == nil {
		return true
	}
	if err := s.enterpriseScheduleAccess(r.Context(), actor, taskIDs, write); err != nil {
		writeEnt(w, err)
		return false
	}
	return true
}

// enterpriseVisibleScheduleTaskIDs returns nil when no enterprise scoping applies
// (community mode, no actor, or platform admin). An empty non-nil slice means the
// actor can see no tasks, so schedule lists must be empty.
func (s *Server) enterpriseVisibleScheduleTaskIDs(ctx context.Context, actor enterprise.Actor, ok bool) ([]int64, error) {
	if !ok || !s.entMode || s.ent == nil || actor.Platform() {
		return nil, nil
	}
	return s.ent.VisibleTaskIDs(ctx, actor)
}

func scheduleActorFromToolContext(ctx context.Context) (enterprise.Actor, bool) {
	actor, ok := ctx.Value(actorKey{}).(enterprise.Actor)
	return actor, ok
}
