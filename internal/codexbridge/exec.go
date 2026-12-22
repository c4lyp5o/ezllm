package codexbridge

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/c4lyp5o/ezllm/internal/bridgeutil"
)

// The exec channel is the fallback (operator decision §4.1): `codex exec
// --json` is the stable headless surface, but it emits each agent message
// whole (no deltas, §2.2), so a stream degrades to one content chunk. It is
// used when the app-server lacks a method this bridge needs (boot) or a child
// dies before its first byte (per request). Same lockdown, same isolation.

// ChannelAppServer and ChannelExec name the two ways to drive the CLI.
const (
	ChannelAppServer = "app-server"
	ChannelExec      = "exec"
)

// errUnavailableOnExec answers catalog and plan-window reads in exec mode:
// only the app-server serves them, and a 404 keeps the provider card on
// "measured" instead of an error.
func errUnavailableOnExec(what string) error {
	return &NativeError{Status: 404, Type: "not_found_error", Code: "unavailable_on_exec",
		Message: "codex-bridge: " + what + " needs the app-server channel; this bridge runs on the exec fallback"}
}

func (r *Runner) runExec(ctx context.Context, req Request, sink func(Delta) error) (Result, error) {
	tmp, err := os.MkdirTemp("", "codex-bridge-")
	if err != nil {
		return Result{}, fmt.Errorf("codex-bridge: cannot create work dir: %w", err)
	}
	defer os.RemoveAll(tmp)
	cwd, home, tmpdir := filepath.Join(tmp, "cwd"), filepath.Join(tmp, "home"), filepath.Join(tmp, "tmp")
	for _, d := range []string{cwd, home, tmpdir} {
		if err := os.Mkdir(d, 0o700); err != nil {
			return Result{}, fmt.Errorf("codex-bridge: cannot create work dir: %w", err)
		}
	}

	args := []string{"exec", "--json", "--ephemeral", "--skip-git-repo-check", "--ignore-user-config",
		"--ignore-rules", "--sandbox", SandboxPolicy, "-C", cwd}
	// The exec channel takes the ParityCatalog too. Its instructions keep
	// DefaultInstructions in place of none: unlike baseInstructions on the
	// app-server, an empty instructions setting was never measured here.
	args = append(args, LockdownArgs(false, r.Catalog.Path())...)
	args = append(args, "-m", req.Model, "-c", "instructions="+strconv.Quote(req.instructions(false)))
	if req.Effort != "" {
		args = append(args, "-c", "model_reasoning_effort="+strconv.Quote(req.Effort))
	}
	if req.Summary != "" {
		args = append(args, "-c", "model_reasoning_summary="+strconv.Quote(req.Summary))
	}
	if req.Verbosity != "" {
		args = append(args, "-c", "model_verbosity="+strconv.Quote(req.Verbosity))
	}
	if req.ServiceTier != "" {
		args = append(args, "-c", "service_tier="+strconv.Quote(req.ServiceTier))
	}
	if present(req.OutputSchema) {
		schema := filepath.Join(tmp, "output-schema.json")
		if err := os.WriteFile(schema, req.OutputSchema, 0o600); err != nil {
			return Result{}, err
		}
		args = append(args, "--output-schema", schema)
	}
	var prompt []string
	for i, in := range req.Input {
		switch in.Type {
		case "text":
			prompt = append(prompt, in.Text)
		case "image":
			path, err := writeDataURL(tmp, i, in.URL)
			if err != nil {
				return Result{}, err
			}
			args = append(args, "-i", path)
		}
	}
	args = append(args, "-")

	// The fallback child is confined like every other one.
	bin, env := r.Bin, childEnv(home, r.CodexHome)
	if r.Sandbox != nil {
		bin, args = r.Sandbox.wrap(bin, args, tmp, r.CodexHome)
		env = append(env, "TMPDIR="+tmpdir)
	}
	cmd := exec.Command(bin, args...)
	cmd.Dir = cwd
	cmd.Env = env
	cmd.Stdin = strings.NewReader(strings.Join(prompt, "\n\n"))
	bridgeutil.SetProcessGroup(cmd)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return Result{}, err
	}
	tb := &bridgeutil.TailBuffer{}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return Result{}, err
	}
	if err := cmd.Start(); err != nil {
		return Result{}, &NativeError{Status: 503, Type: "api_error", Code: "binary_missing",
			Message: "codex-bridge: cannot start the Codex CLI: " + err.Error()}
	}
	// DrainLines, not a Scanner: a scanner stops at its first over-long
	// line, the pipe fills, and the CLI blocks on stderr holding the slot.
	go func() {
		bridgeutil.DrainLines(stderr, tb)
	}()
	stop := context.AfterFunc(ctx, func() { bridgeutil.KillGroup(cmd) })
	defer stop()
	defer func() { bridgeutil.KillGroup(cmd); _ = cmd.Wait() }()

	var (
		res     Result
		fail    *NativeError
		done    bool
		written bool
	)
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 1<<20), 64<<20)
	for sc.Scan() {
		var ev struct {
			Type string `json:"type"`
			Item struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"item"`
			Usage struct {
				InputTokens     int64 `json:"input_tokens"`
				CachedTokens    int64 `json:"cached_input_tokens"`
				OutputTokens    int64 `json:"output_tokens"`
				ReasoningTokens int64 `json:"reasoning_output_tokens"`
			} `json:"usage"`
			Message string `json:"message"`
			Error   struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(sc.Bytes(), &ev) != nil {
			continue
		}
		switch ev.Type {
		case "item.completed":
			if ev.Item.Type == "reasoning" && ev.Item.Text != "" {
				if res.Reasoning != "" {
					ev.Item.Text = "\n\n" + ev.Item.Text
				}
				res.Reasoning += ev.Item.Text
				if sink != nil {
					if err := sink(Delta{Reasoning: ev.Item.Text}); err != nil {
						return Result{}, err
					}
				}
				continue
			}
			if ev.Item.Type != "agent_message" || ev.Item.Text == "" {
				continue // "error" items are CLI warnings, not the answer
			}
			text := ev.Item.Text
			if written {
				text = "\n\n" + text
			}
			written = true
			res.Text += text
			if sink != nil {
				if err := sink(Delta{Content: text}); err != nil {
					return Result{}, err
				}
			}
		case "turn.completed":
			res.Usage = Usage{InputTokens: ev.Usage.InputTokens, CachedTokens: ev.Usage.CachedTokens,
				OutputTokens: ev.Usage.OutputTokens, ReasoningTokens: ev.Usage.ReasoningTokens}
			done = true
		case "turn.failed":
			fail = mapExecError(ev.Error.Message)
			done = true
		}
	}
	if ctx.Err() != nil {
		return Result{}, &NativeError{Status: 504, Type: "api_error", Code: "timeout",
			Message: "codex-bridge: the Codex CLI did not finish in time (exec)"}
	}
	if fail != nil {
		return Result{}, fail
	}
	if !done {
		msg := "codex-bridge: exec output ended before the turn completed"
		if tail := tb.Tail(); tail != "" {
			msg += " | stderr: " + tail
		}
		return Result{}, &NativeError{Status: 502, Type: "api_error", Code: "native_closed", Message: msg}
	}
	return res, nil
}

// mapExecError reads exec's turn.failed message, which carries the upstream
// error as a JSON string ({"status":400,"error":{"message":…}}, measured).
func mapExecError(raw string) *NativeError {
	var inner struct {
		Status int `json:"status"`
		Error  struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	msg := raw
	if json.Unmarshal([]byte(raw), &inner) == nil && inner.Error.Message != "" {
		msg = inner.Error.Message
	}
	msg = "codex-bridge: " + msg
	switch inner.Status {
	case 429:
		return &NativeError{Status: 429, Type: "rate_limit_error", Code: "rate_limit", Message: msg}
	case 401, 403:
		return &NativeError{Status: 401, Type: "authentication_error", Code: "unauthorized", Message: msg}
	case 400:
		return &NativeError{Status: 400, Type: "invalid_request_error", Code: "invalid_request", Message: msg}
	}
	if strings.Contains(strings.ToLower(msg), "usage limit") {
		return &NativeError{Status: 429, Type: "rate_limit_error", Code: "rate_limit", Message: msg}
	}
	return &NativeError{Status: 502, Type: "api_error", Code: "native_error", Message: msg}
}

// writeDataURL stores a data: URL image as a file for `exec -i`; exec takes
// files only, so remote image URLs need the app-server channel.
func writeDataURL(dir string, i int, url string) (string, error) {
	meta, data, ok := strings.Cut(strings.TrimPrefix(url, "data:"), ",")
	if !strings.HasPrefix(url, "data:") || !ok || !strings.HasSuffix(meta, ";base64") {
		return "", &NativeError{Status: 400, Type: "invalid_request_error", Code: "invalid_request",
			Message: "codex-bridge: on the exec fallback images must be base64 data: URLs"}
	}
	b, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return "", &NativeError{Status: 400, Type: "invalid_request_error", Code: "invalid_request",
			Message: "codex-bridge: image data: URL is not valid base64"}
	}
	ext := ".png"
	switch {
	case strings.Contains(meta, "jpeg"), strings.Contains(meta, "jpg"):
		ext = ".jpg"
	case strings.Contains(meta, "webp"):
		ext = ".webp"
	case strings.Contains(meta, "gif"):
		ext = ".gif"
	}
	path := filepath.Join(dir, fmt.Sprintf("image-%d%s", i, ext))
	return path, os.WriteFile(path, b, 0o600)
}
