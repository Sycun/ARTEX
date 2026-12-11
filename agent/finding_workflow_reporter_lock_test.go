package agent

import (
	"context"
	"encoding/json"
	"testing"

	actool "github.com/Autumn-27/norma/tool"
)

func TestFindingWorkflowStripsExecutionToolsFromReporter(t *testing.T) {
	prev := FindingTrafficBindingEnabled
	t.Cleanup(func() { FindingTrafficBindingEnabled = prev })

	for _, bindingOn := range []bool{false, true} {
		name := "binding_off"
		if bindingOn {
			name = "binding_on"
		}
		t.Run(name, func(t *testing.T) {
			FindingTrafficBindingEnabled = func() bool { return bindingOn }
			all := []actool.CoreTool{
				readTool("Bash", "fixture", obj(map[string]any{}), func(context.Context, json.RawMessage) (actool.Result, error) {
					return actool.Text("ok"), nil
				}),
				readTool("WebFetch", "fixture", obj(map[string]any{}), func(context.Context, json.RawMessage) (actool.Result, error) {
					return actool.Text("ok"), nil
				}),
				readTool("WebSearch", "fixture", obj(map[string]any{}), func(context.Context, json.RawMessage) (actool.Result, error) {
					return actool.Text("ok"), nil
				}),
				readTool("web_search", "fixture", obj(map[string]any{}), func(context.Context, json.RawMessage) (actool.Result, error) {
					return actool.Text("ok"), nil
				}),
				readTool("shell_open", "fixture", obj(map[string]any{}), func(context.Context, json.RawMessage) (actool.Result, error) {
					return actool.Text("ok"), nil
				}),
				readTool("get_finding_traffic", "fixture", obj(map[string]any{}), func(context.Context, json.RawMessage) (actool.Result, error) {
					return actool.Text("ok"), nil
				}),
				readTool("update_finding_report", "fixture", obj(map[string]any{}), func(context.Context, json.RawMessage) (actool.Result, error) {
					return actool.Text("ok"), nil
				}),
			}

			reporterTools, _ := findingWorkflowTools("reporter", all)
			gotReporter := map[string]bool{}
			for _, tl := range reporterTools {
				gotReporter[tl.Name()] = true
			}
			for forbidden := range reporterForbiddenTools {
				if gotReporter[forbidden] {
					t.Errorf("reporter must not receive %q (bindingOn=%v)", forbidden, bindingOn)
				}
			}
			if !gotReporter["get_finding_traffic"] || !gotReporter["update_finding_report"] {
				t.Errorf("reporter lost evidence tools: %+v", gotReporter)
			}

			workerTools, _ := findingWorkflowTools("worker", all)
			gotWorker := map[string]bool{}
			for _, tl := range workerTools {
				gotWorker[tl.Name()] = true
			}
			for _, keep := range []string{"Bash", "WebFetch", "shell_open"} {
				if !gotWorker[keep] {
					t.Errorf("worker should keep %q (bindingOn=%v)", keep, bindingOn)
				}
			}
		})
	}
}
