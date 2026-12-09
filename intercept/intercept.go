// Package intercept implements the user-configurable tool-call interception layer.
// Rules are loaded from the database, cached in memory, and evaluated in priority
// order (highest first) on every PreToolUse event. Three actions are supported:
//
//   - allow: immediately permits the call, skipping lower-priority rules.
//   - deny:  blocks the call and returns a message to the model.
//   - ask:   blocks the call, creates an intercept_pending record, writes an
//     activity to the active conversation, then waits for the user to approve or
//     deny via the /api/intercept/pending/{id}/decide endpoint.
//
// The timeout behaviour is configurable at runtime via SetTimeoutConfig.
package intercept

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/db"
)

// ctxKey is the unexported context key type to avoid collisions.
type ctxKey int

// ConvIDKey stores the active conversation ID in a context.Context so the
// interceptor can associate "ask" pending records with the right conversation.
const ConvIDKey ctxKey = 0

// WithConvID returns a child context carrying convID.
func WithConvID(ctx context.Context, convID int64) context.Context {
	return context.WithValue(ctx, ConvIDKey, convID)
}

// ConvIDFromContext extracts the conversation ID (0 if absent).
func ConvIDFromContext(ctx context.Context) int64 {
	v, _ := ctx.Value(ConvIDKey).(int64)
	return v
}

// taskCtxKey is a separate unexported key type for task context values.
type taskCtxKey int

const (
	taskInfoCtxKey taskCtxKey = 1
	taskEmitCtxKey taskCtxKey = 2
)

type taskCtxInfo struct{ taskID, agentName string }

// WithTaskContext injects task metadata and an emit function into ctx so that
// HandleAsk can tag pending records and write intercept_request activities to
// the task's exploration stream (making them appear inline in session transcripts).
func WithTaskContext(ctx context.Context, taskID, agentName string, emit func(db.Activity)) context.Context {
	ctx = context.WithValue(ctx, taskInfoCtxKey, taskCtxInfo{taskID, agentName})
	if emit != nil {
		ctx = context.WithValue(ctx, taskEmitCtxKey, emit)
	}
	return ctx
}

func taskInfoFromCtx(ctx context.Context) (taskID, agentName string) {
	if v, ok := ctx.Value(taskInfoCtxKey).(taskCtxInfo); ok {
		return v.taskID, v.agentName
	}
	return "", ""
}

func taskEmitFromCtx(ctx context.Context) func(db.Activity) {
	f, _ := ctx.Value(taskEmitCtxKey).(func(db.Activity))
	return f
}

// targetScopeCtxKey is a separate unexported key type for the target-gate scope.
type targetScopeCtxKey struct{}

// DefaultTargetWaitBound is how long a gated tool call may wait for a human
// decision on an unpinned target before it fails with the request left open.
const DefaultTargetWaitBound = 300 * time.Second

// TargetScope binds an asset-target approval to one task or one conversation.
// Enabled is read on every gated call; nil means the gate is off.
type TargetScope struct {
	TaskID             string
	ConversationID     int64
	Enabled            func() bool
	WaitBound          time.Duration
	Interceptor        *Interceptor
	AssessmentIdentity AssessmentIdentity
}

// WithTargetScope returns a child context carrying the target-gate scope.
func WithTargetScope(ctx context.Context, s TargetScope) context.Context {
	return context.WithValue(ctx, targetScopeCtxKey{}, s)
}

// TargetScopeFromContext extracts the target-gate scope.
func TargetScopeFromContext(ctx context.Context) (s TargetScope, ok bool) {
	s, ok = ctx.Value(targetScopeCtxKey{}).(TargetScope)
	return s, ok
}

// compiledRule is an InterceptRule with the regex pre-compiled and the argv
// tokens pre-parsed. bad marks a deny or ask rule whose pattern does not compile.
type compiledRule struct {
	db.InterceptRule
	re   *regexp.Regexp
	argv []string
	bad  bool
}

func compileRule(r db.InterceptRule) (compiledRule, bool) {
	cr := compiledRule{InterceptRule: r}
	switch r.MatchType {
	case "regex":
		re, err := regexp.Compile(r.Pattern)
		if err != nil {
			return cr, false
		}
		cr.re = re
	case "argv":
		tokens, err := ParseArgvPattern(r.Pattern)
		if err != nil {
			return cr, false
		}
		cr.argv = tokens
	}
	return cr, true
}

// pendingManager tracks in-flight approval requests. A classic ask has one
// waiter; a target request can have several.
type pendingManager struct {
	mu sync.Mutex
	ch map[int64][]chan bool
}

func newPendingManager() *pendingManager { return &pendingManager{ch: map[int64][]chan bool{}} }

func (p *pendingManager) add(id int64) chan bool {
	ch := make(chan bool, 1)
	p.mu.Lock()
	p.ch[id] = append(p.ch[id], ch)
	p.mu.Unlock()
	return ch
}

func (p *pendingManager) resolve(id int64, allowed bool) {
	p.mu.Lock()
	waiters := p.ch[id]
	delete(p.ch, id)
	p.mu.Unlock()
	for _, ch := range waiters {
		ch <- allowed
	}
}

func (p *pendingManager) remove(id int64, ch chan bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	waiters := p.ch[id]
	for n, w := range waiters {
		if w == ch {
			waiters = append(waiters[:n:n], waiters[n+1:]...)
			break
		}
	}
	if len(waiters) == 0 {
		delete(p.ch, id)
		return
	}
	p.ch[id] = waiters
}

// Reviewer runs the LLM fallback judge for one tool call and returns its verdict
// as a Decision (Action ∈ allow|ask|deny; empty Action means the reply could not
// be parsed). It is injected by the server layer so the intercept package stays
// free of any llm dependency. profileID == 0 means "use the active/default profile".
type Reviewer func(ctx context.Context, profileID int64, prompt string, input ReviewInput) (Decision, error)

// Completer runs one model completion for the closed-question judge and returns
// the raw reply. The reply is parsed and decided in this package.
type Completer func(ctx context.Context, profileID int64, system, user string) (text string, usedProfileID int64, err error)

// Interceptor loads intercept rules from the database and evaluates them on
// tool calls. It is safe for concurrent use.
type Interceptor struct {
	db            *db.DB
	mu            sync.RWMutex
	cached        []compiledRule
	enabledTools  map[string]bool
	loadFailed    bool
	pending       *pendingManager
	reviewer      Reviewer
	completer     Completer
	upstreamProxy func() bool
	toolProxy     func(string) bool
	derivedExempt func() []string
	targets       targetStore
	resolve       *resolveCache
	firstUse      sync.Map
	dial          func(ctx context.Context, network, addr string) (net.Conn, error)
}

// SetReviewer installs the LLM fallback judge callback. Passing nil disables it.
func (i *Interceptor) SetReviewer(r Reviewer) {
	i.mu.Lock()
	i.reviewer = r
	i.mu.Unlock()
}

// SetCompleter installs the closed-question judge callback. Nil disables it.
func (i *Interceptor) SetCompleter(c Completer) {
	i.mu.Lock()
	i.completer = c
	i.mu.Unlock()
}

// SetUpstreamProxyCheck reports whether target traffic leaves through an upstream proxy.
func (i *Interceptor) SetUpstreamProxyCheck(f func() bool) {
	i.mu.Lock()
	i.upstreamProxy = f
	i.mu.Unlock()
}

// SetToolProxyCheck reports whether one tool routes its own traffic through a proxy.
func (i *Interceptor) SetToolProxyCheck(f func(string) bool) {
	i.mu.Lock()
	i.toolProxy = f
	i.mu.Unlock()
}

// defaultEnabledTools is the hard-coded set of tools that enter the intercept
// rule system when no intercept_enabled_tools setting has been saved.
var defaultEnabledTools = []string{
	"Bash", "WebFetch", "web_search",
	"shell_open", "shell_send",
	"Write", "Edit", "MultiEdit",
	"ExecuteExtraTool", "Monitor",
}

// New creates an Interceptor backed by d. The rule cache is lazy-loaded on
// first use.
func New(d *db.DB) *Interceptor {
	return &Interceptor{db: d, pending: newPendingManager(),
		targets: dbTargetStore{d}, resolve: newResolveCache(systemResolver{}), dial: baseDial}
}

// Invalidate clears the in-memory rule cache and the enabled-tools cache.
// The next call to Match or IsToolEnabled will reload from the database.
// Call this after any CRUD operation on rules or tool config.
func (i *Interceptor) Invalidate() {
	i.mu.Lock()
	i.cached = nil
	i.enabledTools = nil
	i.mu.Unlock()
}

func (i *Interceptor) loadLocked() error {
	rules, err := i.db.ListInterceptRules()
	var val string
	var ok bool
	if err == nil {
		val, ok, err = i.db.GetSetting("intercept_enabled_tools")
	}
	if err != nil {
		if !i.loadFailed {
			i.loadFailed = true
			slog.Error("[intercept] the rule store cannot be read; every tool call is denied until it can", "err", err)
		}
		return err
	}
	i.loadFailed = false
	var out []compiledRule
	for _, r := range rules {
		if !r.Enabled {
			continue
		}
		cr, compiled := compileRule(r)
		if !compiled {
			if r.Action != "deny" && r.Action != "ask" {
				continue
			}
			cr.bad, cr.Action = true, "deny"
			cr.Message = "intercept rule [" + r.Name + "] has a pattern that does not compile; calls are blocked until the rule is fixed or disabled"
		}
		out = append(out, cr)
	}
	i.cached = out
	i.enabledTools = enabledToolsFromSetting(val, ok)
	return nil
}

func storeUnreadableDecision() Decision {
	return Decision{Action: "deny", Message: "the intercept rules could not be loaded, so the call cannot be checked; it is blocked until the rule store is readable again"}
}

func enabledToolsFromSetting(val string, ok bool) map[string]bool {
	m := make(map[string]bool, len(defaultEnabledTools))
	for _, n := range defaultEnabledTools {
		m[n] = true
	}
	if !ok {
		return m
	}
	var names []string
	if json.Unmarshal([]byte(val), &names) != nil {
		return m
	}
	m = make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}

func (i *Interceptor) rules() ([]compiledRule, error) {
	i.mu.RLock()
	if i.cached != nil {
		out := i.cached
		i.mu.RUnlock()
		return out, nil
	}
	i.mu.RUnlock()

	i.mu.Lock()
	defer i.mu.Unlock()
	if i.cached != nil {
		return i.cached, nil
	}
	if err := i.loadLocked(); err != nil {
		return nil, err
	}
	return i.cached, nil
}

// IsToolEnabled returns true if the named tool is in the intercept-enabled set
// (i.e. it should enter the rule-matching path). Uses the same double-check lock
// pattern as rules().
func (i *Interceptor) IsToolEnabled(name string) bool {
	i.mu.RLock()
	if i.enabledTools != nil {
		v := i.enabledTools[name]
		i.mu.RUnlock()
		return v
	}
	i.mu.RUnlock()

	i.mu.Lock()
	defer i.mu.Unlock()
	if i.enabledTools == nil {
		if err := i.loadLocked(); err != nil {
			return true
		}
	}
	return i.enabledTools[name]
}

// GetEnabledTools returns the ordered list of tool names that are currently
// configured to enter the intercept rule system. When the setting has never been
// saved the hard-coded default list is returned.
func (i *Interceptor) GetEnabledTools() ([]string, error) {
	val, ok, err := i.db.GetSetting("intercept_enabled_tools")
	if err != nil {
		return nil, err
	}
	if !ok {
		out := make([]string, len(defaultEnabledTools))
		copy(out, defaultEnabledTools)
		return out, nil
	}
	var names []string
	if err := json.Unmarshal([]byte(val), &names); err != nil {
		return []string{}, nil
	}
	return names, nil
}

// SetEnabledTools persists the list of tool names that should enter the intercept
// rule system, then invalidates the cache so the next call picks up the new list.
func (i *Interceptor) SetEnabledTools(tools []string) error {
	b, err := json.Marshal(tools)
	if err != nil {
		return err
	}
	if err := i.db.SetSetting("intercept_enabled_tools", string(b)); err != nil {
		return err
	}
	i.Invalidate()
	return nil
}

// Decision is the outcome of a successful rule match.
type Decision struct {
	ModelInput       json.RawMessage
	ModelInputDigest string
	ModelFallback    bool
	RuleName         string
	ConfigDigest     string
	ProfileID        int64
	Action           string // "allow" | "deny" | "ask"
	Message          string
	RuleID           int64
	TimeoutEnabled   bool
	TimeoutSeconds   int
	TimeoutAction    string // "deny" | "allow"
	JudgeAnswers     []db.JudgeAnswer
}

// --- LLM fallback judge ---

// Judge settings keys (stored in the settings KV table). See docs §3.
const (
	settingJudgeEnabled          = "llm_judge_enabled"
	settingJudgeProfileID        = "llm_judge_profile_id"
	settingJudgePrompt           = "llm_judge_prompt"
	settingJudgeTimeoutSecs      = "llm_judge_timeout_seconds"
	settingJudgeRetryCount       = "llm_judge_retry_count"
	settingJudgeRetryIntervalMS  = "llm_judge_retry_interval_ms"
	settingJudgeFailAction       = "llm_judge_fail_action"
	settingJudgeAskTimeoutSecs   = "llm_judge_ask_timeout_seconds"
	settingJudgeAskTimeoutAction = "llm_judge_ask_timeout_action"
	settingJudgeIncompleteScript = "llm_judge_incomplete_script_action"
	settingJudgeConfidence       = "llm_judge_confidence_threshold"
	settingJudgeMode             = "llm_judge_mode"
)

// Judge modes. Empty or unknown stays freeform so an upgrade keeps the existing
// reviewer, including Jev. Closed is opt-in via llm_judge_mode=closed.
const (
	JudgeModeClosed   = "closed"
	JudgeModeFreeform = "freeform"
)

// Judge default values.
const (
	defaultJudgeTimeoutSecs      = 15
	defaultJudgeRetryCount       = 3
	defaultJudgeFailAction       = "ask"
	defaultJudgeAskTimeoutSecs   = 300
	defaultJudgeAskTimeoutAction = "deny"
	defaultJudgeConfidence       = 0.55
	// DefaultIncompleteScriptAction keeps incomplete snapshots with the judge.
	DefaultIncompleteScriptAction = "model"
)

// JudgeConfig is the resolved LLM-fallback-judge configuration. Prompt is always
// non-empty (falls back to DefaultJudgePrompt).
type JudgeConfig struct {
	Enabled                bool    `json:"enabled"`
	ProfileID              int64   `json:"profile_id"` // 0 = follow active/default
	Prompt                 string  `json:"prompt"`
	TimeoutSeconds         int     `json:"timeout_seconds"` // per attempt
	RetryCount             int     `json:"retry_count"`     // additional attempts; 0 = disabled
	RetryIntervalMS        int     `json:"retry_interval_ms"`
	FailAction             string  `json:"fail_action"` // allow|ask|deny
	AskTimeoutSeconds      int     `json:"ask_timeout_seconds"`
	AskTimeoutAction       string  `json:"ask_timeout_action"`       // allow|deny
	IncompleteScriptAction string  `json:"incomplete_script_action"` // ask|model
	ConfidenceThreshold    float64 `json:"confidence_threshold"`     // Jev only; below this becomes ask
	Mode                   string  `json:"mode,omitempty"`           // closed|freeform; empty reads as freeform
}

// judgeConfig reads the judge configuration from settings, applying defaults for
// missing/invalid keys. Read fresh on each fallback judgement — the LLM call that
// follows dwarfs a few KV reads, and freshness avoids a cache-invalidation path.
func (i *Interceptor) judgeConfig() JudgeConfig {
	c := JudgeConfig{
		Enabled:                i.db.GetBool(settingJudgeEnabled, false),
		ProfileID:              int64(i.getSettingInt(settingJudgeProfileID, 0)),
		TimeoutSeconds:         i.getSettingInt(settingJudgeTimeoutSecs, defaultJudgeTimeoutSecs),
		RetryCount:             min(max(i.getSettingInt(settingJudgeRetryCount, defaultJudgeRetryCount), 0), MaxJudgeRetryCount),
		RetryIntervalMS:        min(max(i.getSettingInt(settingJudgeRetryIntervalMS, defaultJudgeRetryIntervalMS), 0), MaxJudgeRetryIntervalMS),
		FailAction:             i.getSettingChoice(settingJudgeFailAction, defaultJudgeFailAction, "allow", "ask", "deny"),
		AskTimeoutSeconds:      i.getSettingInt(settingJudgeAskTimeoutSecs, defaultJudgeAskTimeoutSecs),
		AskTimeoutAction:       i.getSettingChoice(settingJudgeAskTimeoutAction, defaultJudgeAskTimeoutAction, "allow", "deny"),
		IncompleteScriptAction: i.getSettingChoice(settingJudgeIncompleteScript, DefaultIncompleteScriptAction, "ask", "model"),
		ConfidenceThreshold:    i.getSettingFloat(settingJudgeConfidence, defaultJudgeConfidence),
		Mode:                   i.getSettingChoice(settingJudgeMode, JudgeModeFreeform, JudgeModeClosed, JudgeModeFreeform),
	}
	// Prompt: stored value if non-empty, else the built-in template.
	if v, ok, _ := i.db.GetSetting(settingJudgePrompt); ok && strings.TrimSpace(v) != "" {
		c.Prompt = v
	} else {
		c.Prompt = DefaultJudgePrompt
	}
	if c.TimeoutSeconds <= 0 {
		c.TimeoutSeconds = defaultJudgeTimeoutSecs
	}
	if c.AskTimeoutSeconds <= 0 {
		c.AskTimeoutSeconds = defaultJudgeAskTimeoutSecs
	}
	if c.ConfidenceThreshold < 0 || c.ConfidenceThreshold > 1 {
		c.ConfidenceThreshold = defaultJudgeConfidence
	}
	return c
}

func (i *Interceptor) getSettingFloat(key string, def float64) float64 {
	v, ok, err := i.db.GetSetting(key)
	if err != nil || !ok {
		return def
	}
	n, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
	if err != nil {
		return def
	}
	return n
}

func (i *Interceptor) getSettingInt(key string, def int) int {
	v, ok, err := i.db.GetSetting(key)
	if err != nil || !ok {
		return def
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		return def
	}
	return n
}

func (i *Interceptor) getSettingChoice(key, def string, allowed ...string) string {
	v, ok, err := i.db.GetSetting(key)
	if err != nil || !ok {
		return def
	}
	v = strings.TrimSpace(v)
	for _, a := range allowed {
		if v == a {
			return v
		}
	}
	return def
}

// GetJudgeConfig returns the resolved judge configuration for the API/UI. Prompt
// is the effective prompt (built-in template when unset), so the UI can prefill.
func (i *Interceptor) GetJudgeConfig() JudgeConfig { return i.judgeConfig() }

// SetJudgeConfig persists the judge configuration. An empty Prompt clears the
// override (the built-in template is used again).
func (i *Interceptor) SetJudgeConfig(c JudgeConfig) error {
	if err := c.ValidateRetry(); err != nil {
		return err
	}
	if c.ConfidenceThreshold < 0 || c.ConfidenceThreshold > 1 {
		return fmt.Errorf("confidence_threshold 必须在 0 到 1 之间")
	}
	if err := i.db.SetBool(settingJudgeEnabled, c.Enabled); err != nil {
		return err
	}
	mode := c.Mode
	if mode != JudgeModeClosed && mode != JudgeModeFreeform {
		mode = JudgeModeFreeform
	}
	if err := i.db.SetSetting(settingJudgeMode, mode); err != nil {
		return err
	}
	if err := i.db.SetSetting(settingJudgeProfileID, strconv.FormatInt(c.ProfileID, 10)); err != nil {
		return err
	}
	// Store the prompt only when it differs from the built-in template, so version
	// updates to DefaultJudgePrompt flow through for users who never customized it.
	promptToStore := ""
	if strings.TrimSpace(c.Prompt) != "" && strings.TrimSpace(c.Prompt) != strings.TrimSpace(DefaultJudgePrompt) {
		promptToStore = c.Prompt
	}
	if err := i.db.SetSetting(settingJudgePrompt, promptToStore); err != nil {
		return err
	}
	if err := i.db.SetSetting(settingJudgeTimeoutSecs, strconv.Itoa(c.TimeoutSeconds)); err != nil {
		return err
	}
	if err := i.db.SetSetting(settingJudgeRetryCount, strconv.Itoa(c.RetryCount)); err != nil {
		return err
	}
	if err := i.db.SetSetting(settingJudgeRetryIntervalMS, strconv.Itoa(c.RetryIntervalMS)); err != nil {
		return err
	}
	if err := i.db.SetSetting(settingJudgeFailAction, c.FailAction); err != nil {
		return err
	}
	if err := i.db.SetSetting(settingJudgeAskTimeoutSecs, strconv.Itoa(c.AskTimeoutSeconds)); err != nil {
		return err
	}
	if err := i.db.SetSetting(settingJudgeAskTimeoutAction, c.AskTimeoutAction); err != nil {
		return err
	}
	if err := i.db.SetSetting(settingJudgeIncompleteScript, c.IncompleteScriptAction); err != nil {
		return err
	}
	if err := i.db.SetSetting(settingJudgeConfidence, strconv.FormatFloat(c.ConfidenceThreshold, 'f', 4, 64)); err != nil {
		return err
	}
	return nil
}

// Judge runs the LLM fallback judge for a tool call that matched no rule. It
// returns (Decision, true) when the judge produced a terminal verdict, or
// (Decision{}, false) when the fallback is disabled or not wired (caller then
// keeps the current behavior: allow). On model error or an unparseable reply it
// retries up to RetryCount times, then falls back to the configured FailAction.
// Ask verdicts carry the human-approval
// timeout so the existing HandleAsk consumes them unchanged.
func (i *Interceptor) Judge(ctx context.Context, tool string, arguments json.RawMessage) (Decision, bool) {
	cfg := i.judgeConfig()
	i.mu.RLock()
	rv, cp := i.reviewer, i.completer
	i.mu.RUnlock()
	if cfg.Mode == JudgeModeClosed {
		return judgeWith(ctx, cfg, rv, cp, tool, arguments)
	}
	_ = cp
	if !cfg.Enabled || rv == nil {
		return Decision{}, false
	}

	cctx := ctx
	cancel := func() {}
	if cfg.TimeoutSeconds > 0 {
		cctx, cancel = context.WithTimeout(ctx, time.Duration(cfg.TimeoutSeconds)*time.Second)
	}

	input, contextErr := BuildReviewInput(cctx, tool, arguments)
	cancel() // Capture once; each model attempt gets its own timeout below.
	cfg.Prompt = EffectiveJudgePrompt(cfg.Prompt)
	var out Decision
	var err error
	var modelInput []byte
	if contextErr != nil {
		// Invalid current arguments cannot be reviewed faithfully, regardless of
		// the configured model-failure strategy. A human must resolve the input.
		out = Decision{Action: "ask", ModelFallback: true, Message: "审查上下文不完整，需要人工确认：" + contextErr.Error()}
	} else {
		modelInput, _ = json.Marshal(input)
		out, err = reviewWithRetry(ctx, cfg, rv, input)
	}
	if err != nil {
		out = Decision{ProfileID: out.ProfileID, ModelFallback: true, Action: cfg.FailAction, Message: "模型审批失败,按失败策略处理: " + err.Error()}
	}
	// By default the model receives snapshot read errors and its verdict is
	// honored. Operators may explicitly require human review when an incomplete
	// snapshot would otherwise be allowed.
	out = applyIncompleteScriptPolicy(input, out, cfg.IncompleteScriptAction)
	switch out.Action {
	case "allow", "ask", "deny":
		// valid verdict
	default:
		out = Decision{ProfileID: out.ProfileID, ModelFallback: true, Action: cfg.FailAction, Message: "模型输出无法解析,按失败策略处理"}
	}
	// A model verdict never carries a rule; keep RuleID 0 (→ NULL) for history.
	out.RuleID = 0
	if len(modelInput) > 0 {
		out.ModelInput = modelInput
		out.ModelInputDigest = digestInput(modelInput)
	}
	if out.ProfileID != 0 {
		cfg.ProfileID = out.ProfileID
	}
	out.ProfileID = cfg.ProfileID
	configJSON, _ := json.Marshal(cfg)
	out.ConfigDigest = digestInput(configJSON)
	if out.Message == "" {
		out.Message = "[模型] " + judgeActionLabel(out.Action)
	} else if !strings.HasPrefix(out.Message, "[模型]") {
		out.Message = "[模型] " + out.Message
	}
	if out.Action == "ask" {
		out.TimeoutEnabled = true
		out.TimeoutSeconds = cfg.AskTimeoutSeconds
		out.TimeoutAction = cfg.AskTimeoutAction
	}
	return out, true
}

func applyIncompleteScriptPolicy(input ReviewInput, out Decision, policy string) Decision {
	if input.ScriptCaptureStatus == "incomplete" && policy != "model" && out.Action == "allow" {
		out.Action = "ask"
		out.Message = "脚本未能完整附加，无法排除隐藏副作用，需要人工确认"
	}
	return out
}

func judgeActionLabel(action string) string {
	switch action {
	case "allow":
		return "放行"
	case "deny":
		return "拦截"
	case "ask":
		return "转人工审批"
	default:
		return action
	}
}

// judgeWith is the closed-question path and the freeform path the closed-judge
// tests exercise. Production freeform and Jev stay in Judge unless mode is closed.
// An empty mode here is closed, matching the closed-judge contract.
func judgeWith(ctx context.Context, cfg JudgeConfig, rv Reviewer, cp Completer, tool string, arguments json.RawMessage) (Decision, bool) {
	closed := cfg.Mode != JudgeModeFreeform
	if !cfg.Enabled || (!closed && rv == nil) {
		return Decision{}, false
	}
	cctx := ctx
	if cfg.TimeoutSeconds > 0 {
		var cancel context.CancelFunc
		cctx, cancel = context.WithTimeout(ctx, time.Duration(cfg.TimeoutSeconds)*time.Second)
		defer cancel()
	}
	var input ReviewInput
	var contextErr error
	if !closed {
		input, contextErr = BuildReviewInput(cctx, tool, arguments)
	}
	policy := cfg.Prompt
	cfg.Prompt = EffectiveJudgePrompt(cfg.Prompt)
	var out Decision
	var err error
	var modelInput []byte
	switch {
	case closed:
		out, modelInput = judgeClosed(cctx, cp, cfg.ProfileID, policy, tool, arguments)
	case contextErr != nil:
		out = Decision{Action: "ask", ModelFallback: true, Message: "review context incomplete, manual confirmation required: " + contextErr.Error()}
	default:
		modelInput, _ = json.Marshal(input)
		out, err = rv(cctx, cfg.ProfileID, cfg.Prompt, input)
	}
	if err != nil {
		out = Decision{ProfileID: out.ProfileID, ModelFallback: true, Action: cfg.FailAction, Message: "model review failed, applying failure policy: " + err.Error()}
	}
	switch out.Action {
	case "allow", "ask", "deny":
	default:
		out = Decision{ProfileID: out.ProfileID, ModelFallback: true, Action: cfg.FailAction, Message: "model output unparsable, applying failure policy"}
	}
	out.RuleID = 0
	if len(modelInput) > 0 {
		out.ModelInput = modelInput
		out.ModelInputDigest = digestInput(modelInput)
	}
	if out.ProfileID != 0 {
		cfg.ProfileID = out.ProfileID
	}
	out.ProfileID = cfg.ProfileID
	configJSON, _ := json.Marshal(cfg)
	out.ConfigDigest = digestInput(configJSON)
	out.Message = JudgeReason(out.Action, out.Message)
	if out.Action == "ask" {
		out.TimeoutEnabled = true
		out.TimeoutSeconds = cfg.AskTimeoutSeconds
		out.TimeoutAction = cfg.AskTimeoutAction
	}
	return out, true
}

// JudgeReason prefixes a judge verdict so readers record decision_source=model.
func JudgeReason(action, message string) string {
	label := action
	switch action {
	case "allow":
		label = "allow"
	case "deny":
		label = "deny"
	case "ask":
		label = "ask"
	}
	if message == "" {
		return db.ModelReasonPrefix + " " + label
	}
	if !strings.HasPrefix(message, db.ModelReasonPrefix) {
		return db.ModelReasonPrefix + " " + message
	}
	return message
}

// Match evaluates the rule list (priority DESC) against a tool call.
// Returns (Decision, true) for the first matching enabled rule, or
// (Decision{}, false) if no rule matches.
//
// A deny or ask argv rule that may match (a program, a shell payload, or a
// script feed known only when the command runs) asks instead of answering
// "no match". A later rule that actually matches still decides when it denies,
// because a deny is stricter than that ask. A deny rule's possible match times
// out to deny.
func (i *Interceptor) Match(toolName string, input []byte) (Decision, bool) {
	rules, err := i.rules()
	if err != nil {
		return storeUnreadableDecision(), true
	}
	if len(rules) == 0 {
		return Decision{}, false
	}
	var possible *Decision
	var bash bashParseCache
	for _, r := range rules {
		if !r.bad && r.MatchType == "argv" && (r.Action == "deny" || r.Action == "ask") {
			m := argvNoMatch
			if r.MatchTarget == "tool_input" {
				if f, ok := bash.fileOf(toolName, input); ok {
					m = argvCompoundMatchFile(r.argv, f)
				}
			}
			if m == argvPossible && possible == nil {
				d := possibleArgvDecision(r)
				possible = &d
			}
			if m == argvMatched && (possible == nil || r.Action == "deny") {
				return persistenceDecision(r), true
			}
			continue
		}
		if ruleMatches(r, toolName, input) && (possible == nil || r.Action == "deny") {
			return persistenceDecision(r), true
		}
	}
	if possible != nil {
		return *possible, true
	}
	return Decision{}, false
}

// possibleArgvDecision answers a deny or ask argv rule that may match. An ask
// rule asks as configured. A deny rule asks too, and its approval times out to
// deny: denying outright would also refuse ordinary commands whose program is
// a variable, with no way for an operator to let one through.
func possibleArgvDecision(r compiledRule) Decision {
	d := persistenceDecision(r)
	if r.Action == "deny" {
		d.Action = "ask"
		d.TimeoutAction = "deny"
	}
	d.Message = "intercept rule [" + r.Name + "] may match this command: part of it is only known when it runs, manual approval required"
	return d
}

const builtinRulePrefix = "[内置]"

// MatchBuiltin is Match restricted to built-in deny rules. The local seed uses
// the Chinese prefix 「[内置]」; the English 「[built-in]」 is accepted too.
func (i *Interceptor) MatchBuiltin(toolName string, input []byte) (Decision, bool) {
	i.mu.RLock()
	loaded := i.cached != nil
	i.mu.RUnlock()
	if !loaded && i.db == nil {
		return Decision{}, false
	}
	if !i.IsToolEnabled(toolName) {
		return Decision{}, false
	}
	rules, err := i.rules()
	if err != nil {
		return storeUnreadableDecision(), true
	}
	for _, r := range rules {
		if r.Action != "deny" || !isBuiltinRuleName(r.Name) || !ruleMatches(r, toolName, input) {
			continue
		}
		msg := r.Message
		if msg == "" {
			msg = defaultMessage(r.Action, r.Name)
		}
		return Decision{RuleName: r.Name, Action: r.Action, Message: msg, RuleID: r.ID}, true
	}
	return Decision{}, false
}

func isBuiltinRuleName(name string) bool {
	return strings.HasPrefix(name, builtinRulePrefix) || strings.HasPrefix(name, "[built-in]")
}

// SetRulesForTest installs rules without a database.
func (i *Interceptor) SetRulesForTest(rules []db.InterceptRule) {
	out := []compiledRule{}
	for _, r := range rules {
		if !r.Enabled {
			continue
		}
		cr, ok := compileRule(r)
		if !ok {
			panic("SetRulesForTest: bad pattern " + r.Pattern)
		}
		out = append(out, cr)
	}
	tools := make(map[string]bool, len(defaultEnabledTools))
	for _, n := range defaultEnabledTools {
		tools[n] = true
	}
	i.mu.Lock()
	i.cached, i.enabledTools = out, tools
	i.mu.Unlock()
}

// ruleMatches reports whether r applies to the call. tool_input string and regex
// rules are tried against the raw JSON and each decoded string, so a newline
// escaped inside JSON still matches. argv rules match the parsed command.
func ruleMatches(r compiledRule, toolName string, input []byte) bool {
	if r.bad {
		return true
	}
	if r.MatchType == "argv" {
		if r.Action == "allow" {
			if CheckArgvAllow(r.argv) != nil {
				return false
			}
			return r.MatchTarget == "tool_input" && argvRuleMatches(r.argv, toolName, input)
		}
		if r.Action == "deny" || r.Action == "ask" {
			// A possible match (a program or payload known only at run time)
			// still counts: callers that only have a boolean, such as the
			// built-in deny pass, fail closed.
			return r.MatchTarget == "tool_input" && argvCompoundMatch(r.argv, toolName, input) != argvNoMatch
		}
		return false
	}
	values := inputStrings(input)
	switch r.MatchTarget {
	case "tool_name":
		return r.matchString(toolName)
	case "tool_input":
		if r.matchString(string(input)) {
			return true
		}
		for _, v := range values {
			if r.matchString(v) {
				return true
			}
		}
		if r.Action == "deny" || r.Action == "ask" {
			if decoded, ok := bashDecodedInput(toolName, input); ok && r.matchString(decoded) {
				return true
			}
		}
	}
	return false
}

func (r compiledRule) matchString(s string) bool {
	if r.MatchType == "regex" {
		return r.re != nil && r.re.MatchString(s)
	}
	return strings.Contains(s, r.Pattern)
}

// inputStrings returns every string value in a JSON tool input, at any depth.
// Object keys are skipped. It returns nil if the input is not valid JSON.
func inputStrings(input []byte) []string {
	var doc any
	if json.Unmarshal(input, &doc) != nil {
		return nil
	}
	var out []string
	var walk func(any)
	walk = func(v any) {
		switch v := v.(type) {
		case string:
			out = append(out, v)
		case []any:
			for _, e := range v {
				walk(e)
			}
		case map[string]any:
			for _, e := range v {
				walk(e)
			}
		}
	}
	walk(doc)
	return out
}

func defaultMessage(action, name string) string {
	switch action {
	case "deny":
		return "拦截规则 [" + name + "] 禁止执行此工具"
	case "ask":
		return "拦截规则 [" + name + "] 要求用户审批，请等待"
	default:
		return ""
	}
}

// Log records an allow/deny rule or model decision into intercept_pending as an ALREADY-decided
// row (status = "allowed" | "denied"), for observability. Unlike HandleAsk it does NOT
// block and needs no user action — it makes explicit review decisions visible on the history
// page (GET /api/intercept/history) and the task's intercept list. Best-effort: a DB
// error is swallowed so logging never changes the tool call's outcome. The pending list
// (status='pending') is unaffected, so it still shows only asks awaiting a decision.
func (i *Interceptor) Log(ctx context.Context, convID int64, dec Decision, toolName string, input []byte, status string) {
	if i.db == nil {
		return
	}
	taskID, agentName := taskInfoFromCtx(ctx)
	audit := auditFor(ctx, dec, input, status)
	id, err := i.db.CreateDecidedIntercept(dec.RuleID, convID, taskID, agentName, toolName, input, status, dec.Message, audit)
	if err == nil {
		i.bindResult(ctx, id, audit)
	}
}

// HandleAsk creates a pending approval record and blocks until the user decides
// (via /api/intercept/pending/{id}/decide) or the per-rule timeout elapses.
// Returns true if the user approved.
//
// convID == 0 means no active conversation (background pentest task). The
// pending record is still created (conversation_id = NULL) so the approvals
// page shows it and the sidebar badge lights up. The worker thread blocks just
// like in a chat session — the user must visit the approvals page to unblock it.
func (i *Interceptor) HandleAsk(ctx context.Context, convID int64, dec Decision, toolName string, input []byte) bool {
	ruleID := dec.RuleID
	taskID, agentName := taskInfoFromCtx(ctx)
	taskEmit := taskEmitFromCtx(ctx)

	audit := auditFor(ctx, dec, input, "pending")
	pendingID, err := i.db.CreateInterceptPending(ruleID, convID, taskID, agentName, toolName, input, dec.Message, audit)
	if err != nil {
		return false
	}

	i.bindResult(ctx, pendingID, audit)
	ch := i.pending.add(pendingID)
	defer i.pending.remove(pendingID, ch)
	// Polling clients can decide after INSERT commits but before the channel is
	// registered. Re-read after registration so that decision cannot be lost;
	// later decisions will be delivered through ch.
	if saved, err := i.db.GetInterceptDetail(pendingID); err == nil && saved != nil && saved.Status != "pending" {
		return saved.Status == "allowed" || (saved.Audit != nil && saved.Audit.EffectiveAction == "allow")
	}

	detail, _ := json.Marshal(map[string]any{
		"pending_id": pendingID,
		"tool":       toolName,
		"input":      json.RawMessage(input),
	})
	activity := db.Activity{
		Kind:    "intercept_request",
		Summary: fmt.Sprintf("工具 %s 请求审批 (#%d)", toolName, pendingID),
		Detail:  string(detail),
	}

	if convID != 0 {
		// Chat session: write inline card to the conversation stream.
		_, _ = i.db.AppendConvActivity(convID, activity)
	} else if taskEmit != nil {
		// Task worker: emit to the exploration activity stream so it appears
		// inline in the session transcript (the emit fn stamps NodeID + Worker).
		taskEmit(activity)
	}

	if !dec.TimeoutEnabled {
		// No timeout: wait indefinitely until user decides or worker stops.
		select {
		case allowed := <-ch:
			return allowed
		case <-ctx.Done():
			_, _ = i.db.ResolveIntercept(pendingID, "denied", "deny", "工作已取消")
			_ = i.db.CompleteIntercept(pendingID, audit.RunID, audit.ToolUseID, "not_executed", "执行前工作已取消", false)
			return false
		}
	}

	secs := dec.TimeoutSeconds
	if secs <= 0 {
		secs = 60
	}
	timer := time.NewTimer(time.Duration(secs) * time.Second)
	defer timer.Stop()
	select {
	case allowed := <-ch:
		return allowed
	case <-timer.C:
		allowed := dec.TimeoutAction == "allow"
		action := "deny"
		if allowed {
			action = "allow"
		}
		resolved, err := i.db.ResolveIntercept(pendingID, "timeout", action, "审批超时，按超时策略处理")
		if err != nil {
			return false
		}
		if !resolved {
			detail, err := i.db.GetInterceptDetail(pendingID)
			return err == nil && detail != nil && (detail.Status == "allowed" || (detail.Audit != nil && detail.Audit.EffectiveAction == "allow"))
		}
		return allowed
	case <-ctx.Done():
		_, _ = i.db.ResolveIntercept(pendingID, "denied", "deny", "工作已取消")
		_ = i.db.CompleteIntercept(pendingID, audit.RunID, audit.ToolUseID, "not_executed", "执行前工作已取消", false)
		return false
	}
}

var ErrAlreadyDecided = errors.New("审批已处理或不存在，请刷新记录")

// Decide resolves a pending request. approver and remoteAddr are optional and
// recorded on target-gate pins. Classic asks keep the existing Chinese reasons.
func (i *Interceptor) Decide(pendingID int64, allowed bool, who ...string) error {
	approver, remoteAddr := "", ""
	if len(who) > 0 {
		approver = who[0]
	}
	if len(who) > 1 {
		remoteAddr = who[1]
	}
	status := "denied"
	if allowed {
		status = "allowed"
	}
	action, reason := "deny", "人工拒绝执行"
	if allowed {
		action, reason = "allow", "人工允许执行"
	}
	targetKey, err := i.db.TargetRequestKey(pendingID)
	if err != nil {
		return err
	}
	var resolved bool
	if targetKey != "" {
		_, resolved, err = i.db.ResolveTargetRequest(pendingID, allowed, approver, remoteAddr)
	} else {
		resolved, err = i.db.ResolveInterceptBy(pendingID, status, action, reason, "human", approver, remoteAddr)
	}
	if err != nil {
		return err
	}
	if !resolved {
		return ErrAlreadyDecided
	}
	i.pending.resolve(pendingID, allowed)
	return nil
}
