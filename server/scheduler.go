package server

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/traffic"
)

// Scheduler drives P3 triggers: on each tick it fires due interval triggers and
// scans for new findings / newly-met goals (any task) to fire event triggers.
// Each fire enqueues a NEW conversation on the agent's per-agent trigger queue
// (StartTriggeredRun): fires for the same agent run one at a time in FIFO order,
// distinct agents still run concurrently. State is persisted (per-trigger last_fire
// + finding watermark + fired-goal set) so a restart resumes without double-firing.
// Triggers only attach to CUSTOM agents.
type Scheduler struct {
	s            *Server
	pg           *db.DB
	tick         time.Duration
	startedAt    time.Time
	wake         <-chan struct{}
	partitionDay string
}

const (
	schedulerLockKey int64 = 7337741011

	schedKeyLastFinding    = "last_finding_id"    // watermark: max finding node id fired for
	schedKeyFiredGoals     = "fired_goals"        // JSON array of goal node ids already fired
	schedKeyFiredTimeouts  = "fired_timeouts"     // JSON array of task ids already fired for task timeout
	schedKeyLastTimeout    = "last_timeout_id"    // legacy watermark; timeouts are not id-ordered
	schedKeyLastToolCall   = "last_toolcall_id"   // watermark: max activity id fired for tool call
	schedKeyLastTaskCreate = "last_taskcreate_id" // watermark: max task id fired for task create
)

func newScheduler(s *Server) *Scheduler {
	return &Scheduler{s: s, pg: s.m.pg, tick: 5 * time.Second, startedAt: time.Now(), wake: s.schedulerWake}
}

// Run pins the leadership lock to one session. Only that session is probed for
// liveness, and followers do not run initialization or scheduler work.
func (sc *Scheduler) Run(ctx context.Context) {
	if sc.pg == nil {
		return
	}
	var leader *sql.Conn
	defer func() {
		if leader != nil {
			releaseSchedulerLock(leader)
		}
	}()
	run := func(elect, step bool) {
		if ctx.Err() != nil {
			return
		}
		if leader == nil {
			if !elect {
				return
			}
			var err error
			leader, err = trySchedulerLock(ctx, sc.pg.DB)
			if err != nil && ctx.Err() == nil {
				log.Printf("[scheduler] acquire leadership: %v", err)
			}
			if leader == nil {
				return
			}
			sc.init()
		} else {
			probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			err := leader.PingContext(probeCtx)
			cancel()
			if err != nil {
				if ctx.Err() == nil {
					log.Printf("[scheduler] lost leadership: %v", err)
				}
				releaseSchedulerLock(leader)
				leader = nil
				return
			}
		}
		if ctx.Err() == nil {
			sc.s.reconcileConcurrency()
		}
		if step && ctx.Err() == nil {
			if sc.s.mode == ModeAPI {
				if err := sc.reclaimExecution(ctx); err != nil {
					log.Printf("[scheduler] execution reclaim: %v", err)
				}
			}
			if err := sc.reclaimBatches(ctx); err != nil {
				log.Printf("[scheduler] batch reclaim: %v", err)
			}
			sc.step()
		}
	}
	run(true, false) // Preserve startup reconciliation without waiting for the first tick.
	t := time.NewTicker(sc.tick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			run(true, true)
		case <-sc.wake:
			run(false, false)
		}
	}
}

func trySchedulerLock(ctx context.Context, pool *sql.DB) (*sql.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	conn, err := pool.Conn(ctx)
	if err != nil {
		return nil, err
	}
	var elected bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock($1)`, schedulerLockKey).Scan(&elected); err != nil {
		// An interrupted query may have acquired the lock before returning an error.
		discardSchedulerConn(conn)
		return nil, err
	}
	if !elected {
		return nil, conn.Close()
	}
	return conn, nil
}

func releaseSchedulerLock(conn *sql.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var unlocked bool
	err := conn.QueryRowContext(ctx, `SELECT pg_advisory_unlock($1)`, schedulerLockKey).Scan(&unlocked)
	if errors.Is(err, sql.ErrConnDone) {
		return
	}
	if err != nil || !unlocked {
		log.Printf("[scheduler] release leadership: unlocked=%t err=%v", unlocked, err)
		discardSchedulerConn(conn)
		return
	}
	if err := conn.Close(); err != nil {
		log.Printf("[scheduler] return lock connection: %v", err)
	}
}

// Mark an uncertain session bad so it cannot return to the pool holding a lock.
func discardSchedulerConn(conn *sql.Conn) {
	err := conn.Raw(func(any) error { return driver.ErrBadConn })
	if !errors.Is(err, driver.ErrBadConn) && !errors.Is(err, sql.ErrConnDone) {
		log.Printf("[scheduler] discard lock connection: %v", err)
	}
}

// init seeds the watermarks on first run so pre-existing findings/goals don't all
// fire at once — only events created AFTER the scheduler first starts count.
func (sc *Scheduler) init() {
	if sc.mustState(schedKeyLastFinding) == "" {
		var maxID int64
		if evs, err := sc.pg.NewFindingsSince(0); err == nil {
			for _, e := range evs {
				if e.NodeID > maxID {
					maxID = e.NodeID
				}
			}
		}
		_ = sc.pg.SetSchedState(schedKeyLastFinding, strconv.FormatInt(maxID, 10))
	}
	if sc.mustState(schedKeyFiredGoals) == "" {
		set := map[int64]bool{}
		if evs, err := sc.pg.MetGoals(); err == nil {
			for _, e := range evs {
				set[e.NodeID] = true
			}
		}
		sc.saveFiredGoalSet(set)
	}
	if sc.mustState(schedKeyFiredTimeouts) == "" {
		// Seed every timeout that already exists so an upgrade from the id
		// watermark does not replay history. Later timeouts are recorded as
		// they fire, including ones whose id is below a newer task.
		set := map[int64]bool{}
		if evs, err := sc.pg.TimedOutTasks(); err == nil {
			for _, e := range evs {
				set[e.NodeID] = true
			}
		}
		sc.saveFiredSet(schedKeyFiredTimeouts, set)
	}
	if sc.mustState(schedKeyLastToolCall) == "" {
		var maxID int64
		if evs, err := sc.pg.NewToolCallsSince(0); err == nil {
			for _, e := range evs {
				if e.NodeID > maxID {
					maxID = e.NodeID
				}
			}
		}
		_ = sc.pg.SetSchedState(schedKeyLastToolCall, strconv.FormatInt(maxID, 10))
	}
	if sc.mustState(schedKeyLastTaskCreate) == "" {
		var maxID int64
		if evs, err := sc.pg.NewTasksSince(0); err == nil {
			for _, e := range evs {
				if e.NodeID > maxID {
					maxID = e.NodeID
				}
			}
		}
		_ = sc.pg.SetSchedState(schedKeyLastTaskCreate, strconv.FormatInt(maxID, 10))
	}
	sc.maintainPartitions(true)
}

func (sc *Scheduler) reclaimExecution(ctx context.Context) error {
	requeued, failed, err := sc.pg.ReclaimExpiredExecutionJobs(ctx)
	if err != nil {
		return err
	}
	if requeued > 0 || failed > 0 {
		log.Printf("[scheduler] execution reclaim requeued=%d failed=%d", requeued, failed)
	}
	n, err := sc.pg.MarkStaleWorkersOffline(ctx, workerStaleAfter)
	if err != nil {
		return err
	}
	if n > 0 {
		log.Printf("[scheduler] marked %d stale workers offline", n)
	}
	return nil
}

func (sc *Scheduler) reclaimBatches(ctx context.Context) error {
	requeued, failed, err := sc.pg.ReclaimExpiredBatchShards(ctx)
	if err != nil {
		return err
	}
	if requeued > 0 || failed > 0 {
		log.Printf("[scheduler] batch reclaim requeued=%d failed=%d", requeued, failed)
	}
	return nil
}

func (sc *Scheduler) step() {
	sc.maintainPartitions(false)
	sc.fireTaskSchedules()
	triggers, err := sc.pg.ListEnabledTriggers()
	if err != nil {
		return
	}
	if len(triggers) == 0 {
		return
	}
	sc.fireIntervals(triggers)
	sc.fireFindings(triggers)
	sc.fireGoals(triggers)
	sc.fireTaskTimeouts(triggers)
	sc.fireToolCalls(triggers)
	sc.fireTaskCreates(triggers)
}

// fireIntervals fires triggers whose interval has elapsed since last_fire.
func (sc *Scheduler) fireIntervals(triggers []*db.AgentTrigger) {
	now := time.Now()
	for _, tr := range triggers {
		if tr.IntervalSec <= 0 {
			continue
		}
		due := tr.LastFire == nil || now.Sub(*tr.LastFire) >= time.Duration(tr.IntervalSec)*time.Second
		if !due {
			continue
		}
		_ = sc.pg.TouchTriggerFire(tr.ID)
		ctx := "\n\n【本次为定时触发】" + now.Format(" 2006-01-02 15:04:05 MST")
		sc.s.StartTriggeredRun(tr.AgentKey, fmt.Sprintf("定时触发 · %s", now.Format("15:04")), tr.IntervalMessage+ctx, 0, false, "", "")
	}
}

// fireFindings fires on_finding triggers for findings above the persisted
// watermark (monotonic node id → no double-fire across restarts).
func (sc *Scheduler) fireFindings(triggers []*db.AgentTrigger) {
	var want []*db.AgentTrigger
	for _, tr := range triggers {
		if tr.OnFinding {
			want = append(want, tr)
		}
	}
	last, _ := strconv.ParseInt(sc.mustState(schedKeyLastFinding), 10, 64)
	events, err := sc.pg.NewFindingsSince(last)
	if err != nil || len(events) == 0 {
		return
	}
	// Advance the watermark whether or not any on_finding trigger is active: a
	// finding fires only for triggers live at the moment it appears. Otherwise a
	// trigger enabled later would replay the entire historical backlog at once.
	maxID := last
	for _, e := range events {
		if e.NodeID > maxID {
			maxID = e.NodeID
		}
		if len(want) == 0 {
			continue
		}
		msgCtx := "\n\n【本次由任务发现 finding 触发】" +
			agent.FrameTriggerData(fmt.Sprintf("发现: [%s/%s] %s", e.VulnClass, e.Severity, e.Summary))
		for _, tr := range want {
			sc.s.StartTriggeredRun(tr.AgentKey, fmt.Sprintf("finding 触发 · task#%d", e.TaskID), tr.FindingMessage+msgCtx, e.TaskID, true, e.TaskDesc, e.TaskGoal)
		}
	}
	_ = sc.pg.SetSchedState(schedKeyLastFinding, strconv.FormatInt(maxID, 10))
}

// fireGoals fires on_goal_met triggers for met goals not yet in the fired set.
func (sc *Scheduler) fireGoals(triggers []*db.AgentTrigger) {
	var want []*db.AgentTrigger
	for _, tr := range triggers {
		if tr.OnGoalMet {
			want = append(want, tr)
		}
	}
	events, err := sc.pg.MetGoals()
	if err != nil || len(events) == 0 {
		return
	}
	// Mark goals as consumed whether or not a trigger is active, so enabling an
	// on_goal_met trigger later doesn't replay every already-met goal.
	fired := sc.firedGoalSet()
	changed := false
	for _, e := range events {
		if fired[e.NodeID] {
			continue
		}
		fired[e.NodeID] = true
		changed = true
		if len(want) == 0 {
			continue
		}
		msgCtx := "\n\n【本次由任务完成目标触发】" +
			agent.FrameTriggerData("达成目标: "+e.Summary)
		for _, tr := range want {
			sc.s.StartTriggeredRun(tr.AgentKey, fmt.Sprintf("目标触发 · task#%d", e.TaskID), tr.GoalMessage+msgCtx, e.TaskID, true, e.TaskDesc, e.TaskGoal)
		}
	}
	if changed {
		sc.saveFiredGoalSet(fired)
	}
}

// fireTaskTimeouts fires on_task_timeout triggers for tasks that newly reached
// status='timeout'. Tasks time out in deadline order, not id order, so fired
// tasks are kept in a persisted set. A watermark would skip an older task that
// times out after a newer one. Advisory-lock leadership and monthly partition
// maintenance are unchanged.
func (sc *Scheduler) fireTaskTimeouts(triggers []*db.AgentTrigger) {
	var want []*db.AgentTrigger
	for _, tr := range triggers {
		if tr.OnTaskTimeout {
			want = append(want, tr)
		}
	}
	for _, e := range sc.newTaskTimeouts() {
		if len(want) == 0 {
			continue
		}
		msgCtx := "\n\n【本次由任务超时触发】"
		for _, tr := range want {
			sc.s.StartTriggeredRun(tr.AgentKey, fmt.Sprintf("超时触发 · task#%d", e.TaskID), tr.TaskTimeoutMessage+msgCtx, e.TaskID, true, e.TaskDesc, e.TaskGoal)
		}
	}
}

// newTaskTimeouts returns timed-out tasks not yet fired and records them as consumed.
// A task that is no longer timed out (an operator revived it) leaves the set,
// so its next timeout fires again.
func (sc *Scheduler) newTaskTimeouts() []db.TaskEvent {
	events, err := sc.pg.TimedOutTasks()
	if err != nil {
		return nil
	}
	fired := sc.firedSet(schedKeyFiredTimeouts)
	current := make(map[int64]bool, len(events))
	var out []db.TaskEvent
	for _, e := range events {
		current[e.NodeID] = true
		if fired[e.NodeID] {
			continue
		}
		out = append(out, e)
	}
	if len(out) > 0 || len(current) != len(fired) {
		sc.saveFiredSet(schedKeyFiredTimeouts, current)
	}
	return out
}

// fireTaskCreates fires on_task_create triggers for tasks newly created above the
// persisted watermark (task id → no double-fire across restarts).
func (sc *Scheduler) fireTaskCreates(triggers []*db.AgentTrigger) {
	var want []*db.AgentTrigger
	for _, tr := range triggers {
		if tr.OnTaskCreate {
			want = append(want, tr)
		}
	}
	last, _ := strconv.ParseInt(sc.mustState(schedKeyLastTaskCreate), 10, 64)
	events, err := sc.pg.NewTasksSince(last)
	if err != nil || len(events) == 0 {
		return
	}
	// Advance the watermark even with no active trigger — see fireFindings.
	maxID := last
	for _, e := range events {
		if e.NodeID > maxID {
			maxID = e.NodeID
		}
		if len(want) == 0 {
			continue
		}
		msgCtx := "\n\n【本次由任务创建触发】"
		for _, tr := range want {
			sc.s.StartTriggeredRun(tr.AgentKey, fmt.Sprintf("任务创建触发 · task#%d", e.TaskID), tr.TaskCreateMessage+msgCtx, e.TaskID, true, e.TaskDesc, e.TaskGoal)
		}
	}
	_ = sc.pg.SetSchedState(schedKeyLastTaskCreate, strconv.FormatInt(maxID, 10))
}

// fireToolCalls fires on_tool_call triggers for tool calls (tool_result rows) above
// the persisted watermark whose tool name is in the trigger's selected set. The fire
// message carries the task id/desc/goal + tool name + (truncated) input & output.
func (sc *Scheduler) fireToolCalls(triggers []*db.AgentTrigger) {
	var want []*db.AgentTrigger
	for _, tr := range triggers {
		if tr.OnToolCall && len(tr.ToolNames) > 0 {
			want = append(want, tr)
		}
	}
	last, _ := strconv.ParseInt(sc.mustState(schedKeyLastToolCall), 10, 64)
	events, err := sc.pg.NewToolCallsSince(last)
	if err != nil || len(events) == 0 {
		return
	}
	// Advance the watermark even with no active trigger — see fireFindings.
	maxID := last
	for _, e := range events {
		if e.NodeID > maxID {
			maxID = e.NodeID
		}
		if len(want) == 0 {
			continue
		}
		// A failed finding write has no committed finding to report. Keep other
		// tool-error triggers available for user-defined automation.
		if e.ToolIsErr && e.Tool == "report_finding" {
			continue
		}
		errTag := ""
		if e.ToolIsErr {
			errTag = "[error] "
		}
		msgCtx := "\n\n【本次由工具调用触发】" +
			agent.FrameTriggerData(fmt.Sprintf("工具: %s\n入参: %s\n返回: %s%s",
				e.Tool, trunc(e.ToolInput, 1500), errTag, trunc(e.ToolOutput, 1500)))
		for _, tr := range want {
			if !containsFold(tr.ToolNames, e.Tool) {
				continue
			}
			sc.s.StartTriggeredRun(tr.AgentKey, fmt.Sprintf("工具触发 · %s · task#%d", e.Tool, e.TaskID), tr.ToolCallMessage+msgCtx, e.TaskID, true, e.TaskDesc, e.TaskGoal)
		}
	}
	_ = sc.pg.SetSchedState(schedKeyLastToolCall, strconv.FormatInt(maxID, 10))
}

// containsFold reports whether name is in set (case-insensitive).
func containsFold(set []string, name string) bool {
	for _, s := range set {
		if strings.EqualFold(s, name) {
			return true
		}
	}
	return false
}

// trunc caps s to max runes, appending an ellipsis + original length when cut.
func trunc(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + fmt.Sprintf("…(已截断,共 %d 字)", len(r))
}

func (sc *Scheduler) maintainPartitions(startup bool) {
	if sc == nil || sc.pg == nil {
		return
	}
	today := time.Now().UTC().Format("2006-01-02")
	if !startup && sc.partitionDay == today {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := sc.pg.EnsureMonthlyPartitions(ctx, time.Now().UTC(), 2); err != nil {
		log.Printf("[scheduler] ensure monthly partitions: %v", err)
		return
	}
	if days := partitionRetentionDays(); days > 0 {
		if sc.s == nil || sc.s.dataDir == "" {
			log.Printf("[scheduler] partition archive: data dir unset")
			return
		}
		store, err := traffic.OpenBlobStore(filepath.Join(sc.s.dataDir, "cold"))
		if err != nil {
			log.Printf("[scheduler] partition archive store: %v", err)
			return
		}
		cutoff := time.Now().UTC().AddDate(0, 0, -days)
		for _, table := range []string{"activity", "ent_audit", "llm_records"} {
			if _, err := sc.pg.ArchiveExpiredPartitions(ctx, store, table, cutoff); err != nil {
				log.Printf("[scheduler] archive %s: %v", table, err)
				return
			}
		}
	}
	sc.partitionDay = today
}

func partitionRetentionDays() int {
	v := strings.TrimSpace(os.Getenv("ARTEX_PARTITION_RETENTION_DAYS"))
	if v == "" {
		return 0
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		log.Printf("[scheduler] ARTEX_PARTITION_RETENTION_DAYS=%q ignored", v)
		return 0
	}
	return n
}

func (sc *Scheduler) mustState(key string) string {
	v, _ := sc.pg.GetSchedState(key)
	return v
}

func (sc *Scheduler) firedGoalSet() map[int64]bool {
	return sc.firedSet(schedKeyFiredGoals)
}

func (sc *Scheduler) firedSet(key string) map[int64]bool {
	out := map[int64]bool{}
	raw := sc.mustState(key)
	if raw == "" {
		return out
	}
	var ids []int64
	if json.Unmarshal([]byte(raw), &ids) == nil {
		for _, id := range ids {
			out[id] = true
		}
	}
	return out
}

func (sc *Scheduler) saveFiredGoalSet(set map[int64]bool) {
	sc.saveFiredSet(schedKeyFiredGoals, set)
}

func (sc *Scheduler) saveFiredSet(key string, set map[int64]bool) {
	ids := make([]int64, 0, len(set))
	for id := range set {
		ids = append(ids, id)
	}
	b, _ := json.Marshal(ids)
	if err := sc.pg.SetSchedState(key, string(b)); err != nil {
		log.Printf("[scheduler] save %s failed: %v", key, err)
	}
}
