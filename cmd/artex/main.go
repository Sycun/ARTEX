// Command artex runs the ARTEX backend: the dual SQLite graph stores,
// the event-driven exploration engine, and the JSON HTTP API consumed by the
// shadcn/ui frontend.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/config"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/internal/toolguard"
	"github.com/Autumn-27/artex/sandbox"
	"github.com/Autumn-27/artex/selfupdate"
	"github.com/Autumn-27/artex/server"
)

// version is the build version, injected at release time via
// -ldflags "-X main.version=<tag>". Defaults to "dev" for local builds.
var version = "dev"

// revision is the full source commit, injected via
// -ldflags "-X main.revision=<sha>". Empty when the build had no git context.
var revision = ""

const banner = `
    _    ____ _____ _______  __
   / \  |  _ \_   _| ____\ \/ /
  / _ \ | |_) || | |  _|  \  /
 / ___ \|  _ < | | | |___ /  \
/_/   \_\_| \_\|_| |_____/_/\_\
`

// printBanner writes the startup banner + version/runtime info to stdout.
func printBanner(addr string) {
	fmt.Print(banner)
	fmt.Println("  AI 自主渗透测试系统")
	fmt.Printf("  版本 %s  ·  %s/%s  ·  %s  ·  监听 %s\n\n",
		version, runtime.GOOS, runtime.GOARCH, runtime.Version(), addr)
}

// main only maps run's result onto the process exit code. The exit code is part
// of the update protocol — the supervising start script reads it to decide
// whether to relaunch us (see selfupdate.ExitRestart) — so the body has to live
// in a function that can *return* rather than os.Exit past its own defers.
func main() {
	server.RunExecShimIfRequested(os.Args)
	if code, handled := toolguard.BackgroundHelper(os.Args[1:]); handled {
		os.Exit(code)
	}
	// Before any listener or child exists. On Linux this re-execs once so the
	// kernel environment block drops the startup secrets; the values are restored
	// into this process and scrubbed after New has copied them into memory.
	// macOS has no /proc environ, so SealProcessEnv logs and returns.
	server.SealProcessEnv()
	os.Exit(run())
}

type runtimeConfig struct {
	Addr                     string
	DataDir                  string
	Proxy                    string
	Mode                     string
	WorkerID                 string
	WorkerZone               string
	WorkerConcurrency        int
	ExecUID                  int
	ExecGID                  int
	ExecExplicit             bool
	DevNoIsolation           bool
	SharedBrowser            bool
	SharedBrowserLockTimeout time.Duration
	RotateSecrets            bool
	RotateOldSecretFile      string
	RotateNewSecretFile      string
	ExportEgressGuardScope   bool
	ExportEgressGuardTasks   string
}

func parseRuntimeConfig(fs *flag.FlagSet, args []string, getenv func(string) string) (runtimeConfig, error) {
	addr := fs.String("addr", ":8787", "HTTP listen address")
	dataDir := fs.String("data", filepath.Join(config.BaseDir(), "data"), "data directory (default: data/ next to the executable)")
	proxy := fs.String("proxy", "127.0.0.1:8788", "traffic recording proxy address (empty to disable)")
	mode := fs.String("mode", "all", "process role: all, api, or worker")
	requireOIDC := fs.Bool("require-enterprise-oidc", false, "require enterprise mode with a production OIDC provider")
	workerID := fs.String("worker-id", "", "worker identity (default: hostname plus a short suffix)")
	workerZone := fs.String("worker-zone", "default", "execution zone this worker claims")
	workerConcurrency := fs.Int("worker-concurrency", 4, "maximum jobs claimed at once")
	execUID := fs.Int("exec-uid", server.DefaultExecUID, "UID agent subprocesses drop to on Linux when running as root (-1 to disable)")
	execGID := fs.Int("exec-gid", server.DefaultExecGID, "GID agent subprocesses drop to on Linux when running as root")
	devNoIsolation := fs.Bool(server.DevNoIsolationFlag, false, "DEVELOPMENT ONLY: allow startup on Linux as root if the agent isolation self-test fails")
	sharedBrowser := fs.Bool("shared-browser", false, "opt-in shared Chromium for live view and operator takeover (env ARTEX_SHARED_BROWSER)")
	sharedBrowserLock := fs.Duration("shared-browser-lock-timeout", server.DefaultSharedBrowserLockTimeout, "idle operator lock timeout (env ARTEX_SHARED_BROWSER_LOCK_TIMEOUT)")
	rotateSecrets := fs.Bool("rotate-secrets", false, "re-encrypt database secrets from -rotate-old-secret-file to -rotate-new-secret-file, invalidate active JWT sessions, and exit")
	rotateOldSecretFile := fs.String("rotate-old-secret-file", "", "path to current secret.key (used with -rotate-secrets)")
	rotateNewSecretFile := fs.String("rotate-new-secret-file", "", "path to staged new secret.key (used with -rotate-secrets)")
	exportEgressGuardScope := fs.Bool("export-egress-guard-scope", false, "print the operator-approved task scope in the form egress-guard/export-scope.sh reads, and exit")
	exportEgressGuardTasks := fs.String("export-egress-guard-tasks", "", "comma-separated task ids for -export-egress-guard-scope (default: every task that is not finished)")
	if err := fs.Parse(args); err != nil {
		return runtimeConfig{}, err
	}
	execExplicit := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "exec-uid" || f.Name == "exec-gid" {
			execExplicit = true
		}
	})
	cfg := runtimeConfig{
		Addr:                     *addr,
		DataDir:                  *dataDir,
		Proxy:                    *proxy,
		Mode:                     *mode,
		WorkerID:                 *workerID,
		WorkerZone:               *workerZone,
		WorkerConcurrency:        *workerConcurrency,
		ExecUID:                  *execUID,
		ExecGID:                  *execGID,
		ExecExplicit:             execExplicit,
		DevNoIsolation:           *devNoIsolation,
		SharedBrowser:            *sharedBrowser,
		SharedBrowserLockTimeout: *sharedBrowserLock,
		RotateSecrets:            *rotateSecrets,
		RotateOldSecretFile:      *rotateOldSecretFile,
		RotateNewSecretFile:      *rotateNewSecretFile,
		ExportEgressGuardScope:   *exportEgressGuardScope,
		ExportEgressGuardTasks:   *exportEgressGuardTasks,
	}
	if v := strings.TrimSpace(getenv("ARTEX_SHARED_BROWSER")); v == "1" || strings.EqualFold(v, "true") {
		cfg.SharedBrowser = true
	}
	if v := strings.TrimSpace(getenv("ARTEX_SHARED_BROWSER_LOCK_TIMEOUT")); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			cfg.SharedBrowserLockTimeout = d
		}
	}
	if v := getenv("ARTEX_MODE"); v != "" {
		cfg.Mode = v
	}
	if v := getenv("ARTEX_WORKER_ID"); v != "" {
		cfg.WorkerID = v
	}
	if v := getenv("ARTEX_WORKER_ZONE"); v != "" {
		cfg.WorkerZone = v
	}
	if v := getenv("ARTEX_WORKER_CONCURRENCY"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return runtimeConfig{}, fmt.Errorf("ARTEX_WORKER_CONCURRENCY: %w", err)
		}
		cfg.WorkerConcurrency = n
	}
	switch cfg.Mode {
	case "all", "api", "worker":
	default:
		return runtimeConfig{}, fmt.Errorf("invalid --mode %q (want all, api, or worker)", cfg.Mode)
	}
	if *requireOIDC {
		issuer := strings.TrimSpace(getenv("ARTEX_OIDC_ISSUER"))
		clientID := strings.TrimSpace(getenv("ARTEX_OIDC_CLIENT_ID"))
		demo := strings.TrimSpace(getenv("ARTEX_DEMO_IDP"))
		if getenv("ARTEX_ENTERPRISE") != "1" || (demo != "" && demo != "0") ||
			server.ValidateBootstrapIdentity(issuer, clientID, "startup-oidc-check") != nil {
			return runtimeConfig{}, fmt.Errorf("--require-enterprise-oidc requires enterprise mode and a valid HTTPS production OIDC provider")
		}
		if cfg.Mode != "worker" && !validEnterprisePublicOrigin(getenv("ARTEX_PUBLIC_ORIGIN")) {
			return runtimeConfig{}, fmt.Errorf("--require-enterprise-oidc requires ARTEX_PUBLIC_ORIGIN to be an HTTPS origin (or loopback HTTP)")
		}
	}
	if cfg.WorkerConcurrency < 1 {
		return runtimeConfig{}, fmt.Errorf("worker concurrency must be >= 1")
	}
	if cfg.WorkerZone == "" {
		cfg.WorkerZone = "default"
	}
	if cfg.WorkerID == "" {
		id, err := newWorkerID()
		if err != nil {
			return runtimeConfig{}, err
		}
		cfg.WorkerID = id
	}
	return cfg, nil
}

func validEnterprisePublicOrigin(raw string) bool {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if trimmed == "" || strings.Contains(trimmed, "#") {
		return false
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.ForceQuery {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	if u.Scheme == "http" {
		switch u.Hostname() {
		case "localhost", "127.0.0.1", "::1":
			return true
		}
	}
	return false
}

func newWorkerID() (string, error) {
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "worker"
	}
	var buf [3]byte
	if _, err := io.ReadFull(rand.Reader, buf[:]); err != nil {
		return "", err
	}
	return host + "-" + hex.EncodeToString(buf[:]), nil
}

func run() int {
	if len(os.Args) > 1 && os.Args[1] == "bootstrap-admin" {
		return runBootstrapAdmin(os.Args[2:])
	}
	cfg, err := parseRuntimeConfig(flag.CommandLine, os.Args[1:], os.Getenv)
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 2
	}
	if cfg.RotateSecrets {
		return runRotateSecrets(cfg.RotateOldSecretFile, cfg.RotateNewSecretFile)
	}
	if cfg.ExportEgressGuardScope {
		return runExportEgressGuardScope(cfg.ExportEgressGuardTasks, os.Stdout)
	}

	// hand the build version and source revision to the server package so the
	// authenticated version endpoint can report them to the frontend top bar.
	server.BuildVersion = version
	server.BuildCommit = revision

	if cfg.Mode == "worker" {
		printBanner(cfg.WorkerID + "@" + cfg.WorkerZone)
	} else {
		printBanner(cfg.Addr)
	}

	// capture backend logs into the in-memory sink (still to stderr) so the /logs
	// page can show a live log stream. Do this first, to catch startup logs too.
	server.StartLogCapture()

	// Self-update bootstrap: swap in a staged binary, or count a post-swap boot
	// attempt and roll back if the new build keeps dying. Must run before we open
	// the stores or bind a port — this may end with "exit and let the start script
	// relaunch me", and there is no point paying for either first.
	action, upState := selfupdate.Bootstrap()
	server.SetBootUpdateState(upState)
	if action == selfupdate.Restart {
		return selfupdate.ExitRestart
	}

	// surface which config file the binary reads (absolute, so `go run`'s relative
	// "config.json" — resolved against the CWD — is unambiguous).
	cfgPath := config.Path()
	if abs, e := filepath.Abs(cfgPath); e == nil {
		cfgPath = abs
	}
	if _, e := os.Stat(cfgPath); e == nil {
		log.Printf("[config] 配置文件: %s", cfgPath)
	} else {
		log.Printf("[config] 配置文件: %s (不存在 — 将仅尝试环境变量 ARTEX_PG_DSN)", cfgPath)
	}

	// 页面「恢复备份」暂存的数据必须在任何组件打开数据目录与数据库之前装好。
	skillDir := config.SkillDir()
	if abs, err := filepath.Abs(skillDir); err == nil {
		skillDir = abs
	}
	restoreResult, err := server.ApplyPendingRestore(cfg.DataDir, skillDir)
	if err != nil {
		log.Printf("[backup] 恢复文件替换未完成，终止本次启动等待重试：%v", err)
		return 1
	}
	server.SetBootRestoreResult(restoreResult)

	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var shutdown context.CancelCauseFunc
	srvCtx := sigCtx
	if cfg.Mode == "worker" {
		srvCtx = context.Background()
	} else {
		srvCtx, shutdown = shutdownContext(sigCtx)
		defer shutdown(agent.AbortShutdown)
	}

	// Worker identity is already in cfg. NewManager reads ARTEX_PG_DSN,
	// ARTEX_TRAFFIC_STORE and ARTEX_S3_* into the stores before any scrub.
	trusted, err := server.ParseTrustedProxies(os.Getenv("ARTEX_TRUSTED_PROXIES"))
	if err != nil {
		log.Printf("[config] ARTEX_TRUSTED_PROXIES: %v", err)
		return 1
	}

	keyDir := config.KeyDir()
	priv, err := server.ResolveExecPrivilege(cfg.ExecUID, cfg.ExecGID, cfg.ExecExplicit)
	if err != nil {
		log.Printf("[exec] %v", err)
		return 1
	}
	if err := server.PrepareExecPrivilege(&priv, cfg.DataDir, keyDir, cfgPath); err != nil {
		log.Printf("[exec] %v", err)
		return 1
	}
	if err := server.LockDownPrivateDataDirs(cfg.DataDir); err != nil {
		log.Printf("[data] %v", err)
	}
	if err := server.InstallBashShim(priv); err != nil {
		log.Printf("[exec] %v", err)
		return 1
	}
	dsn, _, _ := config.PostgresDSN()
	selfTestErr := server.IsolationSelfTest(priv, server.IsolationTargets{
		DataDir:    cfg.DataDir,
		KeyDir:     keyDir,
		ConfigPath: cfgPath,
		SkillDir:   skillDir,
		DSN:        dsn,
	})
	isoStatus, err := server.EnforceIsolation(runtime.GOOS, priv, selfTestErr, cfg.DevNoIsolation || server.AllowUnisolatedFromEnv())
	if err != nil {
		log.Printf("[isolation] %v", err)
		return 1
	}

	mgr, err := server.NewManagerWithMode(cfg.DataDir, cfg.Proxy, cfg.Mode)
	if err != nil {
		log.Fatalf("open stores: %v", err)
	}
	defer mgr.Close()

	// Surviving this long means a freshly swapped-in build actually works, so drop
	// the upgrade marker and stop counting attempts. Until it fires, every boot
	// increments the count and a build that keeps dying gets rolled back.
	settle := time.AfterFunc(selfupdate.SettleDelay, selfupdate.Settle)
	defer settle.Stop()

	log.Printf("[config] skill 目录: %s", skillDir)
	log.Printf("[config] 工具资源限制: %s", toolguard.FromEnv().Summary())

	sandboxCfg, err := sandbox.PanelConfigFromEnv()
	if err != nil {
		log.Printf("[sandbox] invalid configuration: %v", err)
		return 1
	}
	var sandboxClient server.SandboxClient
	if sandboxCfg.Mode == sandbox.ModeRequired {
		sandboxClient = sandbox.NewClient(sandboxCfg.RunnerURL, sandboxCfg.RunnerToken)
		hctx, hcancel := context.WithTimeout(srvCtx, 5*time.Second)
		h, herr := sandboxClient.Health(hctx)
		hcancel()
		if herr != nil || !h.OK || !h.Docker {
			log.Printf("[sandbox] ARTEX_SANDBOX=required: runner is currently unavailable (runner_url=%s err=%v); tasks will be refused until artex-runner is healthy", sandboxCfg.RunnerURL, herr)
		} else {
			log.Printf("[sandbox] ARTEX_SANDBOX=required: connected to artex-runner (runner_url=%s workers=%d version=%s)", sandboxCfg.RunnerURL, h.Workers, h.Version)
		}
	} else {
		server.LogSandboxOffBanner()
	}

	// NewRuntime reads ARTEX_EVENT_BUS, the LLM credentials and the enterprise
	// OIDC/S3 settings, then scrubs secretEnv. ARTEX_WORKER_* stay in cfg and in
	// the environment, so --mode=worker keeps its identity and does not hand
	// the database or OIDC secrets to a child process.
	srv := server.NewRuntime(srvCtx, mgr, skillDir, cfg.DataDir, keyDir, server.Runtime{
		Mode:        cfg.Mode,
		WorkerID:    cfg.WorkerID,
		Zone:        cfg.WorkerZone,
		Concurrency: cfg.WorkerConcurrency,
	}, server.WithSecretScrub(), server.WithTrustedProxies(trusted), server.WithExecPrivilege(priv), server.WithIsolationStatus(isoStatus), server.WithSharedBrowser(cfg.SharedBrowser), server.WithSharedBrowserLockTimeout(cfg.SharedBrowserLockTimeout), server.WithSandbox(sandboxClient, sandboxCfg.Mode))
	defer srv.Close()
	if cfg.Mode == "worker" {
		log.Printf("ARTEX %s worker %s zone=%s concurrency=%d (data=%s)", version, cfg.WorkerID, cfg.WorkerZone, cfg.WorkerConcurrency, cfg.DataDir)
		if err := srv.RunWorker(sigCtx); err != nil {
			log.Printf("[worker] %v", err)
			return 1
		}
		log.Println("worker stopped")
		return 0
	}
	httpSrv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	if cfg.Mode == "all" {
		go func() {
			if err := srv.RunLocalBatches(srvCtx); err != nil && srvCtx.Err() == nil {
				log.Printf("[batch] %v", err)
			}
		}()
	}
	go func() {
		log.Printf("ARTEX %s backend listening on %s (data=%s, workers=%d, mode=%s)", version, cfg.Addr, cfg.DataDir, mgr.Workers(), cfg.Mode)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("serve: %v", err)
		}
	}()

	// Two ways out: a signal (normal stop → exit 0, the start script stops looping)
	// or a staged update / rollback (→ exit 75, the script relaunches us and the
	// bootstrap above installs the new build).
	code := 0
	select {
	case <-srvCtx.Done():
	case <-server.RestartRequested():
		code = selfupdate.ExitRestart
		shutdown(agent.AbortShutdown)
	}

	log.Println("shutting down...")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(shutdownCtx)
	_ = srv.Wait(shutdownCtx)
	return code
}

// shutdownContext deliberately does not derive from signalCtx. If it did, the
// parent's plain context.Canceled could win the race before AbortShutdown was
// attached to the child, losing the diagnostic cause in every running Agent.
func shutdownContext(signalCtx context.Context) (context.Context, context.CancelCauseFunc) {
	ctx, shutdown := context.WithCancelCause(context.Background())
	go func() {
		select {
		case <-signalCtx.Done():
			shutdown(agent.AbortShutdown)
		case <-ctx.Done():
		}
	}()
	return ctx, shutdown
}

func runRotateSecrets(oldPath, newPath string) int {
	if strings.TrimSpace(oldPath) == "" || strings.TrimSpace(newPath) == "" {
		log.Printf("[rotate-secrets] both -rotate-old-secret-file and -rotate-new-secret-file are required")
		return 2
	}
	oldRaw, err := os.ReadFile(oldPath)
	if err != nil {
		log.Printf("[rotate-secrets] read old secret key failed (%s): %v", oldPath, err)
		return 1
	}
	newRaw, err := os.ReadFile(newPath)
	if err != nil {
		log.Printf("[rotate-secrets] read new secret key failed (%s): %v", newPath, err)
		return 1
	}
	oldKey, err := db.ParseSecretKey(string(oldRaw))
	if err != nil {
		log.Printf("[rotate-secrets] invalid old secret key: %v", err)
		return 1
	}
	newKey, err := db.ParseSecretKey(string(newRaw))
	if err != nil {
		log.Printf("[rotate-secrets] invalid new secret key: %v", err)
		return 1
	}
	dsn, _, err := config.PostgresDSN()
	if err != nil {
		log.Printf("[rotate-secrets] database DSN unavailable: %v", err)
		return 1
	}
	pg, err := db.Open(dsn)
	if err != nil {
		log.Printf("[rotate-secrets] open database failed: %v", err)
		return 1
	}
	defer pg.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	rotated, pwdVer, err := pg.RotateSecretKey(ctx, oldKey, newKey, true)
	if err != nil {
		log.Printf("[rotate-secrets] database secret rotation failed: %v", err)
		return 1
	}
	log.Printf("[rotate-secrets] completed: rotated_values=%d auth_password_version=%d", rotated, pwdVer)
	return 0
}

func runExportEgressGuardScope(tasksCSV string, out io.Writer) int {
	var taskIDs []int64
	for _, part := range strings.Split(tasksCSV, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		id, err := strconv.ParseInt(part, 10, 64)
		if err != nil || id <= 0 {
			log.Printf("[egress-guard-export] invalid task id %q in -export-egress-guard-tasks", part)
			return 2
		}
		taskIDs = append(taskIDs, id)
	}
	if strings.TrimSpace(tasksCSV) != "" && len(taskIDs) == 0 {
		log.Printf("[egress-guard-export] -export-egress-guard-tasks names no task")
		return 2
	}
	dsn, _, err := config.PostgresDSN()
	if err != nil {
		log.Printf("[egress-guard-export] database DSN unavailable: %v", err)
		return 1
	}
	pg, err := db.Open(dsn)
	if err != nil {
		log.Printf("[egress-guard-export] open database failed: %v", err)
		return 1
	}
	defer pg.Close()

	scope, err := server.ExportEgressGuardScope(pg, taskIDs)
	if err != nil {
		log.Printf("[egress-guard-export] export failed, nothing written: %v", err)
		return 1
	}
	if err := scope.Render(out); err != nil {
		log.Printf("[egress-guard-export] write failed: %v", err)
		return 1
	}
	return 0
}
