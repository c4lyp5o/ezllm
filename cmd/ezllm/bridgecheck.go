package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/c4lyp5o/ezllm/internal/agybridge"
	"github.com/c4lyp5o/ezllm/internal/claudebridge"
	"github.com/c4lyp5o/ezllm/internal/codexbridge"
	"github.com/c4lyp5o/ezllm/internal/copilotbridge"
	"github.com/c4lyp5o/ezllm/internal/server"
)

// Bridge CLI qualification and the bridge-check gate (docs/design/SPEC-bridge-update.md
// §4.2–4.3). The host updater runs `ezllm bridge-check` against a staged CLI
// before it promotes it; boot runs the same checks, so the updater cannot pass
// a release boot would reject. The gate is stricter than boot: flag drift, the
// exec fallback or a lost code-mode host are reported and served by boot, but
// refuse a promotion.

// qualifiedFile is the updater's record of versions that passed the live proof.
// It sits in the bridge directory, next to the version folders and `current`.
const qualifiedFile = "qualified.json"

type qualifiedRecord struct {
	Versions map[string]json.RawMessage `json:"versions"`
}

// recordQualifies reports whether version is listed in the qualified.json
// nearest the binary: its own directory, then up to two parents — the bridge
// root for both `current/claude` and `current/bin/codex`. The walk is lexical,
// so a `current` symlink leads to the bridge root, not into the version folder.
func recordQualifies(bin, version string) (bool, error) {
	dir := filepath.Dir(bin)
	for i := 0; i < 3; i++ {
		path := filepath.Join(dir, qualifiedFile)
		b, err := os.ReadFile(path)
		if err == nil {
			var rec qualifiedRecord
			if err := json.Unmarshal(b, &rec); err != nil {
				return false, fmt.Errorf("%s: %w", path, err)
			}
			_, ok := rec.Versions[version]
			return ok, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return false, err
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return false, nil
}

// releaseState is the `cli_release` a bridge reports: qualified when the
// version is the one this build was measured on or the updater proved it.
func releaseState(bin, version, measured string) string {
	if measured != "" && version == measured {
		return "qualified"
	}
	ok, err := recordQualifies(bin, version)
	switch {
	case err != nil:
		return "unqualified (" + qualifiedFile + " unreadable: " + err.Error() + ")"
	case ok:
		return "qualified (live proof recorded by the updater)"
	}
	if measured == "" {
		return "unqualified (no live proof recorded for this release)"
	}
	return "unqualified (measured on " + measured + "; re-run the live proof)"
}

// bridgeUpdateFile is the updater's status file for a bridge binary on the
// updater layout (<root>/current/…): <root>/update-status.json. A legacy,
// version-pinned mount has no bridge root and nothing to watch: "".
func bridgeUpdateFile(bin string) string {
	for dir := filepath.Dir(bin); dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if filepath.Base(dir) == "current" {
			return filepath.Join(filepath.Dir(dir), "update-status.json")
		}
	}
	return ""
}

func envOrDefault(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

// bridgeVerdict is what `ezllm bridge-check --json` prints for the updater.
type bridgeVerdict struct {
	CacheSelection *codexbridge.CacheSelection `json:"cache_selection,omitempty"`
	Bridge         string                      `json:"bridge"`
	OK             bool                        `json:"ok"`
	Retryable      bool                        `json:"retryable"`
	Policy         map[string]string           `json:"policy,omitempty"`
	Version        string                      `json:"version,omitempty"`
	Release        string                      `json:"release,omitempty"`
	Live           bool                        `json:"live"`
	Problems       []string                    `json:"problems"`
	// Notes carry what the run did NOT prove, so a reader (or the updater) never
	// mistakes a static pass for a full one.
	Notes []string `json:"notes,omitempty"`
}

var errBridgeCheckFailed = errors.New("bridge-check: the CLI did not pass")

func runBridgeCheck(args []string, stdout io.Writer) error {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return errors.New("usage: ezllm bridge-check {claude|codex|agy|copilot} [--bin PATH] [--home PATH] [--live [--model ID] [--tool-model ID]] [--json]")
	}
	name := args[0]
	set := flag.NewFlagSet("bridge-check "+name, flag.ContinueOnError)
	bin := set.String("bin", "", "CLI binary (default: the bridge's EZLLM_*_BIN or its default)")
	home := set.String("home", "", "login directory (default: the bridge's login env or its default)")
	asJSON := set.Bool("json", false, "print the verdict as JSON")
	live := set.Bool("live", false, "after the static checks pass, drive the bridge through real turns (spends plan quota)")
	model := set.String("model", "", "model for the plain live turn (default: the bridge's smallest)")
	toolModel := set.String("tool-model", "", "model for the client-tool live turn (where enabled)")
	if err := set.Parse(args[1:]); err != nil {
		return err
	}
	if set.NArg() > 0 {
		return fmt.Errorf("bridge-check %s: unexpected argument %q: put flags before anything else", name, set.Arg(0))
	}

	ctx := context.Background()
	var v bridgeVerdict
	var liveRun func() []string
	var agyPre agybridge.Preflight
	switch name {
	case "claude":
		b, d := or(*bin, envOrDefault(envBridgeBin, defaultClaudeBin)), or(*home, claudeHome(os.Getenv))
		v = checkClaudeCLI(b, d)
		liveRun = func() []string {
			return liveClaude(ctx, b, d, or(*model, "claude-haiku-5-5"), or(*toolModel, "claude-haiku-5-5"))
		}
	case "codex":
		b, h := or(*bin, envOrDefault(envCodexBin, defaultCodexBin)), or(*home, envOrDefault(envCodexHome, "/codex-sub"))
		var pre codexbridge.Preflight
		v, pre = checkCodexCLI(ctx, b, h)
		liveRun = func() []string {
			return liveCodex(ctx, b, h, pre, or(*model, "gpt-5.6-luna"), or(*toolModel, "gpt-6.1-sol"))
		}
	case "agy":
		b, h := or(*bin, envOrDefault(envAgyBin, defaultAgyBin)), or(*home, envOrDefault(envAgyHome, "/agy-sub"))
		v, agyPre = checkAgyCLI(ctx, b, h)
		liveRun = func() []string {
			return liveAgy(ctx, b, h, or(*model, "gemini-3.8-flash-low"), or(*toolModel, or(*model, "gemini-3.8-flash-low")), agyPre)
		}
	case "copilot":
		b, h := or(*bin, envOrDefault(envCopilotBin, defaultCopilotBin)), or(*home, copilotHome(os.Getenv))
		v = checkCopilotCLI(ctx, b, h)
		liveRun = func() []string { return liveCopilot(ctx, b, h, *model, or(*toolModel, *model)) }
		if !*live {
			// Measured: an empty COPILOT_HOME passes session.create, so the
			// static tier cannot see a login that does not work.
			v.Notes = append(v.Notes, "the login is unproven without --live (an empty COPILOT_HOME still creates a session)")
		}
	default:
		return fmt.Errorf("bridge-check: unknown bridge %q (claude, codex, agy or copilot)", name)
	}
	switch name {
	case "codex":
		v.Policy = map[string]string{"sandbox": codexbridge.SandboxPolicy}
		v.Policy["approval_policy"] = codexbridge.ApprovalPolicy
		v.Policy["history"] = "native-if-supported-v1"
		if policy, err := codexbridge.ForkCachePolicy(os.Getenv); err == nil {
			v.Policy["cache"] = policy
		}
	case "agy":
		mode := "off"
		if agyPre.StructuredOutput {
			mode = "structured-output"
		}
		v.Policy = map[string]string{"caller_tools": mode}
		if cache, _ := agySessionCache(os.Getenv, agyPre.StructuredOutput, agyPre.ConversationResume); cache {
			v.Policy["session_cache"] = "conversation-resume"
		}
	case "copilot":
		mode := "off"
		warm, err := copilotWarmPool(os.Getenv)
		if err != nil {
			v.Problems = append(v.Problems, err.Error())
		}
		if warm {
			mode = "on"
		}
		v.Policy = map[string]string{"warm_pool": mode}
		cache, cacheErr := copilotSessionCache(os.Getenv, warm)
		if cacheErr != nil {
			v.Problems = append(v.Problems, cacheErr.Error())
		}
		if cache {
			v.Policy["session_cache"] = "completed-prefix"
		}
	}
	// Live turns spend quota and prove nothing a static refusal has not already
	// decided, so they run only on a CLI that passed every static check.
	if *live && len(v.Problems) == 0 {
		v.Live = true
		v.Problems = liveRun()
	}
	v.OK = len(v.Problems) == 0
	v.Retryable = !v.OK && retryableBridgeProblems(v.Problems)
	if v.Problems == nil {
		v.Problems = []string{}
	}
	if *asJSON {
		b, _ := json.Marshal(v)
		fmt.Fprintln(stdout, string(b))
	} else {
		fmt.Fprintf(stdout, "%s %s: %s\n", v.Bridge, v.Version, v.Release)
		for _, p := range v.Problems {
			fmt.Fprintln(stdout, "  problem:", p)
		}
		for _, n := range v.Notes {
			fmt.Fprintln(stdout, "  note:", n)
		}
	}
	if !v.OK {
		return errBridgeCheckFailed
	}
	return nil
}

func or(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func checkClaudeCLI(bin, dir string) bridgeVerdict {
	v := bridgeVerdict{Bridge: "claude"}
	resolved, err := exec.LookPath(bin)
	if err != nil {
		v.Problems = append(v.Problems, "binary does not resolve: "+err.Error())
		return v
	}
	raw, drift := claudeCLICheck(context.Background(), resolved)
	if raw == "unavailable" {
		v.Problems = append(v.Problems, drift)
		return v
	}
	v.Version = claudeVersion(raw)
	v.Release = releaseState(bin, v.Version, claudeQualifiedVersion)
	if drift != "" {
		v.Problems = append(v.Problems, "flags the CLI no longer accepts: "+drift)
	}
	if state, plan := claudeLoginCheck(context.Background(), resolved, dir); state != "logged-in" {
		v.Problems = append(v.Problems, "login "+state+": "+plan)
	}
	return v
}

func checkCodexCLI(ctx context.Context, bin, home string) (bridgeVerdict, codexbridge.Preflight) {
	v := bridgeVerdict{Bridge: "codex"}
	var pre codexbridge.Preflight
	if runtime.GOOS != "linux" {
		v.Problems = append(v.Problems, "the codex bridge is a Linux feature (this build is "+runtime.GOOS+")")
		return v, pre
	}
	resolved, err := exec.LookPath(bin)
	if err != nil {
		v.Problems = append(v.Problems, "binary does not resolve: "+err.Error())
		return v, pre
	}
	pre, err = codexbridge.RunPreflight(ctx, resolved, home)
	v.Version = pre.Version
	if pre.Version != "" {
		v.Release = releaseState(bin, pre.Version, codexbridge.QualifiedVersion)
	}
	if err != nil {
		v.Problems = append(v.Problems, err.Error())
		return v, pre
	}
	v.CacheSelection = &pre.Cache
	if note := codexCacheNote(pre.Cache); note != "" {
		v.Notes = append(v.Notes, note)
	}
	if pre.Channel == codexbridge.ChannelExec {
		v.Problems = append(v.Problems, "app-server lacks "+strings.Join(pre.MissingRPCs, ", ")+": the bridge would fall back to exec")
	}
	if host := codexbridge.CodeModeHost(resolved); !fileExists(host) {
		v.Problems = append(v.Problems, "code-mode host missing ("+host+"): client tools would be off")
	}
	return v, pre
}

// checkAgyCLI also returns the preflight: caller tools and the session cache
// default on only where the CLI supports them.
func checkAgyCLI(ctx context.Context, bin, home string) (bridgeVerdict, agybridge.Preflight) {
	v := bridgeVerdict{Bridge: "agy"}
	if runtime.GOOS != "linux" {
		v.Problems = append(v.Problems, "the agy bridge is a Linux feature (this build is "+runtime.GOOS+")")
		return v, agybridge.Preflight{}
	}
	resolved, err := exec.LookPath(bin)
	if err != nil {
		v.Problems = append(v.Problems, "binary does not resolve: "+err.Error())
		return v, agybridge.Preflight{}
	}
	pre, err := agybridge.RunPreflight(ctx, resolved, home)
	v.Version = pre.Version
	if pre.Version != "" {
		v.Release = releaseState(bin, pre.Version, "")
	}
	if err != nil {
		v.Problems = append(v.Problems, err.Error())
		return v, agybridge.Preflight{}
	}
	if len(pre.Models) == 0 {
		v.Problems = append(v.Problems, "the CLI listed no models")
	}
	if !pre.StructuredOutput {
		v.Problems = append(v.Problems, "CLI lacks --json-schema: client tools would be off")
	}
	if _, cacheErr := agySessionCache(os.Getenv, pre.StructuredOutput, pre.ConversationResume); cacheErr != nil {
		v.Problems = append(v.Problems, cacheErr.Error())
	}
	return v, pre
}

func checkCopilotCLI(ctx context.Context, bin, home string) bridgeVerdict {
	v := bridgeVerdict{Bridge: "copilot"}
	// The login lives in COPILOT_HOME and the GUI-less channel is the CLI's own
	// headless surface; RunPreflight proves both without spending a request.
	pre, err := copilotbridge.RunPreflight(ctx, bin, home)
	v.Version = pre.Version
	if pre.Version != "" {
		v.Release = releaseState(bin, pre.Version, copilotbridge.QualifiedVersion)
	}
	if err != nil {
		v.Problems = append(v.Problems, err.Error())
	}
	return v
}

// liveCopilot proves the two paths this bridge actually broke on: a plain turn,
// then a client-tool batch and the replay turn after it. Both go through the
// bridge's own Runner in-process — no HTTP, no gateway, no ledger.
func liveCopilot(ctx context.Context, bin, home, model, toolModel string) []string {
	warm, err := copilotWarmPool(os.Getenv)
	if err != nil {
		return []string{err.Error()}
	}
	cache, err := copilotSessionCache(os.Getenv, warm)
	if err != nil {
		return []string{err.Error()}
	}
	r := &copilotbridge.Runner{Bin: bin, Home: home, Timeout: liveTurnTimeout, WarmPool: warm, SessionCache: cache}
	defer r.Close()
	turns := 3
	if cache {
		turns = 4
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(turns)*liveTurnTimeout)
	defer cancel()
	var problems []string
	if cache {
		problems = appendIf(problems, judgeLive("session cache", copilotbridge.LiveSessionCache(ctx, r, model)))
	} else {
		problems = appendIf(problems, judgeLive("plain", copilotbridge.LivePlain(ctx, r, model)))
	}
	if retryableBridgeProblems(problems) {
		return problems
	}
	problems = appendIf(problems, judgeLive("client tools", copilotbridge.LiveTools(ctx, r, toolModel)))
	return problems
}

// judgeLive turns a live-check error into a problem line, keeping the CLI's own
// words (trimmed) and nothing else: a check must not print model output.
func judgeLive(turn string, err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	if len(msg) > 200 {
		msg = msg[:200] + "…"
	}
	return "live " + turn + ": " + msg
}

// Live turns (--live). Each drives the bridge's own Runner in-process — no
// HTTP, no gateway, no ledger — through the paths a CLI release most often
// breaks: a plain turn and, where the bridge serves them, a client-tool turn.
// The model's text is judged, never printed.

const liveTurnTimeout = 120 * time.Second

const livePrompt = "Reply with exactly: pong"

var liveWeatherSchema = `{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}`

// judgeTurn is the verdict for one live turn: empty when it passed. Usage is
// required of an answer only: a Codex segment that stops on a tool call
// reports 0 tokens by design — they land on the follow-up (codex design §2).
func judgeTurn(turn string, err error, text string, outputTokens int64, wantTool, gotTool string) string {
	switch {
	case err != nil:
		msg := err.Error()
		if len(msg) > 200 {
			msg = msg[:200] + "…"
		}
		return "live " + turn + ": " + msg
	case wantTool == "" && outputTokens <= 0:
		return "live " + turn + ": no output tokens reported"
	case wantTool != "" && gotTool != wantTool:
		return "live " + turn + ": no " + wantTool + " tool call came back (got " + or(gotTool, "none") + ")"
	case wantTool == "" && !strings.Contains(strings.ToLower(text), "pong"):
		return "live " + turn + ": the answer did not follow the prompt"
	}
	return ""
}

// judgeNativeHistory is the verdict for the native-history turn. The prompt asks
// for the earlier codename, not "pong", so judgeTurn's plain-turn text check
// does not apply: the answer must carry the fact, with usage.
func judgeNativeHistory(err error, text string, outputTokens int64, fact string) []string {
	if err != nil {
		return []string{judgeLive("native history", err)}
	}
	var problems []string
	if outputTokens <= 0 {
		problems = append(problems, "live native history: no output tokens reported")
	}
	if !strings.Contains(text, fact) {
		problems = append(problems, "live native history: prior user fact not recalled")
	}
	return problems
}

func appendIf(problems []string, p string) []string {
	if p != "" {
		problems = append(problems, p)
	}
	return problems
}

func liveClaude(ctx context.Context, bin, dir, model, toolModel string) []string {
	r := &claudebridge.Runner{Bin: bin, ConfigDir: dir, Timeout: liveTurnTimeout, MaxConcurrent: 1}
	turn := func(req claudebridge.Request) (claudebridge.Result, string, string, error) {
		alias, err := claudebridge.ModelAlias(req.Model)
		if err != nil {
			return claudebridge.Result{}, "", "", err
		}
		var text, tool strings.Builder
		res, err := r.Run(ctx, req, alias, func(f claudebridge.Frame) error {
			var ev struct {
				ContentBlock struct{ Type, Name string } `json:"content_block"`
				Delta        struct{ Text string }       `json:"delta"`
			}
			if json.Unmarshal(f.Event, &ev) == nil {
				text.WriteString(ev.Delta.Text)
				if ev.ContentBlock.Type == "tool_use" && tool.Len() == 0 {
					tool.WriteString(ev.ContentBlock.Name)
				}
			}
			return nil
		})
		if err == nil && res.NativeError != "" {
			err = errors.New(res.NativeError)
		}
		return res, text.String(), tool.String(), err
	}
	user := func(s string) []claudebridge.Message {
		b, _ := json.Marshal(s)
		return []claudebridge.Message{{Role: "user", Content: b}}
	}

	var problems []string
	res, text, _, err := turn(claudebridge.Request{Model: model, MaxTokens: 64, Stream: true, Messages: user(livePrompt)})
	problems = appendIf(problems, judgeTurn("plain turn", err, text, int64(res.Usage.OutputTokens), "", ""))
	if u := res.Usage; err == nil && u.InputTokens+u.CacheCreationInputTokens+u.CacheReadInputTokens > claudebridge.ParityInputLimit {
		problems = append(problems, fmt.Sprintf("live parity: the plain turn cost %d input tokens (limit %d); the CLI adds context the client did not send",
			u.InputTokens+u.CacheCreationInputTokens+u.CacheReadInputTokens, claudebridge.ParityInputLimit))
	}
	if retryableBridgeProblems(problems) {
		return problems
	}
	tools := `[{"name":"get_weather","description":"Get the current weather for a city","input_schema":` + liveWeatherSchema + `}]`
	res, _, tool, err := turn(claudebridge.Request{Model: toolModel, MaxTokens: 1024, Stream: true, Tools: json.RawMessage(tools),
		Messages: user("What's the weather in Paris right now? Use the tool.")})
	return appendIf(problems, judgeTurn("tool turn", err, "", int64(res.Usage.OutputTokens), "get_weather", tool))
}

func liveCodex(ctx context.Context, bin, home string, pre codexbridge.Preflight, model, toolModel string) (problems []string) {
	helper, err := os.Executable()
	if err != nil {
		return []string{"live: cannot locate this binary for the Landlock helper: " + err.Error()}
	}
	tools := decideCodexTools(helper, bin)
	r := &codexbridge.Runner{Bin: bin, CodexHome: home, Timeout: liveTurnTimeout, MaxConcurrent: 1,
		Version: server.Version, Channel: pre.Channel, Sandbox: tools.sandbox, ForkCache: pre.Cache.Enabled, NativeHistory: pre.NativeHistory,
		Catalog: codexbridge.NewParityCatalog(home, nil)}
	// Drain retained parents too: cleanup is part of cache qualification.
	defer func() {
		r.Shutdown()
		stats := r.CacheStats()
		if r.ForkCache && (stats.CleanupFailures > 0 || stats.Credits > 0) {
			problems = append(problems, "live cached fork: template cleanup failed")
		}
	}()
	plainReq := codexbridge.Request{Model: model, Instructions: codexbridge.DefaultInstructions, Input: []codexbridge.UserInput{{Type: "text", Text: livePrompt}}}
	res, err := r.Run(ctx, plainReq, nil)
	problems = appendIf(problems, judgeTurn("plain turn", err, res.Text, res.Usage.OutputTokens, "", ""))
	// Parity: a turn carries what the client sent and nothing more. The first
	// child refreshes the CLI's catalog cache, so a copy exists by now.
	switch {
	case r.Catalog.Path() == "":
		problems = append(problems, "live parity: no parity catalog from "+filepath.Join(home, "models_cache.json")+"; turns would carry the CLI's own context")
	case err == nil && res.Usage.InputTokens > codexbridge.ParityInputLimit:
		problems = append(problems, fmt.Sprintf("live parity: the plain turn cost %d input tokens (limit %d); the CLI adds context the client did not send", res.Usage.InputTokens, codexbridge.ParityInputLimit))
	}
	if r.ForkCache && len(problems) == 0 {
		res, err = r.Run(ctx, plainReq, nil)
		problems = appendIf(problems, judgeTurn("cached fork", err, res.Text, res.Usage.OutputTokens, "", ""))
		if r.CacheHits() != 1 {
			problems = append(problems, "live cached fork: template not reused")
		}
	}
	if r.NativeHistory && len(problems) == 0 {
		fact := fmt.Sprintf("history_fact_%d", time.Now().UnixNano())
		body, _ := json.Marshal(map[string]any{"model": model, "messages": []any{
			map[string]any{"role": "user", "content": "Remember the project codename: " + fact},
			map[string]any{"role": "assistant", "phase": "commentary", "content": "Checking the project context."},
			map[string]any{"role": "user", "content": "Reply with exactly the project codename from the earlier user message."},
		}})
		historyReq, parseErr := codexbridge.ParseRequest(body)
		if parseErr != nil {
			problems = append(problems, "live native history: cannot construct proof")
		} else {
			historyRes, historyErr := r.Run(ctx, historyReq, nil)
			problems = append(problems, judgeNativeHistory(historyErr, historyRes.Text, historyRes.Usage.OutputTokens, fact)...)
		}
	}
	if retryableBridgeProblems(problems) {
		return problems
	}
	// A host without Landlock serves no client tools in production either: the
	// tool turn would test a path this bridge does not offer here.
	if tools.off != "" {
		return problems
	}
	toolReq := codexbridge.Request{Model: toolModel, Instructions: codexbridge.DefaultInstructions + " Use the provided tools when they help.",
		Input: []codexbridge.UserInput{{Type: "text", Text: "What's the weather in Kuala Lumpur? Use get_weather, then repeat the exact value the caller returns."}},
		Tools: []codexbridge.ToolSpec{{Name: "get_weather", Description: "Get the current weather for a city", Parameters: json.RawMessage(liveWeatherSchema)}}}
	res, err = r.Run(ctx, toolReq, nil)
	var got string
	if len(res.ToolCalls) > 0 {
		got = res.ToolCalls[0].Name
	}
	problems = appendIf(problems, judgeTurn("tool turn", err, "", res.Usage.OutputTokens, "get_weather", got))
	if err != nil || len(res.ToolCalls) == 0 {
		return problems
	}
	value := fmt.Sprintf("bridge_weather_%d", time.Now().UnixNano())
	toolReq.ToolResults = map[string]string{}
	for _, call := range res.ToolCalls {
		toolReq.ToolResults[call.ID] = value
	}
	res, err = r.Run(ctx, toolReq, nil)
	if err != nil {
		return appendIf(problems, judgeLive("tool result replay", err))
	}
	if !strings.Contains(res.Text, value) || len(res.ToolCalls) != 0 || res.Usage.OutputTokens <= 0 {
		problems = append(problems, "live tool result replay: no final answer using the caller result with usage")
	}
	return problems
}

func liveAgy(ctx context.Context, bin, home, model, toolModel string, pre agybridge.Preflight) []string {
	cache, err := agySessionCache(os.Getenv, pre.StructuredOutput, pre.ConversationResume)
	if err != nil {
		return []string{err.Error()}
	}
	r := &agybridge.Runner{Bin: bin, Home: home, Timeout: liveTurnTimeout, MaxConcurrent: 1, SessionCache: cache}
	defer r.Close()
	res, err := r.Run(ctx, agybridge.Request{Model: model, Prompt: livePrompt}, func(string) error { return nil })
	problems := appendIf(nil, judgeTurn("plain turn", err, res.Text, int64(res.Usage.OutputTokens), "", ""))
	if len(problems) == 0 && pre.StructuredOutput {
		problems = appendIf(problems, judgeLive("caller tools", agybridge.LiveTools(ctx, r, toolModel)))
		if cache && len(problems) == 0 {
			problems = appendIf(problems, judgeLive("conversation cache", agybridge.LiveConversationCache(ctx, r, toolModel)))
		}
	}
	return problems
}

// Operational failures are retryable: quota, auth and transport do not establish
// that a CLI release is incompatible. Mixed failures remain compatibility refusals.
func retryableBridgeProblems(problems []string) bool {
	if len(problems) == 0 {
		return false
	}
	for _, problem := range problems {
		p := strings.ToLower(problem)
		found := false
		for _, marker := range []string{"status 429", "status 502", "status 503", "status 504", "http 429", "http 502", "http 503", "http 504", "upstream 503", "bad gateway", "gateway timeout", "overloaded", "rate limit", "rate_limit", "too many requests", "session limit", "usage limit", "quota", "temporarily unavailable", "service unavailable", "timeout", "timed out", "deadline exceeded", "connection reset", "connection refused", "unexpected eof", "unauthorized", "logged-out", "not logged in", "token expired", "login expired", "authentication", "no github oauth token"} {
			if strings.Contains(p, marker) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// codexCacheNote explains a default-mode cache that fell back; an explicit
// "on" that cannot cache is a boot failure, not a note.
func codexCacheNote(sel codexbridge.CacheSelection) string {
	if sel.Mode == "default" && !sel.Enabled {
		return "default cache disabled: " + sel.Reason
	}
	return ""
}
