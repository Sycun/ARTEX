package agent

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/intercept"
	actool "github.com/Autumn-27/norma/tool"
)

func (t *ToolSet) leaseStatus() actool.CoreTool {
	return readTool("lease_status",
		"Inspect live per-host mutation leases for stateful targets in this task. Read-only.",
		obj(map[string]any{
			"host": str("optional hostname filter; omit to list every active lease in this task"),
		}),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				Host string `json:"host"`
			}
			if len(in) > 0 {
				_ = json.Unmarshal(in, &a)
			}
			sg := t.statefulGuard
			if sg == nil {
				sg = intercept.StatefulGuardFromContext(ctx)
			}
			taskID := ""
			if t.taskID > 0 {
				taskID = strconv.FormatInt(t.taskID, 10)
			}
			if actor, ok := intercept.StatefulActorFromContext(ctx); ok && actor.TaskID != "" {
				taskID = actor.TaskID
			}
			enabled := intercept.StatefulGuardEnabled()
			ttl := intercept.StatefulLeaseTTL()
			if sg != nil {
				ttl = sg.EffectiveTTL()
			}
			leases := []intercept.LeaseStatus{}
			if enabled && sg != nil && taskID != "" {
				leases = sg.LeaseStatuses(taskID, a.Host)
			}
			return jsonResult(map[string]any{
				"enabled":     enabled,
				"ttl_seconds": int64(ttl / time.Second),
				"leases":      leases,
			})
		})
}

func (t *ToolSet) waitForLease() actool.CoreTool {
	return readTool("wait_for_lease",
		"Wait server-side for a host mutation lease instead of sleeping in Bash. Default max_wait_s=120, cap 300.",
		obj(map[string]any{
			"host":       str("hostname whose mutation lease to wait for"),
			"max_wait_s": intp("maximum seconds to wait (default 120, max 300)"),
		}, "host"),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				Host     string `json:"host"`
				MaxWaitS int    `json:"max_wait_s"`
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf("invalid input: " + err.Error()), nil
			}
			host := strings.TrimSpace(a.Host)
			if host == "" {
				return actool.Errorf("host is required"), nil
			}
			sg := t.statefulGuard
			if sg == nil {
				sg = intercept.StatefulGuardFromContext(ctx)
			}
			if sg == nil {
				return jsonResult(map[string]any{"acquired": false, "reason": "stateful guard is not configured"})
			}
			taskID := ""
			if t.taskID > 0 {
				taskID = strconv.FormatInt(t.taskID, 10)
			}
			var intentID int64
			if actor, ok := intercept.StatefulActorFromContext(ctx); ok {
				if actor.TaskID != "" {
					taskID = actor.TaskID
				}
				intentID = actor.IntentID
			}
			maxWait := intercept.DefaultLeaseWait
			if a.MaxWaitS > 0 {
				maxWait = time.Duration(a.MaxWaitS) * time.Second
				if maxWait > intercept.MaxLeaseWait {
					maxWait = intercept.MaxLeaseWait
				}
			}
			res := sg.WaitForMutationLease(ctx, taskID, host, intentID, maxWait, 250*time.Millisecond)
			return jsonResult(res)
		})
}
