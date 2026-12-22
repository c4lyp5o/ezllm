package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/c4lyp5o/ezllm/internal/bridgeutil"
	"github.com/c4lyp5o/ezllm/internal/claudebridge"
	"github.com/c4lyp5o/ezllm/internal/server"
)

// Claude subscription surface. One process, one container: this serves
// claudebridge's Anthropic Messages surface on a LOOPBACK-ONLY listener so an
// ordinary `anthropic-compatible` account can dial it, while the official Claude
// Code CLI — bind-mounted from the host — stays the only thing that talks to the
// subscription. No second service, no second image, no inter-service token.
// Decisions: docs/design/claude-subscription-design.md.
const (
	envBridge            = "EZLLM_CLAUDE_BRIDGE"             // "on" enables the surface
	envBridgeBin         = "EZLLM_CLAUDE_BIN"                // official CLI binary (mounted)
	envBridgeDir         = "EZLLM_CLAUDE_HOME"               // subscription login directory (the CLI's CLAUDE_CONFIG_DIR)
	envBridgeAddr        = "EZLLM_CLAUDE_BRIDGE_ADDR"        // default 127.0.0.1:8790
	envBridgeToken       = "EZLLM_CLAUDE_BRIDGE_TOKEN_FILE"  // shared secret for the account key
	envClaudeConcurrency = "EZLLM_CLAUDE_BRIDGE_CONCURRENCY" // concurrent CLI processes (default 1)
)

// claudeQualifiedVersion is the CLI release the bridge's measurements and live
// proof were taken on. Any other version boots and serves, reported unqualified
// until the updater's live proof records it (bridgecheck.go releaseState).
const claudeQualifiedVersion = "2.1.306"

// claudeVersion is the release number from `claude --version`
// ("2.1.306 (Claude Code)").
func claudeVersion(raw string) string {
	if f := strings.Fields(raw); len(f) > 0 {
		return f[0]
	}
	return raw
}

// flags this bridge depends on. Asserted at boot (claudeCLICheck): a CLI release
// may drop one, and silent drift here breaks every request.
var claudeRequiredFlags = []string{
	"--input-format", "--output-format", "--include-partial-messages",
	"--setting-sources", "--system-prompt-file", "--strict-mcp-config",
	"--permission-mode", "--no-session-persistence", "--session-id", "--max-turns",
}

// bridgeReport tells the dashboard a bridge is running (server.EnableBridge):
// its address, the secret its account key carries, its boot status, and a
// live admission snapshot (in flight, queued, refused) read on each
// /admin/bridges call. Nil in tests that only exercise the boot checks.
type bridgeReport func(id, addr, token, updateFile string, info map[string]any, runtime func() map[string]any)

// startClaudeBridge brings up the loopback surface when enabled. A CLI that is
// missing or cannot run, or a process without USER/LOGNAME, is a boot failure,
// not a silent no-op: this process would otherwise look healthy while every
// subscription request fails. A missing login is not: the operator may sign in
// after starting, and the start line says login=logged-out.
func startClaudeBridge(ctx context.Context, log *slog.Logger, report bridgeReport, dataDir string) (func(), error) {
	if on, err := bridgeEnabled(envBridge, os.Getenv); err != nil || !on {
		return func() {}, err
	}
	bin := envOrDefault(envBridgeBin, defaultClaudeBin)
	resolved, err := exec.LookPath(bin)
	if err != nil {
		return nil, missingCLI("claude", envBridgeBin, bin, "Claude Code", envBridge, err)
	}
	dir := claudeHome(os.Getenv)
	addr := strings.TrimSpace(os.Getenv(envBridgeAddr))
	if addr == "" {
		addr = "127.0.0.1:8790"
	}
	if err := assertLoopback(addr); err != nil {
		return nil, err
	}

	cliVersion, drift := claudeCLICheck(ctx, resolved)
	if cliVersion == "unavailable" {
		return nil, fmt.Errorf("claude bridge: %s does not run (%s): copy the CLI for this computer again (docs/bridges/claude.md)", resolved, drift)
	}
	release := releaseState(bin, claudeVersion(cliVersion), claudeQualifiedVersion)
	login, plan := claudeLoginCheck(ctx, resolved, dir)
	if login == "misconfigured" {
		return nil, fmt.Errorf("claude bridge: %s", plan)
	}
	token, err := bridgeTokenFromFile(strings.TrimSpace(os.Getenv(envBridgeToken)), dataDir, "claude")
	if err != nil {
		return nil, err
	}
	concurrency, err := bridgeConcurrency(os.Getenv, envClaudeConcurrency, "claude")
	if err != nil {
		return nil, err
	}
	queue, err := bridgeQueue(os.Getenv, "claude")
	if err != nil {
		return nil, err
	}

	runner := &claudebridge.Runner{
		Bin:           resolved,
		ConfigDir:     dir,
		Timeout:       300 * time.Second,
		MaxConcurrent: concurrency,
		MaxQueue:      queue,
		Logf:          printfLogger(log),
	}
	srv := &claudebridge.Server{
		Runner:  runner,
		Token:   token,
		Version: server.Version,
		Info: map[string]any{
			"status":            "ok",
			"version":           server.Version,
			"cli_bin":           resolved,
			"cli_version":       cliVersion,
			"cli_release":       release,
			"claude_config_dir": dir,
			"login":             login,
			"subscription":      plan,
			"tools":             "client tools pass through; never executed by the bridge (M2)",
		},
		Logf:   printfLogger(log),
		Limits: &claudebridge.Limits{},
	}

	if report != nil {
		report("claude-sub", addr, token, bridgeUpdateFile(bin), srv.Info, runner.AdmissionStats)
	}
	log.Info("claude bridge listening", "addr", addr, "cli", cliVersion, "release", release, "login", login, "plan", plan, "flags_drift", drift)
	httpSrv, err := serveBridge(log, "claude", addr, srv.Handler())
	if err != nil {
		return nil, err
	}
	return func() { shutdownBridgeHTTP(httpSrv) }, nil
}

// assertLoopback keeps this surface invisible from outside the container: it
// holds the subscription login and is meant for one consumer (this process).
func assertLoopback(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("claude bridge: bad %s %q: %w", envBridgeAddr, addr, err)
	}
	switch host {
	case "127.0.0.1", "::1", "localhost":
		return nil
	}
	return fmt.Errorf("claude bridge: %s=%q must be loopback (127.0.0.1): this surface holds the subscription login", envBridgeAddr, addr)
}

// claudeCLICheck proves the binary runs and still accepts every flag the design
// depends on. `--help` cannot answer that — it omits --max-turns and
// --system-prompt-file while the parser accepts them (measured on 2.1.299 and
// 2.1.306) — so each flag goes to the parser itself: `-p FLAG` with no prompt
// and stdin at EOF fails before any network call, with "unknown option" only
// when the flag is gone. Flag drift is reported, not fatal, at boot: the surface
// can still serve, and the per-request behaviour is exercised by the live proof.
func claudeCLICheck(ctx context.Context, bin string) (version, drift string) {
	vctx, vcancel := context.WithTimeout(ctx, claudeCheckTimeout)
	vcmd := bridgeutil.CheckCommand(vctx, bin, "--version")
	vcmd.Env = claudeCheckEnv()
	out, err := vcmd.CombinedOutput()
	vcancel()
	if err != nil {
		return "unavailable", "cannot run --version"
	}
	version = strings.TrimSpace(string(out))
	var missing []string
	for _, f := range claudeRequiredFlags {
		if ctx.Err() != nil {
			return version, "start cancelled"
		}
		fctx, cancel := context.WithTimeout(ctx, claudeCheckTimeout)
		fcmd := bridgeutil.CheckCommand(fctx, bin, "-p", f)
		fcmd.Env = claudeCheckEnv()
		out, err := fcmd.CombinedOutput()
		timedOut := fctx.Err() != nil
		cancel()
		if err == nil || timedOut || strings.Contains(string(out), "unknown option '"+f+"'") {
			missing = append(missing, f)
		}
	}
	if len(missing) > 0 {
		drift = strings.Join(missing, ",")
	}
	return version, drift
}

// claudeLoginCheck reports the subscription login state. The CLI answers
// "logged out" instantly (no upstream call) when its process identity is wrong,
// so USER and LOGNAME must exist — checked here so a container misconfig fails
// the boot instead of every request.
func claudeLoginCheck(ctx context.Context, bin, dir string) (state, plan string) {
	return claudeLoginCheckOn(ctx, runtime.GOOS, bin, dir)
}

// claudeCheckTimeout bounds each CLI run during the start checks, and the
// start's own context cancels them: a stuck CLI cannot hold the start forever.
const claudeCheckTimeout = 20 * time.Second

// claudeCheckEnv is the environment of every start check: the same allowlist as
// bridge turns (claudebridge.EnvAllowed). The full process environment would
// hand the CLI EZLLM_MASTER_KEY and every provider credential for no reason.
// HOME is inherited, not overridden: the login check reads the operator's real
// login, unlike per-turn children. It must pass: without it the CLI falls back
// to the passwd entry, which a container's numeric user lacks, and crashes
// (uv_os_homedir ENOENT) before it reads the login.
func claudeCheckEnv() []string {
	env := make([]string, 0, 16)
	for _, kv := range os.Environ() {
		if key, _, ok := strings.Cut(kv, "="); ok && (key == "HOME" || claudebridge.EnvAllowed(key)) {
			env = append(env, kv)
		}
	}
	return env
}

// claudeLoginCheckOn: on macOS the CLI keeps its login in the Keychain, so there
// is no file to look for and the CLI's own answer decides. It exits non-zero
// when it is logged out.
func claudeLoginCheckOn(ctx context.Context, goos, bin, dir string) (state, plan string) {
	if os.Getenv("USER") == "" || os.Getenv("LOGNAME") == "" {
		return "misconfigured", "USER and LOGNAME must be set (the CLI's login check reads process identity)"
	}
	mac := goos == "darwin"
	if _, err := os.Stat(filepath.Join(dir, ".credentials.json")); err != nil && !mac {
		return "logged-out", "no subscription login in " + dir
	}
	actx, cancel := context.WithTimeout(ctx, claudeCheckTimeout)
	defer cancel()
	cmd := bridgeutil.CheckCommand(actx, bin, "auth", "status")
	cmd.Env = append(claudeCheckEnv(), "CLAUDE_CONFIG_DIR="+dir)
	out, err := cmd.CombinedOutput()
	if err != nil && !(mac && strings.Contains(strings.ToLower(string(out)), `"loggedin": false`)) {
		return "unverified", "claude auth status failed"
	}
	state, plan = "unknown", "unknown"
	for _, line := range strings.Split(string(out), "\n") {
		l := strings.ToLower(strings.TrimSpace(line))
		switch {
		case strings.Contains(l, "logged"):
			switch {
			case strings.Contains(l, "not logged") || strings.Contains(l, "false"):
				state = "logged-out"
			case strings.Contains(l, "true") || strings.Contains(l, "as ") ||
				strings.Contains(l, "oauth") || strings.Contains(l, "claude.ai"):
				state = "logged-in"
			}
		case strings.Contains(l, "subscription"):
			plan = strings.TrimSpace(line)
		}
	}
	return state, plan
}

// claudeHome is the bridge's login directory, EZLLM_CLAUDE_HOME like every
// other bridge's *_HOME (handed to the CLI as CLAUDE_CONFIG_DIR).
func claudeHome(get func(string) string) string {
	if v := strings.TrimSpace(get(envBridgeDir)); v != "" {
		return v
	}
	return "/claude-sub"
}
