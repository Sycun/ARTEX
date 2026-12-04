package agent

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"

	"github.com/Autumn-27/artex/egress"
	"github.com/Autumn-27/artex/intercept"
	"github.com/Autumn-27/artex/internal/webfetch"
	"github.com/Autumn-27/artex/sandbox"
	"github.com/Autumn-27/norma/agentcore"
	actool "github.com/Autumn-27/norma/tool"
)

// newAgentSession installs ARTEX's resource-guarded Bash tool and configurable
// WebFetch before the SDK builds the registry.
func newAgentSession(opts agentcore.Options) *agentcore.Session {
	return newAgentSessionContext(context.Background(), opts)
}

func newAgentSessionContext(ctx context.Context, opts agentcore.Options) *agentcore.Session {
	if opts.Tools == nil {
		opts.Tools = guardedDefaultTools(opts.WorkingDir)
	} else if opts.EnableWebFetch {
		opts.Tools = append([]actool.CoreTool{}, opts.Tools...)
	}
	if opts.EnableWebFetch {
		opts.EnableWebFetch = false
		opts.Tools = withWebFetchConfig(ctx, opts.Tools, actool.WebFetchConfig{
			Proxy:       opts.WebFetchProxy,
			CACert:      opts.WebFetchCACert,
			InsecureTLS: opts.WebFetchInsecureTLS,
		})
	}
	if SandboxRequired() || !hasShellTool(opts.Tools) {
		opts.DisableBackgroundTasks = true
	}
	return agentcore.NewSession(opts)
}

func hasShellTool(tools []actool.CoreTool) bool {
	for _, tool := range tools {
		if name := tool.Name(); name == "Bash" || strings.HasPrefix(name, "shell_") {
			return true
		}
	}
	return false
}

func withWebFetch(ctx context.Context, tools []actool.CoreTool, proxy, caCert string) []actool.CoreTool {
	return withWebFetchConfig(ctx, tools, actool.WebFetchConfig{
		Proxy:  proxy,
		CACert: caCert,
	})
}

func withWebFetchConfig(ctx context.Context, tools []actool.CoreTool, cfg actool.WebFetchConfig) []actool.CoreTool {
	scope, scoped := intercept.TargetScopeFromContext(ctx)
	gated := scoped && scope.Enabled != nil && scope.Enabled()
	dialer := intercept.PinnedDialer("WebFetch", scoped)
	disableDirect := gated
	checkRedirect := intercept.RedirectCheck("WebFetch")
	var sbPolicy *sandbox.EgressPolicy
	if SandboxRequired() {
		pol := SandboxEgressPolicy(ctx)
		sbPolicy = pol
		dialer = sandboxScopeDialContext(pol, dialer)
		checkRedirect = sandboxRedirectCheck(pol, checkRedirect)
		disableDirect = true
	}
	cfg.CheckRedirect = checkRedirect
	cfg.DialContext = dialer
	cfg.DisableDirectRetry = disableDirect
	wf := webfetch.New(cfg)
	var wrapped actool.CoreTool = governedFetch{wf}
	if SandboxRequired() {
		wrapped = &sandboxScopeWebFetchTool{CoreTool: wrapped, policy: sbPolicy}
	}
	return append(tools[:len(tools):len(tools)], wrapped)
}

var egressGovernor = egress.Current

type governedFetch struct {
	actool.CoreTool
}

func (f governedFetch) Call(ctx context.Context, input json.RawMessage, tc *actool.ToolContext) (actool.Result, error) {
	var in struct {
		URL string `json:"url"`
	}
	if json.Unmarshal(input, &in) != nil {
		return f.CoreTool.Call(ctx, input, tc)
	}
	u, err := url.Parse(in.URL)
	if err != nil || u.Host == "" {
		return f.CoreTool.Call(ctx, input, tc)
	}
	return egress.Do(egressGovernor(), ctx, u, func() (actool.Result, error) {
		return f.CoreTool.Call(ctx, input, tc)
	})
}

// NewWebFetchTool builds a WebFetch tool configured for ctx (including
// ARTEX_SANDBOX=required scope enforcement when SandboxRequired() is true).
func NewWebFetchTool(ctx context.Context, proxy, caCert string) actool.CoreTool {
	tools := withWebFetch(ctx, nil, proxy, caCert)
	return tools[len(tools)-1]
}
