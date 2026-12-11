package server

import (
	"database/sql"
	"errors"
	"fmt"
	"strconv"

	"github.com/Autumn-27/artex/db"
)

func (s *Server) enqueueTaskExecution(t *Task) error {
	if t == nil || s.m == nil || s.m.pg == nil {
		return fmt.Errorf("execution queue is unavailable")
	}
	taskID, err := strconv.ParseInt(t.ID, 10, 64)
	if err != nil || taskID <= 0 {
		return fmt.Errorf("task id %q is invalid", t.ID)
	}
	row, err := s.m.pg.GetTask(taskID)
	if err != nil {
		return err
	}
	if row == nil {
		return fmt.Errorf("task %d not found", taskID)
	}
	var project sql.NullString
	err = s.m.pg.QueryRowContext(s.ctx, `SELECT project_id FROM ent_project_tasks WHERE task_id=$1 LIMIT 1`, taskID).Scan(&project)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err := s.enforceProjectConcurrency(t.ID); err != nil {
		return err
	}
	if _, err := s.m.pg.EnqueueExecutionJob(s.ctx, taskID, project.String, row.Zone); err != nil {
		return err
	}
	return nil
}

func (s *Server) bindExecutionControl(kind ControlEventKind, taskID string) error {
	if s.mode != ModeAPI || s.m == nil || s.m.pg == nil {
		return nil
	}
	id, err := strconv.ParseInt(taskID, 10, 64)
	if err != nil || id <= 0 {
		return fmt.Errorf("task id %q is invalid", taskID)
	}
	var job *db.ExecutionJob
	switch kind {
	case ControlTaskPause:
		job, err = s.m.pg.ControlExecutionJobByTask(s.ctx, id, "paused")
		if err != nil {
			return err
		}
	case ControlTaskCancel, ControlTaskDelete:
		job, err = s.m.pg.ControlExecutionJobByTask(s.ctx, id, "canceled")
		if err != nil {
			return err
		}
	case ControlTaskResume:
		job, err = s.m.pg.ExecutionJobForTask(s.ctx, id)
		if err != nil {
			return err
		}
	}
	bus := s.EventBus()
	if bus == nil {
		return fmt.Errorf("event bus is not configured")
	}
	event := ControlEvent{Kind: kind, TaskID: taskID}
	if job != nil {
		event.JobID, event.Attempt = job.ID, job.Attempt
	}
	return bus.PublishControl(event)
}
