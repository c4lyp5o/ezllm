package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/c4lyp5o/ezllm/internal/codexbridge"
	"github.com/c4lyp5o/ezllm/internal/server"
)

// ChatGPT subscription surface: codexbridge's OpenAI Chat Completions surface on
// a LOOPBACK-ONLY listener, dialled by an ordinary `openai-compatible` account,
// while the official Codex CLI — bind-mounted from the host — stays the only
// thing that talks to the subscription. Decisions:
// docs/design/codex-subscription-design.md; operation: docs/codex-bridge-runbook.md.
const (
	envCodexBridge      = "EZLLM_CODEX_BRIDGE"            // "on" enables the surface
	envCodexBin         = "EZLLM_CODEX_BIN"               // official CLI binary (updater layout: /opt/codex-bridge/current/bin/codex)
	envCodexHome        = "EZLLM_CODEX_HOME"              // isolated ChatGPT login (CODEX_HOME)
	envCodexAddr        = "EZLLM_CODEX_BRIDGE_ADDR"       // default 127.0.0.1:8791
	envCodexToken       = "EZLLM_CODEX_BRIDGE_TOKEN_FILE" // shared secret for the account key
	envCodexConcurrency = "EZLLM_CODEX_BRIDGE_CONCURRENCY"
)

// codexTools decides client tools for this host (decision §4.7): with Landlock
// every child is confined and tools are on; without it they are off (the
// writable sandbox needs the kernel boundary), and a missing code-mode host
// turns them off regardless.
type codexTools struct {
	sandbox  *codexbridge.Sandbox
	landlock string // /status: available (ABI n) | unavailable: reason
	status   string // /status: enabled | disabled (…)
	off      string // non-empty: why tool requests are refused
}

func decideCodexTools(helper, bin string) codexTools {
	var t codexTools
	abi, err := codexbridge.ProbeLandlock(helper)
	if err == nil {
		t.sandbox = &codexbridge.Sandbox{Helper: helper}
		t.landlock = "available (ABI " + strconv.Itoa(abi) + ")"
	} else {
		t.landlock = "unavailable: " + err.Error()
	}
	host := codexbridge.CodeModeHost(bin)
	switch {
	case !fileExists(host):
		t.status = "disabled (code-mode host missing)"
		t.off = "the code-mode host the CLI needs for tools is missing (" + host + ")"
	case err == nil:
		t.status = "enabled"
	default:
		t.status = "disabled (no Landlock)"
		t.off = "Landlock is unavailable (" + err.Error() + ")"
	}
	return t
}

func fileExists(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && !fi.IsDir()
}

// startCodexBridge brings up the loopback surface when enabled. A missing
// binary or login, a lockdown flag the CLI refuses, or a protocol method it
// dropped is a boot failure, never a silent degrade.
func startCodexBridge(ctx context.Context, log *slog.Logger, report bridgeReport, dataDir string) (func(), error) {
	if on, err := bridgeEnabled(envCodexBridge, os.Getenv); err != nil || !on {
		return func() {}, err
	}
	if runtime.GOOS != "linux" {
		return nil, fmt.Errorf("codex bridge: %s=on is a Linux feature (this build is %s); run ezllm in a Linux container — docs/codex-bridge-runbook.md", envCodexBridge, runtime.GOOS)
	}
	bin := envOrDefault(envCodexBin, defaultCodexBin)
	resolved, err := exec.LookPath(bin)
	if err != nil {
		return nil, missingCLI("codex", envCodexBin, bin, "Codex", envCodexBridge, err)
	}
	home := envOrDefault(envCodexHome, "/codex-sub")
	addr := strings.TrimSpace(os.Getenv(envCodexAddr))
	if addr == "" {
		addr = "127.0.0.1:8791"
	}
	if err := assertCodexLoopback(addr); err != nil {
		return nil, err
	}
	concurrency, err := bridgeConcurrency(os.Getenv, envCodexConcurrency, "codex")
	if err != nil {
		return nil, err
	}
	queue, err := bridgeQueue(os.Getenv, "codex")
	if err != nil {
		return nil, err
	}

	pre, err := codexbridge.RunPreflight(ctx, resolved, home)
	if err != nil {
		return nil, err
	}
	cache := pre.Cache.Enabled
	token, err := bridgeTokenFromFile(strings.TrimSpace(os.Getenv(envCodexToken)), dataDir, "codex")
	if err != nil {
		return nil, err
	}
	helper, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("codex bridge: cannot locate this binary for the Landlock helper: %w", err)
	}
	tools := decideCodexTools(helper, resolved)
	qualified := releaseState(bin, pre.Version, codexbridge.QualifiedVersion)

	catalog := codexbridge.NewParityCatalog(home, printfLogger(log))
	runner := &codexbridge.Runner{
		Catalog:       catalog,
		ForkCache:     cache,
		NativeHistory: pre.NativeHistory,
		Bin:           resolved,
		CodexHome:     home,
		Timeout:       300 * time.Second,
		MaxConcurrent: concurrency,
		MaxQueue:      queue,
		Version:       server.Version,
		Logf:          printfLogger(log),
		Channel:       pre.Channel,
		Sandbox:       tools.sandbox,
	}
	srv := &codexbridge.Server{
		Runner:        runner,
		RequireCaller: true,
		ToolsOff:      tools.off,
		Token:         token,
		Version:       server.Version,
		Info: map[string]any{
			"status":          "ok",
			"version":         server.Version,
			"cli_bin":         resolved,
			"cli_version":     pre.Version,
			"cli_release":     qualified,
			"codex_home":      home,
			"login":           pre.Login,
			"lockdown":        "verified at boot",
			"channel":         channelInfo(pre),
			"concurrency":     concurrency,
			"queue":           queue,
			"landlock":        tools.landlock,
			"client_tools":    tools.status,
			"cache_selection": pre.Cache,
			"native_history":  pre.NativeHistory,
			"parity_catalog":  catalog.Path() != "",
			"approval_policy": codexbridge.ApprovalPolicy,
			"sandbox":         codexbridge.SandboxPolicy,
		},
		Logf: printfLogger(log),
	}

	if report != nil {
		report("chatgpt-sub", addr, token, bridgeUpdateFile(bin), srv.Info, runner.AdmissionStats)
	}
	if pre.Channel == codexbridge.ChannelExec {
		log.Warn("codex bridge on the exec fallback: no streaming deltas, no catalog, no plan windows",
			"missing", strings.Join(pre.MissingRPCs, ","))
	}
	log.Info("codex bridge listening", "addr", addr, "cli", pre.Version, "release", qualified, "login", pre.Login,
		"channel", pre.Channel, "landlock", tools.landlock, "client_tools", tools.status, "parity_catalog", catalog.Path() != "")
	httpSrv, err := serveBridge(log, "codex", addr, srv.Handler())
	if err != nil {
		runner.Shutdown()
		return nil, err
	}
	// main calls stop after the gateway drain (its handlers proxy here):
	// drain this surface, then reap the parked tool turns that outlive any
	// HTTP request by design.
	return func() {
		shutdownBridgeHTTP(httpSrv)
		runner.Shutdown()
	}, nil
}

func channelInfo(p codexbridge.Preflight) string {
	if p.Channel == codexbridge.ChannelExec {
		return "exec fallback (app-server lacks " + strings.Join(p.MissingRPCs, ", ") + "): answers arrive as one chunk; /v1/models and /v1/usage answer 404"
	}
	return "app-server"
}

// assertCodexLoopback keeps this surface invisible from outside the container:
// it fronts the subscription login and has one consumer (this process).
func assertCodexLoopback(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("codex bridge: bad %s %q: %w", envCodexAddr, addr, err)
	}
	switch host {
	case "127.0.0.1", "::1", "localhost":
		return nil
	}
	return fmt.Errorf("codex bridge: %s=%q must be loopback (127.0.0.1): this surface holds the subscription login", envCodexAddr, addr)
}
