package claudebridge

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/c4lyp5o/ezllm/internal/bridgeutil"
)

// NativeError is a failure the CLI reported, already mapped to an HTTP status so
// the server does not have to re-derive it.
type NativeError struct {
	Status  int
	Type    string
	Code    string
	Message string
}

func (e *NativeError) Error() string { return e.Message }

// Runner spawns the official Claude Code CLI once per request. It is the only
// thing in this package allowed to talk to the subscription — the credential never
// leaves the CLI's own login store (docs/design/claude-subscription-design.md, decision 1).
type Runner struct {
	Bin           string
	ConfigDir     string
	Timeout       time.Duration
	MaxConcurrent int
	MaxQueue      int // requests allowed to wait for a slot (bridgeutil.DefaultMaxQueue when 0)
	Logf          func(format string, args ...any)

	adm  *bridgeutil.Slots
	once sync.Once
}

// Result is what one native run produced.
type Result struct {
	Usage       Usage
	Model       string
	MsgID       string
	StopReason  string
	CostUSD     float64
	RateLimit   map[string]any
	NativeError string
	ErrorCode   string
}

// slots is the shared admission gate (internal/bridgeutil): MaxConcurrent CLI
// turns plus a bounded wait queue of MaxQueue.
func (r *Runner) slots() *bridgeutil.Slots {
	r.once.Do(func() {
		n := r.MaxConcurrent
		if n <= 0 {
			n = 2
		}
		r.adm = bridgeutil.NewSlots(n, r.MaxQueue).Named("claude")
	})
	return r.adm
}

// Run executes one request: spawn, replay, generate once, translate frames to sink.
func (r *Runner) Run(ctx context.Context, req Request, alias string, sink func(Frame) error) (Result, error) {
	// The timeout bounds the whole request, the wait for a slot included: a
	// caller with no deadline of its own must not queue forever behind
	// stuck slots.
	runCtx := ctx
	if r.Timeout > 0 {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(ctx, r.Timeout)
		defer cancel()
	}
	release, err := r.slots().Acquire(runCtx)
	if errors.Is(err, bridgeutil.ErrQueueFull) {
		return Result{}, &NativeError{Status: 429, Type: "rate_limit_error", Code: "queue_full",
			Message: "claude-bridge: " + err.Error()}
	}
	if err != nil {
		return Result{}, &NativeError{Status: 504, Type: "api_error", Code: "timeout",
			Message: "claude-bridge: timed out waiting for a free slot"}
	}
	defer release()

	system, err := SystemText(req.System)
	if err != nil {
		return Result{}, err
	}
	extraBody, err := BuildExtraBody(req)
	if err != nil {
		return Result{}, err
	}
	frames, err := BuildFrames(req)
	if err != nil {
		return Result{}, err
	}

	tmp, err := os.MkdirTemp("", "claude-bridge-")
	if err != nil {
		return Result{}, fmt.Errorf("claude-bridge: cannot create work dir: %w", err)
	}
	defer os.RemoveAll(tmp)
	if err := linkKeychains(runtime.GOOS, os.Getenv("HOME"), tmp); err != nil {
		return Result{}, fmt.Errorf("claude-bridge: cannot link the keychain folder: %w", err)
	}

	settings := map[string]any{"env": map[string]any{"CLAUDE_CODE_EXTRA_BODY": extraBody}}
	if err := writeJSON(filepath.Join(tmp, "settings.json"), settings); err != nil {
		return Result{}, err
	}
	if err := os.WriteFile(filepath.Join(tmp, "system.md"), []byte(system), 0o600); err != nil {
		return Result{}, fmt.Errorf("claude-bridge: cannot write system prompt: %w", err)
	}
	if err := writeJSON(filepath.Join(tmp, "mcp.json"), map[string]any{"mcpServers": map[string]any{}}); err != nil {
		return Result{}, err
	}

	argv := []string{
		"-p", "--model", alias,
		"--input-format", "stream-json", "--output-format", "stream-json",
		"--verbose", "--include-partial-messages",
		"--tools", "",
		"--settings", filepath.Join(tmp, "settings.json"),
		"--setting-sources", "",
		"--system-prompt-file", filepath.Join(tmp, "system.md"),
		"--strict-mcp-config", "--mcp-config", filepath.Join(tmp, "mcp.json"),
		"--disable-slash-commands", "--max-turns", "1",
		"--permission-mode", "dontAsk", "--no-session-persistence",
		"--session-id", ConversationSessionID(system, req),
	}
	cmd := exec.Command(r.Bin, argv...)
	cmd.Dir = tmp
	cmd.Env = r.childEnv(tmp, req.MaxTokens, req.Effort())
	bridgeutil.SetProcessGroup(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return Result{}, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return Result{}, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return Result{}, err
	}
	if err := cmd.Start(); err != nil {
		return Result{}, &NativeError{Status: 503, Type: "api_error", Code: "claude_missing",
			Message: "claude-bridge: cannot start the Claude Code CLI: " + err.Error()}
	}
	// Every exit path kills the group AND reaps the child: an early return
	// (timeout, client gone, bad frame) that only killed it left a zombie
	// per failed request. waited avoids a second Wait after the clean path.
	waited := false
	defer func() {
		bridgeutil.KillGroup(cmd)
		if !waited {
			_ = cmd.Wait()
		}
	}()
	// done releases the stdout reader on an early return; without it the
	// reader blocks forever on an unbuffered send nobody receives (one leaked
	// goroutine plus its 8 MiB scanner buffer per failed request). Deferred
	// after the kill/reap above, so it runs first.
	done := make(chan struct{})
	defer close(done)

	var stderrTail bridgeutil.TailBuffer
	// DrainLines, not a Scanner: a scanner stops at its first over-long
	// line, the pipe fills, and the CLI blocks on stderr holding the slot.
	go bridgeutil.DrainLines(stderr, &stderrTail)

	// Cancellation closes our end of stdin: a replay write blocked on a CLI
	// that stopped reading returns at once (the deferred kill and reap then
	// run), instead of holding the slot past the deadline. The kill ends a CLI
	// that closed its output but never exits.
	stopStdin := context.AfterFunc(runCtx, func() {
		_ = stdin.Close()
		bridgeutil.KillGroup(cmd)
	})
	defer stopStdin()

	lines := make(chan []byte)
	readErr := make(chan error, 1)
	go func() {
		defer close(lines)
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 0, 256*1024), 8*1024*1024)
		for sc.Scan() {
			select {
			case lines <- append([]byte(nil), sc.Bytes()...):
			case <-done:
				return
			}
		}
		readErr <- sc.Err()
	}()

	next := func() ([]byte, error) {
		for {
			select {
			case line, ok := <-lines:
				if !ok {
					return nil, io.EOF
				}
				return line, nil
			case <-runCtx.Done():
				return nil, runCtx.Err()
			}
		}
	}

	// Replay: non-final user frames are history. Each waits for native's
	// zero-turn acknowledgement before the next frame is written, so the CLI
	// never generates (and never charges the plan) for a replayed frame.
	for i, frame := range frames {
		payload, _ := json.Marshal(frame)
		if _, err := stdin.Write(append(payload, '\n')); err != nil {
			if runCtx.Err() != nil {
				return Result{}, r.deadlineErr(runCtx.Err(), &stderrTail, i)
			}
			return Result{}, &NativeError{Status: 502, Type: "api_error", Code: "native_closed",
				Message: "claude-bridge: native stopped reading input: " + err.Error()}
		}
		if ack, ok := frame["shouldQuery"].(bool); ok && !ack {
			for {
				line, err := next()
				if err != nil {
					return Result{}, r.deadlineErr(err, &stderrTail, i)
				}
				f, err := ParseFrame(line)
				if err != nil {
					return Result{}, err
				}
				if f.Type == "result" {
					if f.NumTurns != 0 || f.IsError {
						return Result{}, &NativeError{Status: 502, Type: "api_error", Code: "replay_unsupported",
							Message: "claude-bridge: native history replay not supported (expected a zero-turn acknowledgement)"}
					}
					break
				}
			}
		}
	}
	_ = stdin.Close()

	res := Result{}
	sawResult := false
	for {
		line, err := next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return res, r.deadlineErr(err, &stderrTail, len(frames))
		}
		f, err := ParseFrame(line)
		if err != nil {
			return res, err
		}
		switch f.Type {
		case "assistant":
			if f.Error != "" {
				res.NativeError, res.ErrorCode = firstText(f.Message), f.Error
			}
		case "result":
			sawResult = true
			res.Usage = parseUsage(f.Usage)
			res.CostUSD = f.TotalCostUSD
			res.StopReason = f.StopReason
			if f.IsError && res.NativeError == "" {
				res.NativeError = f.Result
			}
			if res.NativeError == "" && f.Result != "" && strings.HasPrefix(f.Result, "API Error") {
				res.NativeError = f.Result
			}
		case "rate_limit_event":
			_ = json.Unmarshal(f.RateLimitInfo, &res.RateLimit)
		case "stream_event":
			var ev map[string]any
			if err := json.Unmarshal(f.Event, &ev); err == nil {
				if ev["type"] == "message_start" {
					if m, ok := ev["message"].(map[string]any); ok {
						res.MsgID, _ = m["id"].(string)
						res.Model, _ = m["model"].(string)
					}
				}
			}
		}
		if sink != nil {
			if err := sink(f); err != nil {
				return res, err
			}
		}
	}
	// After a line over the reader's limit the CLI still writes to a pipe
	// nobody reads, and Wait would never return.
	rerr := <-readErr
	if rerr != nil {
		bridgeutil.KillGroup(cmd)
	}
	waitErr := cmd.Wait()
	waited = true
	if !sawResult && rerr == nil && runCtx.Err() != nil {
		return res, r.deadlineErr(runCtx.Err(), &stderrTail, len(frames))
	}
	if !sawResult && res.NativeError == "" {
		// The CLI always ends a turn with a result frame. Without one it
		// crashed or its output was unreadable: answering 200 with an empty
		// message would hide that.
		why := "exited without a result"
		if rerr != nil {
			why = "output unreadable: " + rerr.Error()
		} else if waitErr != nil {
			why = "exited without a result: " + waitErr.Error()
		}
		msg := "claude-bridge: the Claude Code CLI " + why
		if tail := stderrTail.Tail(); tail != "" {
			msg += " — " + tail
		}
		return res, &NativeError{Status: 502, Type: "api_error", Code: "native_error", Message: msg}
	}
	if res.NativeError != "" {
		status, errType := MapNativeError(res.ErrorCode, res.NativeError)
		return res, &NativeError{Status: status, Type: errType, Code: res.ErrorCode,
			Message: strings.TrimSpace(res.NativeError)}
	}
	return res, nil
}

// AdmissionStats is the slot and queue picture each bridge's /status serves
// under "runtime" (bridgeutil.Slots.Stats).
func (r *Runner) AdmissionStats() map[string]any { return r.slots().Stats() }
