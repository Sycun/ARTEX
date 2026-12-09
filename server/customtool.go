package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/egress"
	"github.com/Autumn-27/artex/guard"
	"github.com/Autumn-27/artex/intercept"
	"github.com/Autumn-27/artex/internal/httpidentity"
	"github.com/Autumn-27/artex/internal/toolguard"
	"github.com/Autumn-27/artex/sandbox"
	"github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
)

// 本文件实现自定义工具执行器(docs/自定义工具设计.md)。system=false 的 tools 行按
// kind 分派:command(渲染命令→复用 Bash 底层 run)、script(仅 Python;写临时文件、
// stdin=参数 JSON + env TOOL_*、用配置的解释器)、http(原生请求+可设代理)。这些工具
// 像流量/编排工具一样 seed 不需要(它们本就在 tools 表),经 hostTools 注入、按绑定过滤。

// ---------- 自定义工具 CRUD ----------

type customToolReq struct {
	Key         string          `json:"key"`
	Description string          `json:"description"`
	Schema      json.RawMessage `json:"schema"`
	Agents      []string        `json:"agents"`
	Enabled     bool            `json:"enabled"`
	Kind        string          `json:"kind"` // command | script | http
	Exec        json.RawMessage `json:"exec"`
	Deferred    bool            `json:"deferred"`
}

var reToolKey = reAgentKey // 同 agent key 规则:小写字母开头 + 小写字母/数字/下划线

func (s *Server) pgCreateCustomTool(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var req customToolReq
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	req.Key = strings.TrimSpace(req.Key)
	if !reToolKey.MatchString(req.Key) {
		writeErr(w, 400, "key 需小写字母开头，仅含小写字母/数字/下划线")
		return
	}
	if req.Kind != "command" && req.Kind != "script" && req.Kind != "http" && req.Kind != "shell" {
		writeErr(w, 400, "kind 需为 command / script / http / shell")
		return
	}
	if req.Kind == "http" && !hasSchemaProps(req.Schema) {
		writeErr(w, 400, "http 工具必须提供参数 JSON Schema(不能留空)")
		return
	}
	if req.Kind == "http" {
		if err := validateHTTPToolExecRaw(req.Exec); err != nil {
			writeErr(w, 400, err.Error())
			return
		}
	}
	if exist, _ := pg.GetTool(req.Key); exist != nil {
		writeErr(w, 409, "该 key 已存在(内置或自定义工具)")
		return
	}
	if err := pg.CreateCustomTool(&db.Tool{
		Key: req.Key, Description: req.Description, Schema: req.Schema, Agents: req.Agents,
		Enabled: req.Enabled, Kind: req.Kind, Exec: req.Exec, Deferred: req.Deferred,
	}); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"key": req.Key})
}

func (s *Server) pgUpdateCustomTool(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	key := r.PathValue("key")
	existing, err := pg.GetTool(key)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if existing == nil || existing.System {
		writeErr(w, 400, "只能编辑自定义工具")
		return
	}
	var req customToolReq
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if req.Kind != "command" && req.Kind != "script" && req.Kind != "http" && req.Kind != "shell" {
		writeErr(w, 400, "kind 需为 command / script / http / shell")
		return
	}
	if req.Kind == "http" && !hasSchemaProps(req.Schema) {
		writeErr(w, 400, "http 工具必须提供参数 JSON Schema(不能留空)")
		return
	}
	if req.Kind == "http" {
		if err := validateHTTPToolExecRaw(req.Exec); err != nil {
			writeErr(w, 400, err.Error())
			return
		}
	}
	if err := pg.UpdateCustomTool(&db.Tool{
		Key: key, Description: req.Description, Schema: req.Schema, Agents: req.Agents,
		Enabled: req.Enabled, Kind: req.Kind, Exec: req.Exec, Deferred: req.Deferred,
	}); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) pgDeleteCustomTool(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	key := r.PathValue("key")
	if err := pg.DeleteCustomTool(key); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"deleted": key})
}

// testToolReq is a dry-run request from the editor: run the given (possibly unsaved)
// exec spec with sample params, without persisting the tool. Same executor path as a
// real tool call — it runs arbitrary command/script/http on the server, which the
// custom-tool feature already allows, so no new capability is granted.
type testToolReq struct {
	Kind   string          `json:"kind"` // command | script | http
	Exec   json.RawMessage `json:"exec"`
	Params map[string]any  `json:"params"`
}

// pgTestCustomTool executes an exec spec once and returns its raw output + error
// flag, so the editor can debug a tool before saving it. Per-kind timeouts still
// apply from the exec spec (with defaults); the outer ceiling is a hard backstop.
func (s *Server) pgTestCustomTool(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var req testToolReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, "无效的请求体")
		return
	}
	params := req.Params
	if params == nil {
		params = map[string]any{}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
	defer cancel()
	tc := &actool.ToolContext{WorkingDir: s.m.dir} // run in the project dir, like a real call
	var res actool.Result
	switch req.Kind {
	case "command":
		res, _ = s.runCommandTool(ctx, "test", req.Exec, params, tc)
	case "script":
		res, _ = s.runScriptTool(ctx, "test", req.Exec, params, tc)
	case "http":
		res, _ = s.runHTTPTool(ctx, "test", req.Exec, params, tc)
	case "shell":
		writeErr(w, 400, "shell 类型工具是 bash 环境声明，无可执行内容")
		return
	default:
		writeErr(w, 400, "未知工具类型: "+req.Kind)
		return
	}
	writeJSON(w, 200, map[string]any{"output": res.Flatten(), "is_error": res.IsError})
}

// ---------- Python 解释器(检测 + 入库 + 覆盖) ----------

const settingPythonInterp = "python_interpreter"

// detectPython finds a python interpreter absolute path (python3 preferred).
func detectPython() string {
	for _, c := range []string{"python3", "python"} {
		if p, err := exec.LookPath(c); err == nil {
			return p
		}
	}
	return ""
}

// pythonInterpreter resolves the interpreter: user-set > stored auto-detect > live
// detect. "" only when truly none found.
func (s *Server) pythonInterpreter() string {
	if v, ok, _ := s.m.pg.GetSetting(settingPythonInterp); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return detectPython()
}

// seedPythonInterpreter stores the auto-detected interpreter on startup if unset
// (never clobbers a user-set value).
func (s *Server) seedPythonInterpreter() {
	if v, ok, _ := s.m.pg.GetSetting(settingPythonInterp); ok && strings.TrimSpace(v) != "" {
		return
	}
	if p := detectPython(); p != "" {
		_ = s.m.pg.SetSetting(settingPythonInterp, p)
		log.Printf("[custom-tool] 自动检测到 python 解释器: %s", p)
	}
}

// ---------- exec 规格 ----------

type commandExec struct {
	Command   string `json:"command"`
	TimeoutMs int    `json:"timeout_ms"`
}
type scriptExec struct {
	Code      string `json:"code"`
	TimeoutMs int    `json:"timeout_ms"`
}
type httpExec struct {
	Method            string            `json:"method"`
	URL               string            `json:"url"`
	Headers           map[string]string `json:"headers"`
	Body              string            `json:"body"`
	TimeoutMs         int               `json:"timeout_ms"`
	Proxy             string            `json:"proxy"`
	UseRecordingProxy bool              `json:"use_recording_proxy"`
}

func timeoutOr(ms, def int) time.Duration {
	if ms <= 0 {
		return time.Duration(def) * time.Millisecond
	}
	return time.Duration(ms) * time.Millisecond
}

// ---------- 通用工具构造 ----------

// customTools builds CoreTools for every user-defined (system=false) tool row.
// shell-kind tools are environment hints only — they surface in the Bash tool
// description via ToolResolve and do NOT create callable tool entries here.
func (s *Server) customTools() ([]actool.CoreTool, error) {
	rows, err := s.m.pg.ListCustomTools()
	if err != nil {
		return nil, err
	}
	out := make([]actool.CoreTool, 0, len(rows))
	for _, t := range rows {
		if t.Kind == "shell" {
			continue // shell hints are handled by ToolResolve → Bash description
		}
		out = append(out, s.buildCustomTool(t))
	}
	return out, nil
}

// buildCustomTool turns one custom-tool row into a CoreTool. Empty schema → a thin
// {args:string} (薄壳工具), so command/http templates can use {args}.
func (s *Server) buildCustomTool(t *db.Tool) actool.CoreTool {
	schema := ensureSchema(t.Schema)
	key, kind, execRaw := t.Key, t.Kind, t.Exec
	run := func(ctx context.Context, in json.RawMessage, tc *actool.ToolContext) (actool.Result, error) {
		var params map[string]any
		if len(in) > 0 {
			_ = json.Unmarshal(in, &params)
		}
		if params == nil {
			params = map[string]any{}
		}
		switch kind {
		case "command":
			return s.runCommandTool(ctx, key, execRaw, params, tc)
		case "script":
			return s.runScriptTool(ctx, key, execRaw, params, tc)
		case "http":
			return s.runHTTPTool(ctx, key, execRaw, params, tc)
		default:
			return actool.Errorf("未知自定义工具类型: " + kind), nil
		}
	}
	return actool.Build(actool.Spec{
		Name: key, Description: t.Description, Schema: schema,
		Permissions: func(context.Context, json.RawMessage, permission.Context) permission.Decision {
			return permission.Allowed()
		},
		Run: run,
	})
}

// hasSchemaProps reports whether raw is a JSON-Schema object with ≥1 property.
// http tools require an explicit schema (the auto {args} shell can't name the
// {param} placeholders in URL/headers/body), so an empty schema is rejected.
func hasSchemaProps(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return false
	}
	props, _ := m["properties"].(map[string]any)
	return len(props) > 0
}

// ensureSchema returns the tool's schema, or a thin {args:string} when none given.
func ensureSchema(raw json.RawMessage) map[string]any {
	var m map[string]any
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &m)
	}
	props, _ := m["properties"].(map[string]any)
	if len(props) > 0 {
		return m
	}
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"args": map[string]any{"type": "string", "description": "命令/参数(自由文本)"},
		},
	}
}

// ---------- command:渲染命令 → 复用 Bash 底层 run ----------

func (s *Server) runCommandTool(ctx context.Context, key string, execRaw json.RawMessage, params map[string]any, tc *actool.ToolContext) (actool.Result, error) {
	var spec commandExec
	_ = json.Unmarshal(execRaw, &spec)
	if strings.TrimSpace(spec.Command) == "" {
		return actool.Errorf("command 为空"), nil
	}
	cmd := renderTemplate(spec.Command, params, shellQuote)
	if res := intercept.GateRenderedCommand(ctx, key, cmd); res.Code != "" {
		return actool.Errorf(guard.TargetBlockMessage(res)), nil
	}
	if err := intercept.CheckStatefulTool(ctx, key, nil, cmd, ""); err != nil {
		return actool.Errorf(err.Error()), nil
	}
	payload := map[string]any{"command": cmd}
	if spec.TimeoutMs > 0 {
		payload["timeout_ms"] = spec.TimeoutMs
	}
	bashIn, _ := json.Marshal(payload)
	var (
		res actool.Result
		err error
	)
	if agent.SandboxRequired() {
		workDir := ""
		var env []string
		if tc != nil {
			workDir = tc.WorkingDir
			env = tc.Env
		}
		sresp, serr := agent.ExecInSandbox(ctx, []string{"bash", "-c", cmd}, workDir, spec.TimeoutMs, env)
		if serr != nil {
			res = actool.Errorf(fmt.Sprintf("sandbox command tool failed (ARTEX_SANDBOX=required, no local fallback): %v", serr))
		} else {
			out := sresp.Stdout
			if sresp.Stderr != "" {
				out += "\n" + sresp.Stderr
			}
			if sresp.ExitCode != 0 || sresp.TimedOut {
				res = actool.Errorf(fmt.Sprintf("%s\n\n[exit code %d]", actool.Capture(tc, out), sresp.ExitCode))
			} else {
				res = actool.Text(actool.Capture(tc, out))
			}
		}
	} else {
		res, err = toolguard.NewBash().Call(ctx, bashIn, tc)
	}
	if err == nil && !res.IsError {
		intercept.RecordStatefulReadOnly(ctx, key, nil, cmd, "")
	}
	return res, err
}

// ---------- script(仅 Python):临时文件 + stdin JSON + env ----------

func (s *Server) runScriptTool(ctx context.Context, key string, execRaw json.RawMessage, params map[string]any, tc *actool.ToolContext) (actool.Result, error) {
	var spec scriptExec
	_ = json.Unmarshal(execRaw, &spec)
	if strings.TrimSpace(spec.Code) == "" {
		return actool.Errorf("script code 为空"), nil
	}
	rawParams, _ := json.Marshal(params)
	if err := intercept.CheckStatefulTool(ctx, key, rawParams, spec.Code, ""); err != nil {
		return actool.Errorf(err.Error()), nil
	}
	workDir := ""
	if s.m != nil {
		workDir = s.m.dir
	}
	var sessionEnv []string
	if tc != nil {
		if tc.WorkingDir != "" {
			workDir = tc.WorkingDir
		}
		sessionEnv = tc.Env
	}
	var (
		body string
		err  error
	)
	if agent.SandboxRequired() {
		sresp, serr := execScriptInSandbox(ctx, key, spec.Code, rawParams, workDir, spec.TimeoutMs, sessionEnv)
		if serr != nil {
			err = fmt.Errorf("sandbox script tool failed (ARTEX_SANDBOX=required, no local fallback): %w", serr)
		} else {
			body = sresp.Stdout
			if sresp.Stderr != "" {
				body += "\n" + sresp.Stderr
			}
			if sresp.ExitCode != 0 || sresp.TimedOut {
				err = fmt.Errorf("%s\n[exit code %d]", strings.TrimSpace(body), sresp.ExitCode)
			}
		}
	} else {
		interp := s.pythonInterpreter()
		if interp == "" {
			return actool.Errorf("未配置且未检测到 python 解释器(在系统配置里设置)"), nil
		}
		body, err = execPython(ctx, interp, key, spec.Code, params, workDir, sessionEnv, toolguard.FromEnv().ResolveTimeout(spec.TimeoutMs), s.execPriv)
	}
	if err != nil {
		out := actool.Capture(tc, body)
		if out != "" {
			out += "\n\n"
		}
		return actool.Errorf(out + maskSecrets(err.Error())), nil
	}
	intercept.RecordStatefulReadOnly(ctx, key, rawParams, spec.Code, "")
	return actool.Text(actool.Capture(tc, body)), nil
}

// execPython writes the code to a temp .py under ScriptDir (when executor privilege
// drop is enabled) or workDir/.tools, runs it via interp with the params JSON on
// stdin + scalar params mirrored to TOOL_<NAME> env, and returns combined
// stdout+stderr and any termination error.
func execPython(ctx context.Context, interp, key, code string, params map[string]any, workDir string, sessionEnv []string, timeout time.Duration, priv ...ExecPrivilege) (string, error) {
	ep := firstExecPriv(priv)
	toolsDir := ep.ScriptDir
	if toolsDir == "" {
		toolsDir = filepath.Join(workDir, ".tools")
		if err := os.MkdirAll(toolsDir, 0o755); err != nil {
			return "", err
		}
	}
	f, err := os.CreateTemp(toolsDir, key+"-*.py")
	if err != nil {
		return "", err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := f.WriteString(code); err != nil {
		f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	if err := prepareExecScript(ep, tmp); err != nil {
		return "", err
	}

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	c := exec.Command(interp, "-P", tmp)
	c.Dir = workDir
	extraEnv := toolguard.EnsureTempEnv(workDir, sessionEnv)
	for k, v := range params { // 标量参数镜像成 TOOL_<NAME>
		if sv, ok := scalarStr(v); ok {
			extraEnv = append(extraEnv, "TOOL_"+strings.ToUpper(k)+"="+sv)
		}
	}
	// Keep the executor allowlist as the base when privilege drop is on, then
	// overlay the session proxy env and the per-task temp directory.
	c.Env = toolguard.MergeEnv(agentProcessEnv(ep), extraEnv)
	applyExecCredential(c, ep)
	pj, _ := json.Marshal(params)
	c.Stdin = bytes.NewReader(pj) // 参数 JSON 走 stdin
	res := toolguard.Run(runCtx, toolguard.FromEnv(), c)
	body := res.Output
	if res.OutputTruncated {
		body += "\n\n[output truncated at capture limit]"
	}
	if res.MemoryKilled {
		return body, errors.New(toolguard.FormatMemoryKilled(res.PeakMemoryBytes, res.MemoryLimitBytes, res.KilledByCgroup))
	}
	if res.TimedOut {
		return body, fmt.Errorf("[command timed out (configured limit %s)]", timeout)
	}
	if res.Err != nil {
		return body, fmt.Errorf("[exit: %w]", res.Err)
	}
	return body, nil
}

// ---------- http:原生请求 + 代理 ----------

func (s *Server) runHTTPTool(ctx context.Context, key string, execRaw json.RawMessage, params map[string]any, tc *actool.ToolContext) (actool.Result, error) {
	var spec httpExec
	_ = json.Unmarshal(execRaw, &spec)
	method := strings.ToUpper(strings.TrimSpace(spec.Method))
	if method == "" {
		method = "GET"
	}
	rawURL := renderTemplate(spec.URL, params, identity)
	if strings.TrimSpace(rawURL) == "" {
		return actool.Errorf("http url 为空"), nil
	}
	secretOrigin, originErr := httpToolSecretOrigin(spec, rawURL)
	if originErr != nil {
		return actool.Errorf(originErr.Error()), nil
	}
	var sbPolicy *sandbox.EgressPolicy
	if agent.SandboxRequired() {
		sbPolicy = agent.SandboxEgressPolicy(ctx)
		if err := sbPolicy.CheckURL(ctx, rawURL); err != nil {
			return actool.Errorf("sandbox http tool blocked: " + err.Error()), nil
		}
	}
	if res := intercept.GateRenderedURL(ctx, key, rawURL); res.Code != "" {
		return actool.Errorf(guard.TargetBlockMessage(res)), nil
	}
	if proxy := s.toolOwnProxy(spec); proxy != "" {
		// The proxy is a direct hop: ARTEX dials it itself, so its pin binds
		// the addresses the approval resolved. In required mode it must also
		// be inside the egress scope before any approval is opened.
		if sbPolicy != nil {
			if u, err := url.Parse(gateProxyURL(proxy)); err == nil && u.Host != "" {
				if err := sbPolicy.CheckURL(ctx, "http://"+u.Host+"/"); err != nil {
					return actool.Errorf("sandbox http tool blocked: tool proxy: " + err.Error()), nil
				}
			}
		}
		if res := intercept.GateRenderedURL(intercept.WithDirectHop(ctx), key, gateProxyURL(proxy)); res.Code != "" {
			return actool.Errorf(guard.TargetBlockMessage(res)), nil
		}
	}
	if err := intercept.CheckStatefulTool(ctx, key, nil, rawURL, method); err != nil {
		return actool.Errorf(err.Error()), nil
	}
	var bodyReader io.Reader
	if spec.Body != "" {
		bodyReader = strings.NewReader(renderTemplate(spec.Body, params, identity))
	}
	runCtx, cancel := context.WithTimeout(ctx, timeoutOr(spec.TimeoutMs, 30000))
	defer cancel()
	req, err := http.NewRequestWithContext(runCtx, method, rawURL, bodyReader)
	if err != nil {
		return actool.Errorf(maskSecrets(err.Error())), nil
	}
	httpidentity.Apply(req)
	for k, v := range spec.Headers {
		req.Header.Set(k, renderTemplate(v, params, identity))
	}
	client := &http.Client{Timeout: timeoutOr(spec.TimeoutMs, 30000)}
	client.CheckRedirect = intercept.RedirectCheck(key)
	if sbPolicy != nil {
		client.CheckRedirect = sandboxHTTPRedirectCheck(sbPolicy, client.CheckRedirect)
	}
	if secretOrigin != "" {
		client.CheckRedirect = secretOriginRedirectCheck(secretOrigin, client.CheckRedirect)
	}
	var base http.RoundTripper = http.DefaultTransport
	tr := s.httpToolTransport(ctx, key, spec)
	if sbPolicy != nil {
		// The gate is not read here. In a call with a target scope the tool's
		// own proxy is always dialled through the pinned dialer, which reads
		// the gate at the dial. A gate switched off now and back on before the
		// connection cannot leave the proxy dialled without that check.
		var proxyDial func(ctx context.Context, network, addr, at string) (net.Conn, error)
		if _, scoped := intercept.TargetScopeFromContext(ctx); scoped && s.toolOwnProxy(spec) != "" {
			proxyDial = intercept.PinnedDialerDirectAt(key)
		}
		tr = sandboxHTTPTransport(tr, sbPolicy, proxyDial)
	}
	if tr != nil {
		base = tr
	}
	client.Transport = egress.Current().Transport(key, base)
	resp, err := client.Do(req)
	if err != nil {
		if s.m != nil && (spec.UseRecordingProxy || strings.TrimSpace(spec.Proxy) == strings.TrimSpace(s.m.GlobalProxy())) {
			s.handleProxyToolFailure(runCtx, err)
		}
		return actool.Errorf("请求失败: " + maskSecrets(err.Error())), nil
	}
	defer resp.Body.Close()
	intercept.RecordStatefulReadOnly(ctx, key, nil, rawURL, method)
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	out := map[string]any{"status": resp.StatusCode, "body": string(respBody)}
	b, _ := json.Marshal(out)
	return actool.Text(actool.Capture(tc, string(b))), nil
}

func httpToolHasSecrets(spec httpExec) bool {
	for _, v := range spec.Headers {
		if strings.TrimSpace(v) != "" {
			return true
		}
	}
	return strings.TrimSpace(spec.Body) != ""
}

func validateHTTPToolExecRaw(raw json.RawMessage) error {
	if len(raw) == 0 {
		return nil
	}
	var spec httpExec
	if json.Unmarshal(raw, &spec) != nil {
		return errors.New("invalid HTTP tool exec")
	}
	if !httpToolHasSecrets(spec) {
		return nil
	}
	if _, ok := fixedHTTPOrigin(spec.URL); !ok {
		return errors.New("an HTTP tool with stored headers or body needs a fixed origin: the url scheme, host and port cannot contain parameters")
	}
	return nil
}

func httpToolSecretOrigin(spec httpExec, rawURL string) (string, error) {
	if !httpToolHasSecrets(spec) {
		return "", nil
	}
	fixed, ok := fixedHTTPOrigin(spec.URL)
	if !ok {
		return "", errors.New("this HTTP tool sends stored headers or body, so its url must have a fixed scheme, host and port (no parameters)")
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", errors.New("http url is invalid")
	}
	rendered, err := canonicalOrigin(u)
	if err != nil || rendered != fixed {
		return "", fmt.Errorf("this HTTP tool sends stored headers or body, so the rendered url must stay on %s", fixed)
	}
	return fixed, nil
}

func fixedHTTPOrigin(template string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(template))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", false
	}
	if strings.ContainsAny(u.Scheme, "{}") || strings.ContainsAny(u.Host, "{}") ||
		(u.User != nil && strings.ContainsAny(u.User.String(), "{}")) {
		return "", false
	}
	origin, err := canonicalOrigin(u)
	if err != nil {
		return "", false
	}
	return origin, true
}

func canonicalOrigin(u *url.URL) (string, error) {
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("scheme %q is not http or https", u.Scheme)
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" {
		return "", errors.New("url has no host")
	}
	port := u.Port()
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	if port != "" {
		return scheme + "://" + net.JoinHostPort(host, port), nil
	}
	if strings.Contains(host, ":") {
		return scheme + "://[" + host + "]", nil
	}
	return scheme + "://" + host, nil
}

func secretOriginRedirectCheck(origin string, check func(*http.Request, []*http.Request) error) func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		next, err := canonicalOrigin(req.URL)
		if err != nil || next != origin {
			return errors.New("redirect to a different origin refused: this HTTP tool sends stored headers or body")
		}
		return check(req, via)
	}
}

func sandboxHTTPRedirectCheck(policy *sandbox.EgressPolicy, check func(*http.Request, []*http.Request) error) func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if err := policy.CheckURL(req.Context(), req.URL.String()); err != nil {
			return fmt.Errorf("sandbox http tool blocked redirect: %w", err)
		}
		return check(req, via)
	}
}

// sandboxHTTPTransport makes every connection of an http tool call go through
// the sandbox dialer, which checks the host against the policy and dials only
// the IP it resolved and allowed. proxyDial, when set, opens the tool's own
// proxy: the sandbox dialer passes it the original proxy name and the address
// it allowed, and the gate reads its state at the dial.
func sandboxHTTPTransport(tr *http.Transport, policy *sandbox.EgressPolicy, proxyDial func(ctx context.Context, network, addr, at string) (net.Conn, error)) *http.Transport {
	if tr == nil {
		base, ok := http.DefaultTransport.(*http.Transport)
		if !ok {
			base = &http.Transport{}
		}
		tr = base.Clone()
		tr.Proxy = nil
	}
	tr.DisableKeepAlives = true
	baseDial := tr.DialContext
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if policy == nil {
			return nil, errors.New("sandbox http tool blocked: missing task egress policy")
		}
		dial := baseDial
		if proxyDial != nil {
			dial = func(ctx context.Context, network, at string) (net.Conn, error) {
				return proxyDial(ctx, network, addr, at)
			}
		}
		return agent.SandboxScopeDialContext("http tool", policy, dial)(ctx, network, addr)
	}
	return tr
}

func (s *Server) httpToolTransport(ctx context.Context, key string, spec httpExec) *http.Transport {
	if tr := s.httpProxyTransport(spec); tr != nil {
		if intercept.GateOn(ctx) && !agent.SandboxRequired() && s.toolOwnProxy(spec) != "" {
			tr.DialContext = intercept.PinnedDialerDirect(key)
			tr.DisableKeepAlives = true
		}
		return tr
	}
	if !intercept.GateOn(ctx) {
		return nil
	}
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		base = &http.Transport{}
	}
	tr := base.Clone()
	tr.Proxy = nil
	tr.DialContext = intercept.PinnedDialer(key, true)
	tr.DisableKeepAlives = true
	return tr
}

// httpProxyTransport builds a Transport for the http tool's proxy config, or nil
// (direct). use_recording_proxy routes through the recording proxy + trusts its CA.
func (s *Server) httpProxyTransport(spec httpExec) *http.Transport {
	proxyStr := proxyURLString(spec.Proxy)
	var caFile string
	if spec.UseRecordingProxy && s.m != nil {
		if s.m.TrafficEnabled() {
			if addr := proxyURLString(s.m.ProxyAddr()); addr != "" {
				proxyStr = addr
				caFile = s.m.ProxyCACert()
			}
		} else if global := proxyURLString(s.m.GlobalProxy()); global != "" {
			proxyStr = global
		}
	}
	if proxyStr == "" {
		return nil
	}
	pu, err := url.Parse(proxyStr)
	if err != nil {
		return nil
	}
	tr := &http.Transport{Proxy: http.ProxyURL(pu)}
	if caFile != "" {
		if pem, err := os.ReadFile(caFile); err == nil {
			pool := x509.NewCertPool()
			if pool.AppendCertsFromPEM(pem) {
				tr.TLSClientConfig = &tls.Config{RootCAs: pool}
			}
		}
	}
	return tr
}

func (s *Server) toolOwnProxy(spec httpExec) string {
	if spec.UseRecordingProxy && s.m != nil {
		if tr := s.m.Traffic(); tr != nil && s.m.TrafficEnabled() {
			return ""
		}
		if proxyURLString(s.m.GlobalProxy()) != "" {
			return ""
		}
	}
	proxy := proxyURLString(spec.Proxy)
	if proxy == "" {
		return ""
	}
	if _, err := url.Parse(proxy); err != nil {
		return ""
	}
	return proxy
}

func gateProxyURL(proxy string) string {
	u, err := url.Parse(proxyWithoutCredentials(proxy))
	if err != nil || u.Host == "" {
		return ""
	}
	if s := strings.ToLower(u.Scheme); (s == "socks5" || s == "socks5h") && u.Port() == "" {
		u.Host = strings.TrimSuffix(u.Host, ":") + ":1080"
	}
	return u.String()
}

func proxyURLString(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || strings.Contains(s, "://") {
		return s
	}
	return "http://" + s
}

func proxyWithoutCredentials(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return ""
	}
	u.User = nil
	return u.String()
}

// ---------- helpers ----------

func identity(s string) string { return s }

// shellQuote single-quotes a value for safe shell interpolation.
func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// renderTemplate replaces each {name} (and {{name}}) in the original template in
// a single pass so inserted parameter values are never rescanned.
func renderTemplate(tmpl string, params map[string]any, quote func(string) string) string {
	var b strings.Builder
	b.Grow(len(tmpl))
	for i := 0; i < len(tmpl); {
		start := strings.IndexByte(tmpl[i:], '{')
		if start < 0 {
			b.WriteString(tmpl[i:])
			break
		}
		start += i
		b.WriteString(tmpl[i:start])
		if start+1 < len(tmpl) && tmpl[start+1] == '{' {
			end := strings.Index(tmpl[start+2:], "}}")
			if end >= 0 {
				end += start + 2
				name := tmpl[start+2 : end]
				if v, ok := params[name]; ok {
					b.WriteString(quote(valToStr(v)))
					i = end + 2
					continue
				}
			}
		}
		end := strings.IndexByte(tmpl[start+1:], '}')
		if end < 0 {
			b.WriteString(tmpl[start:])
			break
		}
		end += start + 1
		name := tmpl[start+1 : end]
		if v, ok := params[name]; ok {
			b.WriteString(quote(valToStr(v)))
			i = end + 1
			continue
		}
		b.WriteByte('{')
		i = start + 1
	}
	return b.String()
}

// valToStr renders a param value: scalars as-is, arrays/objects as compact JSON.
func valToStr(v any) string {
	if sv, ok := scalarStr(v); ok {
		return sv
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// scalarStr returns (string, true) for scalar values, ("", false) for arrays/objects.
func scalarStr(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		return x, true
	case bool:
		return fmt.Sprintf("%t", x), true
	case float64:
		if x == float64(int64(x)) {
			return fmt.Sprintf("%d", int64(x)), true
		}
		return fmt.Sprintf("%g", x), true
	case nil:
		return "", true
	default:
		return "", false
	}
}

func execScriptInSandbox(ctx context.Context, key, code string, rawParams []byte, workDir string, timeoutMS int, sessionEnv []string) (sandbox.ExecResponse, error) {
	info, ok := agent.SandboxRunInfoFromContext(ctx)
	baseDir := info.TaskDir
	if !ok || strings.TrimSpace(baseDir) == "" {
		baseDir = workDir
	}
	if strings.TrimSpace(baseDir) == "" {
		return sandbox.ExecResponse{}, errors.New("sandbox script tool: missing task workspace directory")
	}
	if err := os.MkdirAll(baseDir, 0o775); err != nil {
		return sandbox.ExecResponse{}, fmt.Errorf("sandbox script tool: mkdir workspace: %w", err)
	}
	root, err := os.OpenRoot(baseDir)
	if err != nil {
		return sandbox.ExecResponse{}, fmt.Errorf("sandbox script tool: open workspace root: %w", err)
	}
	defer root.Close()

	var nonce [8]byte
	_, _ = rand.Read(nonce[:])
	tag := hex.EncodeToString(nonce[:])
	scriptName := ".artex-tool-" + tag + ".py"
	paramsName := ".artex-tool-" + tag + ".json"

	writeFile := func(name string, data []byte) error {
		f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		_, werr := f.Write(data)
		cerr := f.Close()
		if werr != nil {
			return werr
		}
		return cerr
	}
	if err := writeFile(scriptName, []byte(code)); err != nil {
		return sandbox.ExecResponse{}, fmt.Errorf("sandbox script tool: stage script: %w", err)
	}
	defer root.Remove(scriptName)
	if err := writeFile(paramsName, rawParams); err != nil {
		return sandbox.ExecResponse{}, fmt.Errorf("sandbox script tool: stage params: %w", err)
	}
	defer root.Remove(paramsName)

	wrapper := "import sys; p, s = sys.argv[1], sys.argv[2]; sys.stdin = open(p, 'r', encoding='utf-8'); code = open(s, 'r', encoding='utf-8').read(); exec(compile(code, '<custom-tool>', 'exec'), {'__name__': '__main__'})"
	argv := []string{"python3", "-P", "-c", wrapper, "/workspace/" + paramsName, "/workspace/" + scriptName}
	return agent.ExecInSandbox(ctx, argv, workDir, timeoutMS, sessionEnv)
}
