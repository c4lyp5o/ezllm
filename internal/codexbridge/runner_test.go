package codexbridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func simpleRequest() Request {
	return Request{Model: "gpt-6.1-sol", Instructions: DefaultInstructions,
		Input: []UserInput{{Type: "text", Text: "Reply with exactly: pong"}}}
}

// templateSeed is the text of the fork-cache template's developer seed, "" if
// none was injected.
func templateSeed(t *testing.T, home string) string {
	t.Helper()
	raw, _ := os.ReadFile(filepath.Join(home, "cache_rpc.jsonl"))
	for _, line := range strings.Split(string(raw), "\n") {
		var rpc struct {
			Method string `json:"method"`
			Params struct {
				Items []struct {
					Role    string `json:"role"`
					Content []struct {
						Text string `json:"text"`
					} `json:"content"`
				} `json:"items"`
			} `json:"params"`
		}
		if json.Unmarshal([]byte(line), &rpc) == nil && rpc.Method == "thread/inject_items" && len(rpc.Params.Items) == 1 &&
			rpc.Params.Items[0].Role == "developer" && len(rpc.Params.Items[0].Content) == 1 {
			return rpc.Params.Items[0].Content[0].Text
		}
	}
	return ""
}

// Verify the caller guidance reaches the native thread on both cache paths;
// plain chat must retain the caller's original instructions. A fork-cache
// thread carries them as its template's developer seed and nowhere else.
func TestCallerTaskPersistenceReachesNativeThread(t *testing.T) {
	for _, cache := range []bool{false, true} {
		for _, tools := range []bool{false, true} {
			t.Run(fmt.Sprintf("cache=%t/tools=%t", cache, tools), func(t *testing.T) {
				r, home := fakeRunner(t, "ok")
				r.ForkCache = cache
				body := `{"model":"gpt-6.1-sol","messages":[{"role":"system","content":"You are Hermes."},{"role":"user","content":"Build the app and verify it."}]`
				if tools {
					body += `,"tools":[{"type":"function","function":{"name":"terminal","parameters":{"type":"object"}}}]`
				}
				req, err := ParseRequest([]byte(body + `}`))
				if err != nil {
					t.Fatal(err)
				}
				if _, err := r.Run(context.Background(), req, nil); err != nil {
					t.Fatal(err)
				}
				b, err := os.ReadFile(filepath.Join(home, "thread_start.json"))
				if err != nil {
					t.Fatal(err)
				}
				var native struct {
					Instructions string `json:"baseInstructions"`
				}
				if err := json.Unmarshal(b, &native); err != nil {
					t.Fatal(err)
				}
				if cache {
					if native.Instructions != "" {
						t.Fatalf("template baseInstructions = %q, want none: the seed carries them", native.Instructions)
					}
					native.Instructions = templateSeed(t, home)
				}
				if !tools {
					if native.Instructions != "You are Hermes." {
						t.Fatal("plain chat instructions changed")
					}
					return
				}
				for _, want := range []string{
					"continue through the authorized implementation and appropriate verification",
					"Successful environment checks, repository inspection, plans and progress reports are intermediate steps",
					"Stop when the requested work is complete, the user pauses it, or a concrete blocker requires user input",
					"respect any caller-side approval requirements",
				} {
					if !strings.Contains(native.Instructions, want) {
						t.Errorf("native instructions lack %q", want)
					}
				}
			})
		}
	}
}

func TestRunStreamsDeltasAndReturnsTheTurnUsage(t *testing.T) {
	r, home := fakeRunner(t, "ok")
	var deltas []string
	res, err := r.Run(context.Background(), simpleRequest(), func(d Delta) error {
		deltas = append(deltas, d.Content)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "pong" || strings.Join(deltas, "|") != "po|ng" {
		t.Fatalf("text=%q deltas=%v", res.Text, deltas)
	}
	if res.Usage != (Usage{InputTokens: 5093, CachedTokens: 4992, OutputTokens: 5, ReasoningTokens: 2}) {
		t.Fatalf("usage = %+v (want tokenUsage.total)", res.Usage)
	}

	var ts map[string]any
	b, _ := os.ReadFile(filepath.Join(home, "thread_start.json"))
	_ = json.Unmarshal(b, &ts)
	if ts["sandbox"] != "workspace-write" || ts["approvalPolicy"] != "never" || ts["ephemeral"] != true ||
		ts["baseInstructions"] != DefaultInstructions || ts["model"] != "gpt-6.1-sol" {
		t.Fatalf("thread/start params = %v", ts)
	}
}

// Every lockdown flag reaches the child: the no-execution proof (§2.5) holds
// only for exactly this argv.
func TestChildArgvCarriesTheLockdown(t *testing.T) {
	r, home := fakeRunner(t, "ok")
	if _, err := r.Run(context.Background(), simpleRequest(), nil); err != nil {
		t.Fatal(err)
	}
	args, _, _, cwd := readStarted(t, home)
	if len(args) < 2 || args[0] != "app-server" || args[1] != "--stdio" {
		t.Fatalf("argv = %v, want app-server --stdio first", args)
	}
	for _, f := range append(slices.Clone(LockdownFeatures), "code_mode_host", "shell_tool", "in_app_updates") {
		i := slices.Index(args, f)
		if i < 1 || args[i-1] != "--disable" {
			t.Errorf("feature %q is not disabled in argv %v", f, args)
		}
	}
	if !slices.Contains(args, "tools.web_search=false") {
		t.Errorf("web search is not disabled: %v", args)
	}
	if !strings.Contains(cwd, "codex-bridge-") {
		t.Errorf("child cwd = %q, want a private temp dir", cwd)
	}
}

// The child env is an allowlist: ezllm's secrets never reach the CLI.
func TestChildEnvIsAllowlisted(t *testing.T) {
	t.Setenv("EZLLM_MASTER_KEY", "super-secret")
	t.Setenv("OPENAI_API_KEY", "sk-should-not-pass")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "aws-secret")
	t.Setenv("LANG", "C.UTF-8")
	r, home := fakeRunner(t, "ok")
	if _, err := r.Run(context.Background(), simpleRequest(), nil); err != nil {
		t.Fatal(err)
	}
	_, env, _, _ := readStarted(t, home)
	joined := strings.Join(env, "\n")
	for _, leaked := range []string{"super-secret", "sk-should-not-pass", "aws-secret"} {
		if strings.Contains(joined, leaked) {
			t.Errorf("secret %q reached the child env", leaked)
		}
	}
	if !slices.Contains(env, "CODEX_HOME="+home) || !slices.Contains(env, "LANG=C.UTF-8") {
		t.Errorf("env is missing CODEX_HOME or LANG: %v", env)
	}
	for _, kv := range env {
		if strings.HasPrefix(kv, "HOME=") && !strings.Contains(kv, "codex-bridge-") {
			t.Errorf("HOME = %q, want the per-request temp dir", kv)
		}
	}
}

func TestPlanLimitIs429WithTheCLIsWords(t *testing.T) {
	r, _ := fakeRunner(t, "usage_limit")
	_, err := r.Run(context.Background(), simpleRequest(), nil)
	var ne *NativeError
	if !errors.As(err, &ne) || ne.Status != 429 || !strings.Contains(ne.Message, "usage limit") {
		t.Fatalf("err = %v, want 429 carrying the CLI's message", err)
	}
}

func TestModelRefusedByThreadStartIs400(t *testing.T) {
	r, _ := fakeRunner(t, "bad_model")
	_, err := r.Run(context.Background(), simpleRequest(), nil)
	var ne *NativeError
	if !errors.As(err, &ne) || ne.Status != 400 || !strings.Contains(ne.Message, "not supported") {
		t.Fatalf("err = %v, want 400 with the CLI's words", err)
	}
}

func TestChildExitMidTurnIs502(t *testing.T) {
	r, _ := fakeRunner(t, "exit_midturn")
	_, err := r.Run(context.Background(), simpleRequest(), nil)
	var ne *NativeError
	if !errors.As(err, &ne) || ne.Status != 502 {
		t.Fatalf("err = %v, want 502 native_closed", err)
	}
}

// A cancelled request (client gone) must kill and reap the child and remove
// its work dir: a leaked child keeps drawing on the plan.
func TestCancelMidStreamReapsTheChild(t *testing.T) {
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		t.Skip("needs /proc to observe the child")
	}
	r, home := fakeRunner(t, "hang")
	ctx, cancel := context.WithCancel(context.Background())
	got := 0
	_, err := r.Run(ctx, simpleRequest(), func(Delta) error {
		got++
		if got == 3 {
			cancel()
		}
		return nil
	})
	if err == nil {
		t.Fatal("Run returned nil after cancel")
	}
	_, _, pid, cwd := readStarted(t, home)
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat("/proc/" + strconv.Itoa(pid)); err != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("child %d still exists after cancel", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(filepath.Dir(cwd)); !os.IsNotExist(err) {
		t.Fatalf("work dir %s survived the run", filepath.Dir(cwd))
	}
}

func TestSinkErrorEndsTheRun(t *testing.T) {
	r, _ := fakeRunner(t, "hang")
	gone := errors.New("client went away")
	_, err := r.Run(context.Background(), simpleRequest(), func(Delta) error { return gone })
	if !errors.Is(err, gone) {
		t.Fatalf("err = %v, want the sink error", err)
	}
}

func TestModelsAndRateLimitsReads(t *testing.T) {
	r, _ := fakeRunner(t, "ok")
	models, err := r.Models(context.Background())
	if err != nil || len(models) != 2 || models[1].ID != "gpt-reserve" || !models[1].Hidden ||
		!slices.Equal(models[0].Efforts, []string{"low", "high"}) {
		t.Fatalf("models = %+v err = %v (hidden models must be included)", models, err)
	}
	rl, err := r.RateLimits(context.Background())
	if err != nil || rl.Primary == nil || rl.Primary.WindowDurationMins != 300 || rl.Secondary.UsedPercent != 12.5 {
		t.Fatalf("rate limits = %+v err = %v", rl, err)
	}
}

func TestMissingBinaryIs503(t *testing.T) {
	r := &Runner{Bin: filepath.Join(t.TempDir(), "no-codex"), CodexHome: t.TempDir()}
	_, err := r.Run(context.Background(), simpleRequest(), nil)
	var ne *NativeError
	if !errors.As(err, &ne) || ne.Status != 503 || ne.Code != "binary_missing" {
		t.Fatalf("err = %v, want 503 binary_missing", err)
	}
}

// The client's reasoning effort reaches the child as config: Codex 0.174.0
// does not apply turn/start's effort on its own. No effort, no override.
func TestEffortIsSetAsChildConfig(t *testing.T) {
	for _, cache := range []bool{false, true} {
		for _, effort := range []string{"high", ""} {
			t.Run(fmt.Sprintf("cache=%t/effort=%q", cache, effort), func(t *testing.T) {
				r, home := fakeRunner(t, "ok")
				r.ForkCache = cache
				req := simpleRequest()
				req.Effort = effort
				if _, err := r.Run(context.Background(), req, nil); err != nil {
					t.Fatal(err)
				}
				args, _, _, _ := readStarted(t, home)
				joined := strings.Join(args, " ")
				has := strings.Contains(joined, "model_reasoning_effort=")
				if effort == "" && has {
					t.Fatalf("no effort requested, yet the child got one: %v", args)
				}
				if effort != "" && !strings.Contains(joined, `-c model_reasoning_effort="high"`) {
					t.Fatalf("child args %v: effort high is missing", args)
				}
			})
		}
	}
}

// verbosity is an API parameter: it reaches the child as model_verbosity,
// and a value the API does not define is refused, not dropped.
func TestVerbosityReachesTheChild(t *testing.T) {
	req, err := ParseRequest([]byte(`{"model":"gpt-6.1-sol","verbosity":"High","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil || req.Verbosity != "high" {
		t.Fatalf("verbosity = %q, err %v", req.Verbosity, err)
	}
	if _, err := ParseRequest([]byte(`{"model":"gpt-6.1-sol","verbosity":"loud","messages":[{"role":"user","content":"hi"}]}`)); err == nil {
		t.Fatal("verbosity loud was accepted")
	}
	r, home := fakeRunner(t, "ok")
	if _, err := r.Run(context.Background(), req, nil); err != nil {
		t.Fatal(err)
	}
	args, _, _, _ := readStarted(t, home)
	if !strings.Contains(strings.Join(args, " "), `-c model_verbosity="high"`) {
		t.Fatalf("child args %v: verbosity high is missing", args)
	}
}
