package agybridge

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
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/c4lyp5o/ezllm/internal/bridgeutil"
)

// Usage is the result envelope's usage block. Measured shape (headless docs,
// 1.4.12): output_tokens includes thinking_tokens; input_tokens is cold input,
// separate from cache_read_tokens. Native total = cold input + output.
type Usage struct {
	InputTokens    int `json:"input_tokens"`
	OutputTokens   int `json:"output_tokens"`
	ThinkingTokens int `json:"thinking_tokens"`
	CacheRead      int `json:"cache_read_tokens"`
	TotalTokens    int `json:"total_tokens"`
}

// Result is what one turn produced.
type Result struct {
	Text             string
	StructuredOutput json.RawMessage
	Usage            Usage
	ConversationID   string
	ToolSteps        int // agent tool steps the turn attempted (logged, never surfaced)
	decoded          *decodedReply
}

// Executor runs one request. *Runner implements it; tests inject a fake.
type Executor interface {
	Run(ctx context.Context, req Request, delta func(string) error) (Result, error)
}

// Runner spawns the official Antigravity CLI once per request: `agy -p` in
// headless stream-json mode. Workspaces are fresh by default; opt-in conversation
// reuse retains only a matched private workspace and metadata. It is the only thing
// in this package that talks to the subscription — the login never leaves the
// CLI's own token file under Home.
type Runner struct {
	Bin           string
	Home          string // HOME for the child: holds .gemini/antigravity-cli/antigravity-oauth-token
	Timeout       time.Duration
	MaxConcurrent int
	MaxQueue      int // requests allowed to wait for a slot (bridgeutil.DefaultMaxQueue when 0)
	Logf          func(format string, args ...any)
	// SessionCache keeps bounded metadata and workspaces, never idle processes.
	SessionCache     bool
	CacheIdleTimeout time.Duration
	cacheMu          sync.Mutex
	usageMu          sync.Mutex // one /usage read at a time; see PlanUsage
	usageAt          time.Time
	usageLast        []PlanBucket
	cached           map[*cachedConversation]struct{}
	cacheClosed      bool
	cacheHits        uint64

	adm  *bridgeutil.Slots
	once sync.Once
}

func (r *Runner) logf(format string, args ...any) {
	if r.Logf != nil {
		r.Logf(format, args...)
	}
}

// slots is the shared admission gate (internal/bridgeutil): MaxConcurrent CLI
// turns plus a bounded wait queue of MaxQueue.
func (r *Runner) slots() *bridgeutil.Slots {
	r.once.Do(func() {
		n := r.MaxConcurrent
		if n <= 0 {
			n = 2
		}
		r.adm = bridgeutil.NewSlots(n, r.MaxQueue).Named("antigravity")
	})
	return r.adm
}

// argv is the headless invocation. --agent runs the turn as the bridge's own
// agent (writeAgent), which has no tools. No --dangerously-skip-permissions
// either, so a tool the agent lacks could not run unasked anyway.
// --disable-slash-commands keeps a prompt that starts with "/" from running a
// CLI command or skill.
//
// --print takes the prompt as its VALUE: a bare -p followed by a flag swallows
// that flag (measured, 1.4.7: exit 2, "-p took --output-format as its
// prompt"). The prompt arrives on stdin, so the value is explicitly empty.
func argv(req Request) []string {
	return []string{"--print=", "--output-format", "stream-json", "--input-format", "stream-json",
		"--disable-slash-commands", "--agent", bridgeAgent, "--model", req.Model}
}

// bridgeAgent is the custom agent every turn runs as.
const bridgeAgent = "ezllm-bridge"

// writeAgent puts the bridge's agent in the turn's workspace, where the CLI
// looks for it (.agents/agents). It replaces the CLI's coding agent and its
// prompt (measured, 1.5.26: 9,901 input tokens for "Say ok." became 2,528).
// Its tool list is empty, so the model gets no file, shell, web or subagent
// tools, and the CLI refuses a call to one as an unknown tool. The default agent
// read files outside the workspace and searched the web without asking.
// --json-schema returns its result through the CLI's finish tool, so a schema
// turn lists that one. The body is the client's system text, which the CLI
// sends as the model's system instructions inside <System Prompt> tags. With
// no system text the body is empty, and the CLI adds no such block.
func writeAgent(work string, schema bool, system string) error {
	tools := "[]"
	if schema {
		tools = "[finish]"
	}
	dir := filepath.Join(work, ".agents", "agents")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	def := "---\nname: " + bridgeAgent + "\ndescription: Plain model access through ezllm, with no tools.\n" +
		"tools: " + tools + "\nmainAgent: true\nsubagent: false\nmodel: inherit\ncommandExecutionPolicy: off\n---\n"
	if system != "" {
		def += agentBody(system) + "\n"
	}
	return os.WriteFile(filepath.Join(dir, bridgeAgent+".md"), []byte(def), 0o600)
}

// agentBody is system text as an agent body. The CLI turns a body line that
// starts with "# " (after trimming) into an XML section, even inside a code
// block, so a no-break space after the "#" keeps the line as written. The CLI
// also trims the body, and a "---" block at its start stays text (measured,
// 1.5.26).
func agentBody(system string) string {
	lines := strings.Split(system, "\n")
	for i, line := range lines {
		rest := strings.TrimLeftFunc(line, unicode.IsSpace)
		if strings.HasPrefix(rest, "# ") && strings.TrimSpace(rest) != "#" {
			at := len(line) - len(rest) + 1
			lines[i] = line[:at] + "\u00a0" + line[at+1:]
		}
	}
	return strings.Join(lines, "\n")
}

// frame is one stdout NDJSON line.
type frame struct {
	Event          string `json:"event"`
	ConversationID string `json:"conversation_id"`
	StepType       string `json:"step_type"`
	TextDelta      string `json:"text_delta"`
	State          string `json:"state"`
	ToolName       string `json:"tool_name"`
	StepUpdate     *struct {
		ConversationID string `json:"conversation_id"`
		StepType       string `json:"step_type"`
		TextDelta      string `json:"text_delta"`
		State          string `json:"state"`
		ToolName       string `json:"tool_name"`
	} `json:"step_update"`
	Init *struct {
		PermissionMode string `json:"permission_mode"`
		Agent          string `json:"agent"`
	} `json:"init"`
	Result *struct {
		ConversationID   string          `json:"conversation_id"`
		Status           string          `json:"status"`
		Response         string          `json:"response"`
		StructuredOutput json.RawMessage `json:"structured_output"`
		Error            string          `json:"error"`
		Usage            Usage           `json:"usage"`
	} `json:"result"`
}

// Run executes one turn: spawn, write the prompt, stream deltas to delta.
func (r *Runner) Run(ctx context.Context, req Request, delta func(string) error) (Result, error) {
	runCtx := ctx
	if r.Timeout > 0 {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(ctx, r.Timeout)
		defer cancel()
	}
	release, err := r.slots().Acquire(runCtx)
	if errors.Is(err, bridgeutil.ErrQueueFull) {
		return Result{}, &NativeError{Status: 429, Type: "rate_limit_error", Code: "queue_full",
			Message: "agy-bridge: " + err.Error()}
	}
	if err != nil {
		return Result{}, &NativeError{Status: 504, Type: "api_error", Code: "timeout",
			Message: "agy-bridge: timed out waiting for a free slot"}
	}
	defer release()

	if r.SessionCache && req.Adapter != nil {
		return r.runCached(runCtx, req, delta)
	}
	return r.run(runCtx, req, delta)
}

func (r *Runner) run(runCtx context.Context, req Request, delta func(string) error) (Result, error) {
	work := req.cacheWork
	if work == "" {
		var err error
		work, err = os.MkdirTemp("", "agy-bridge-")
		if err != nil {
			return Result{}, fmt.Errorf("agy-bridge: cannot create work dir: %w", err)
		}
		defer os.RemoveAll(work)
	}
	if err := writeAgent(work, req.Adapter != nil, req.System); err != nil {
		return Result{}, fmt.Errorf("agy-bridge: cannot write the bridge agent: %w", err)
	}

	args := argv(req)
	if req.cacheConversation != "" {
		args = append(args, "--conversation", req.cacheConversation)
	}
	if req.Adapter != nil {
		schemaPath := filepath.Join(work, "caller-tools-schema.json")
		if err := os.WriteFile(schemaPath, req.Adapter.Schema, 0o600); err != nil {
			return Result{}, fmt.Errorf("agy-bridge: cannot write tool output schema: %w", err)
		}
		args = append(args, "--json-schema", schemaPath)
		// Adapter envelopes must be validated in full before any client output.
		delta = nil
	}
	cmd := exec.Command(r.Bin, args...)
	cmd.Dir = work
	cmd.Env = childEnv(r.Home)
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
		return Result{}, &NativeError{Status: 503, Type: "api_error", Code: "agy_missing",
			Message: "agy-bridge: cannot start the Antigravity CLI: " + err.Error()}
	}
	waited := false
	defer func() {
		bridgeutil.KillGroup(cmd)
		if !waited {
			_ = cmd.Wait()
		}
	}()
	done := make(chan struct{})
	defer close(done)

	var stderrTail bridgeutil.TailBuffer
	stderrDone := make(chan struct{})
	// DrainLines, not a Scanner: a scanner stops at its first over-long
	// line, the pipe fills, and the CLI blocks on stderr holding the slot.
	go func() {
		defer close(stderrDone)
		bridgeutil.DrainLines(stderr, &stderrTail)
	}()

	// The prompt goes in on stdin, never argv: it stays out of ps and off
	// ARG_MAX. Closing stdin ends the session after this one turn.
	stopStdin := context.AfterFunc(runCtx, func() {
		_ = stdin.Close()
		// Also unblock a native process that emitted a result but has not exited.
		bridgeutil.KillGroup(cmd)
	})
	defer stopStdin()

	// Start the stdout reader BEFORE writing stdin: a CLI that emits more
	// than a pipe buffer of output before reading its input would deadlock
	// against a synchronous write (and vice versa). The write runs in its
	// own goroutine; its error surfaces via writeErr once the read loop
	// ends or the turn deadline fires.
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

	writeErr := make(chan error, 1)
	go func() {
		msg, _ := json.Marshal(map[string]any{"event": "user", "message": map[string]any{"content": req.Prompt}})
		_, err := stdin.Write(append(msg, '\n'))
		_ = stdin.Close()
		writeErr <- err
	}()

	var res Result
	var streamed strings.Builder
	var final *frame
	for final == nil {
		var line []byte
		var ok bool
		select {
		case line, ok = <-lines:
		case <-runCtx.Done():
			return res, deadlineErr(runCtx.Err())
		}
		if !ok {
			break
		}
		var f frame
		if err := json.Unmarshal(line, &f); err != nil {
			continue // not a protocol line; the CLI owns its stdout
		}
		switch f.Event {
		case "init":
			// The CLI's own statement of how it will treat tool calls. Anything
			// but review-only means a tool could run unasked on this host: the
			// turn is killed before the model is reached (fail closed).
			if f.Init != nil && !SafePermissionMode(f.Init.PermissionMode) {
				return res, &NativeError{Status: 500, Type: "api_error", Code: "lockdown",
					Message: "agy-bridge: the CLI reports permission_mode " + f.Init.PermissionMode + "; refusing the turn (docs/agy-bridge-runbook.md#lockdown)"}
			}
			// Any other agent would bring the CLI's own tools back.
			if f.Init != nil && f.Init.Agent != bridgeAgent {
				return res, &NativeError{Status: 500, Type: "api_error", Code: "lockdown",
					Message: fmt.Sprintf("agy-bridge: the CLI reports agent %q, not %s; refusing the turn (docs/agy-bridge-runbook.md#lockdown)", f.Init.Agent, bridgeAgent)}
			}
		case "step_update":
			// Current releases nest step payloads; retain flat-frame support for
			// previously qualified releases and fixtures.
			if step := f.StepUpdate; step != nil {
				f.ConversationID, f.StepType, f.TextDelta, f.State, f.ToolName = step.ConversationID, step.StepType, step.TextDelta, step.State, step.ToolName
			}
			if f.ConversationID != "" {
				res.ConversationID = f.ConversationID
			}
			switch f.StepType {
			case "agent_response":
				if f.TextDelta == "" {
					continue
				}
				if delta != nil {
					streamed.WriteString(f.TextDelta)
				}
				if delta != nil {
					if err := delta(f.TextDelta); err != nil {
						return res, err
					}
				}
			case "tool":
				if req.Adapter != nil {
					// finish is the CLI's structured-output submission, not a
					// filesystem or command operation. Its result still passes
					// envelope validation; every other native tool fails closed.
					if f.ToolName == "finish" {
						continue
					}
					return res, &NativeError{Status: 502, Type: "api_error", Code: "invalid_tool_output", Message: "agy-bridge: tool adapter turn attempted a native agent tool"}
				}
				if f.State == "DONE" {
					res.ToolSteps++
				}
			}
		case "result":
			if f.Result != nil {
				final = &f
			}
		}
	}
	// The prompt writer must not be left blocked on a dead CLI; any write
	// error means the prompt never landed, which the result handling below
	// would otherwise misread as a clean turn.
	select {
	case werr := <-writeErr:
		if werr != nil && final == nil {
			if runCtx.Err() != nil {
				return res, deadlineErr(runCtx.Err())
			}
			return res, &NativeError{Status: 502, Type: "api_error", Code: "native_closed",
				Message: "agy-bridge: the CLI stopped reading input: " + werr.Error() + r.stderrNote(&stderrTail)}
		}
	default:
	}

	// Drain stderr before Wait closes it, so a failure carries the CLI's
	// words; bounded, since a grandchild may still hold the pipe open.
	select {
	case <-stderrDone:
	case <-time.After(2 * time.Second):
	}
	if final != nil {
		// The turn is complete: give the CLI a short grace to exit on its
		// own, then reap it. Without the kill, a CLI that prints its result
		// and hangs holds the bridge slot until the full turn deadline.
		reaped := make(chan struct{})
		go func() {
			_ = cmd.Wait()
			close(reaped)
		}()
		select {
		case <-reaped:
		case <-time.After(2 * time.Second):
			bridgeutil.KillGroup(cmd)
			<-reaped
		}
		waited = true
	}
	if final == nil {
		// The reader has ended, so its verdict is in. After a line over its
		// limit the CLI still writes to a pipe nobody reads: end it now, not
		// at the deadline.
		rerr := <-readErr
		if rerr != nil {
			bridgeutil.KillGroup(cmd)
		}
		_ = cmd.Wait()
		waited = true
		if rerr != nil {
			return res, &NativeError{Status: 502, Type: "api_error", Code: "native_error",
				Message: "agy-bridge: the CLI's output is unreadable: " + rerr.Error()}
		}
		// The deadline kills the CLI, so its output can end before the loop
		// above sees the deadline itself.
		if runCtx.Err() != nil {
			return res, deadlineErr(runCtx.Err())
		}
		code := cmd.ProcessState.ExitCode()
		return res, &NativeError{Status: 502, Type: "api_error", Code: "native_error",
			Message: fmt.Sprintf("agy-bridge: the CLI exited %d without a result%s", code, r.stderrNote(&stderrTail))}
	}
	out := final.Result
	res.Usage = out.Usage
	if out.ConversationID != "" {
		res.ConversationID = out.ConversationID
	}
	if res.ToolSteps > 0 {
		r.logf("agy-bridge: turn attempted %d agent tool step(s)", res.ToolSteps)
	}
	if out.Status != "SUCCESS" {
		m := out.Error
		if m == "" {
			m = stderrTail.Tail()
		}
		return res, mapError(out.Status, m)
	}
	res.Text = out.Response
	res.StructuredOutput = out.StructuredOutput
	// A turn that streamed nothing (or less than its answer) still delivers
	// the whole response: the envelope is authoritative.
	if delta != nil && res.Text != "" {
		rest := ""
		switch {
		case streamed.Len() == 0:
			rest = res.Text
		case len(res.Text) > streamed.Len() && strings.HasPrefix(res.Text, streamed.String()):
			rest = res.Text[streamed.Len():]
		}
		if rest != "" {
			if err := delta(rest); err != nil {
				return res, err
			}
		}
	}
	return res, nil
}

func (r *Runner) stderrNote(t *bridgeutil.TailBuffer) string {
	if s := t.Tail(); s != "" {
		return " — " + urlPattern.ReplaceAllString(s, "[link withheld]")
	}
	return ""
}

func deadlineErr(err error) error {
	if err == context.DeadlineExceeded {
		return &NativeError{Status: 504, Type: "api_error", Code: "timeout", Message: "agy-bridge: the turn timed out"}
	}
	if err == context.Canceled {
		return &NativeError{Status: 499, Type: "api_error", Code: "client_closed", Message: "agy-bridge: client went away"}
	}
	if err == io.EOF {
		return &NativeError{Status: 502, Type: "api_error", Code: "native_closed", Message: "agy-bridge: the CLI closed its output"}
	}
	return err
}

// AdmissionStats is the slot and queue picture each bridge's /status serves
// under "runtime" (bridgeutil.Slots.Stats).
func (r *Runner) AdmissionStats() map[string]any { return r.slots().Stats() }
