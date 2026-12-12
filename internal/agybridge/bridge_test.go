package agybridge

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Measured on 1.4.7 against an account that had not passed Google's
// eligibility check (stdout, one line; the sign-in continuation is shortened
// but keeps its shape).
const measuredIneligible = `{"event":"result","result":{"conversation_id":"","status":"ERROR","response":"","error":"Eligibility check failed: Your current account is not eligible for Antigravity. Verify your account to continue.\n\nPlease verify your account in your browser to continue:\nhttps://accounts.google.com/v3/signin/continue?plt=AKgnsbuSECRET&flowName=GlifWebSignIn","duration_seconds":2.1,"num_turns":0,"usage":{"input_tokens":0,"output_tokens":0,"thinking_tokens":0,"cache_read_tokens":0,"total_tokens":0}}}`

// Measured `agy models` output (1.4.7, personal plan).
const measuredModels = "Fetching available models...\ngemini-3.8-flash-high\tGemini 3.8 Flash (High)\ngemini-3.8-flash-medium\tGemini 3.8 Flash (Medium)\ngemini-3.8-flash-low\tGemini 3.8 Flash (Low)\nclaude-sonnet-4-6\tClaude Sonnet 4.6 (Thinking)\nclaude-opus-4-6-thinking\tClaude Opus 4.6 (Thinking)\ngpt-oss-120b-medium\tGPT-OSS 120B (Medium)\n"

const okStream = `{"event":"init","conversation_id":"c1","init":{"agent":"ezllm-bridge","cwd":"/w","tools":["run_command","write_to_file"],"permission_mode":"request-review"}}
{"event":"step_update","conversation_id":"c1","step_index":0,"state":"DONE","step_type":"user_input"}
{"event":"step_update","conversation_id":"c1","step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"po"}
{"event":"step_update","conversation_id":"c1","step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"ng"}
{"event":"step_update","conversation_id":"c1","step_index":1,"state":"DONE","step_type":"agent_response"}
{"event":"result","result":{"conversation_id":"c1","status":"SUCCESS","response":"pong","duration_seconds":3.1,"num_turns":1,"usage":{"input_tokens":120,"output_tokens":30,"thinking_tokens":20,"cache_read_tokens":80,"total_tokens":150}}}`

// fakeAgy writes a shell script that records its argv, env, stdin and the
// bridge agent it finds in its workspace, then prints stdout. exit is its exit
// code.
func fakeAgy(t *testing.T, stdout string, exit int) (bin, dir string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake CLI is a shell script")
	}
	dir = t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "out"), []byte(stdout+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + dir + "/argv\nenv > " + dir + "/env\npwd > " + dir + "/cwd\ncat .agents/agents/ezllm-bridge.md > " + dir + "/agent 2>/dev/null\ncat > " + dir + "/stdin\ncat " + dir + "/out\necho 'some stderr' >&2\nexit " + itoa(exit) + "\n"
	bin = filepath.Join(dir, "agy")
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return bin, dir
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A CLI that prints its result frame and then hangs (never exits) must not
// hold the bridge slot until the turn deadline: after the final frame the
// runner gives a short grace, then kills and reaps. Regression: cmd.Wait()
// ran with no prior kill, so the deferred kill only fired after Wait
// returned — i.e. at the deadline.
func TestRunReapsCLIThatHangsAfterResult(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake CLI is a shell script")
	}
	dir := t.TempDir()
	script := "#!/bin/sh\ncat > /dev/null\ncat " + filepath.Join(dir, "out") + "\nsleep 60\n"
	if err := os.WriteFile(filepath.Join(dir, "out"), []byte(okStream+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "agy")
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	r := &Runner{Bin: bin, Home: "/agy-sub", Timeout: 60 * time.Second}
	start := time.Now()
	res, err := r.Run(context.Background(), Request{Prompt: "ping"}, nil)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Run: %v after %s", err, elapsed)
	}
	if res.Text != "pong" {
		t.Fatalf("text = %q, want pong", res.Text)
	}
	if elapsed > 15*time.Second {
		t.Fatalf("turn took %s — the hanging CLI was waited on instead of reaped after its result", elapsed)
	}
}

func TestRunStreamsDeltasAndUsage(t *testing.T) {
	bin, dir := fakeAgy(t, okStream, 0)
	t.Setenv("EZLLM_MASTER_KEY", "must-not-leak")
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/run/user/1000/bus")
	t.Setenv("GEMINI_API_KEY", "must-not-leak")
	r := &Runner{Bin: bin, Home: "/agy-sub", Timeout: 10 * time.Second}
	var deltas []string
	res, err := r.Run(context.Background(), Request{Model: "gemini-3.8-flash-low", Prompt: "say pong"},
		func(s string) error { deltas = append(deltas, s); return nil })
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(deltas, "") != "pong" || len(deltas) != 2 || res.Text != "pong" {
		t.Fatalf("deltas %q text %q", deltas, res.Text)
	}
	if res.Usage.InputTokens != 120 || res.Usage.OutputTokens != 30 || res.Usage.ThinkingTokens != 20 || res.Usage.CacheRead != 80 {
		t.Fatalf("usage %+v", res.Usage)
	}

	argv := read(t, dir+"/argv")
	for _, want := range []string{"--print=\n", "stream-json", "--disable-slash-commands", "--agent\nezllm-bridge\n", "--model\ngemini-3.8-flash-low"} {
		if !strings.Contains(argv, want) {
			t.Fatalf("argv lacks %q:\n%s", want, argv)
		}
	}
	if strings.Contains(argv, "dangerously") || strings.Contains(argv, "say pong") {
		t.Fatalf("argv skips permissions or carries the prompt:\n%s", argv)
	}
	var in struct {
		Event   string `json:"event"`
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(read(t, dir+"/stdin"))), &in); err != nil || in.Event != "user" || in.Message.Content != "say pong" {
		t.Fatalf("stdin message %+v (%v)", in, err)
	}
	env := read(t, dir+"/env")
	if !strings.Contains(env, "HOME=/agy-sub\n") {
		t.Fatalf("child HOME is not the login dir:\n%s", env)
	}
	for _, leak := range []string{"must-not-leak", "DBUS_SESSION_BUS_ADDRESS"} {
		if strings.Contains(env, leak) {
			t.Fatalf("child env carries %s", leak)
		}
	}
	cwd := strings.TrimSpace(read(t, dir+"/cwd"))
	if !strings.Contains(filepath.Base(cwd), "agy-bridge-") {
		t.Fatalf("child ran in %s, not a fresh workspace", cwd)
	}
	if _, err := os.Stat(cwd); !os.IsNotExist(err) {
		t.Fatalf("workspace %s survived the turn", cwd)
	}
}

func TestRunIneligibleIs403WithoutTheLink(t *testing.T) {
	bin, _ := fakeAgy(t, measuredIneligible, 1)
	r := &Runner{Bin: bin, Home: t.TempDir(), Timeout: 10 * time.Second}
	_, err := r.Run(context.Background(), Request{Model: "m", Prompt: "hi"}, nil)
	ne := asNative(err)
	if ne.Status != 403 || ne.Code != "account_ineligible" || !strings.Contains(ne.Message, "not eligible") {
		t.Fatalf("got %+v", ne)
	}
	if strings.Contains(ne.Message, "accounts.google.com") || strings.Contains(ne.Message, "SECRET") {
		t.Fatalf("the sign-in link reached the client: %s", ne.Message)
	}
}

func TestRunWithoutResultIs502WithStderr(t *testing.T) {
	bin, _ := fakeAgy(t, `not json at all`, 3)
	r := &Runner{Bin: bin, Home: t.TempDir(), Timeout: 10 * time.Second}
	_, err := r.Run(context.Background(), Request{Model: "m", Prompt: "hi"}, nil)
	ne := asNative(err)
	if ne.Status != 502 || !strings.Contains(ne.Message, "exited 3") || !strings.Contains(ne.Message, "some stderr") {
		t.Fatalf("got %+v", ne)
	}
}

func TestMapError(t *testing.T) {
	for msg, want := range map[string]int{
		"authentication required: run agy interactively":          401,
		"RESOURCE_EXHAUSTED: daily quota reached":                 429,
		"You have run out of credits":                             429,
		"unknown model \"x\"":                                     400,
		"Agent execution terminated due to error.":                502,
		"Eligibility check failed: account is not eligible today": 403,
	} {
		if got := mapError("ERROR", msg); got.Status != want {
			t.Errorf("%q → %d, want %d", msg, got.Status, want)
		}
	}
}

func TestParseRequestBuildsTranscript(t *testing.T) {
	req, err := parseRequest([]byte(`{"model":"m","messages":[
		{"role":"system","content":"Be terse."},
		{"role":"user","content":"hi"},
		{"role":"assistant","content":[{"type":"text","text":"hello"}]},
		{"role":"user","content":"again"}]}`), false)
	if err != nil {
		t.Fatal(err)
	}
	want := "Earlier turns of this conversation, oldest first:\n\n<turn role=\"user\">\nhi\n</turn>\n<turn role=\"assistant\">\nhello\n</turn>\n\nReply to the latest user message:\n\nagain"
	if req.Prompt != want || req.System != "Be terse." {
		t.Fatalf("system %q prompt %q", req.System, req.Prompt)
	}
	lone, _ := parseRequest([]byte(`{"model":"m","messages":[{"role":"developer","content":"Be terse."},{"role":"user","content":"just this"}]}`), false)
	if lone.Prompt != "just this" || lone.System != "Be terse." {
		t.Fatalf("a lone message is reframed: system %q prompt %q", lone.System, lone.Prompt)
	}
}

// The CLI turns a body line that starts with "# " into an XML section, even in
// a code block: a no-break space after the "#" keeps it as written.
func TestAgentBodyKeepsHeadingsAsWritten(t *testing.T) {
	const nb = "\u00a0"
	for in, want := range map[string]string{
		"# Role\nYou are X.":            "#" + nb + "Role\nYou are X.",
		"```sh\n# comment\necho\n```":   "```sh\n#" + nb + "comment\necho\n```",
		"  # indented\n\t# tab":         "  #" + nb + "indented\n\t#" + nb + "tab",
		"#  two spaces\r\n# crlf\r":     "#" + nb + " two spaces\r\n#" + nb + "crlf\r",
		nb + "# after a no-break space": nb + "#" + nb + "after a no-break space",
		"## Sub\n#tag\n#\n# \n\\# x":    "## Sub\n#tag\n#\n# \n\\# x",
	} {
		if got := agentBody(in); got != want {
			t.Errorf("agentBody(%q) = %q, want %q", in, got, want)
		}
	}
}

// Every listed model fixes its own reasoning level, and the CLI refuses the turn
// when --effort names another one (measured, 1.5.13: "--model
// gemini-4-hydrogen-medium conflicts with --effort=high"). The client's level must
// reach neither the CLI nor the conversation cache key.
func TestClientReasoningEffortIsIgnored(t *testing.T) {
	const text = `"messages":[{"role":"user","content":"x"}]`
	const tools = text + `,"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}]`
	for name, body := range map[string]string{"text": text, "tools": tools} {
		base, err := parseRequest([]byte(`{"model":"gemini-4-hydrogen-medium",`+body+`}`), true)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, effort := range []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"} {
			req, err := parseRequest([]byte(`{"model":"gemini-4-hydrogen-medium","reasoning_effort":"`+effort+`",`+body+`}`), true)
			if err != nil {
				t.Fatalf("%s %s: %v", name, effort, err)
			}
			got := argv(req)
			if strings.Join(got, "\n") != strings.Join(argv(base), "\n") || strings.Contains(strings.Join(got, "\n"), "--effort") {
				t.Errorf("%s %s: argv %q", name, effort, got)
			}
			a, b := cacheState(base), cacheState(req)
			if (name == "tools") != (a != nil && b != nil) || (a != nil && a.key != b.key) {
				t.Errorf("%s %s: the level splits the conversation cache", name, effort)
			}
		}
	}
}

func TestParseRequestRefusals(t *testing.T) {
	for name, body := range map[string]string{
		"tools":     `{"model":"m","messages":[{"role":"user","content":"x"}],"tools":[{"type":"function","function":{"name":"f"}}]}`,
		"tool msg":  `{"model":"m","messages":[{"role":"user","content":"x"},{"role":"tool","content":"r","tool_call_id":"1"}]}`,
		"image":     `{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:"}}]}]}`,
		"n":         `{"model":"m","n":2,"messages":[{"role":"user","content":"x"}]}`,
		"last asst": `{"model":"m","messages":[{"role":"user","content":"x"},{"role":"assistant","content":"y"}]}`,
		"no model":  `{"messages":[{"role":"user","content":"x"}]}`,
	} {
		if _, err := parseRequest([]byte(body), false); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestParseModelsMeasured(t *testing.T) {
	ms := ParseModels(measuredModels)
	if len(ms) != 6 || ms[0].ID != "gemini-3.8-flash-high" || ms[3].DisplayName != "Claude Sonnet 4.6 (Thinking)" {
		t.Fatalf("models %+v", ms)
	}
}

type fakeExec struct {
	res   Result
	err   error
	calls int
}

func (f *fakeExec) Run(_ context.Context, req Request, delta func(string) error) (Result, error) {
	f.calls++
	if delta != nil && f.err == nil {
		for _, d := range []string{"po", "ng"} {
			if err := delta(d); err != nil {
				return Result{}, err
			}
		}
	}
	return f.res, f.err
}

func newTestServer(ex Executor) *httptest.Server {
	s := &Server{Runner: ex, Token: "tok", Version: "test", Models: ParseModels(measuredModels), CallerTools: true,
		Now: func() time.Time { return time.Unix(1700000000, 0) }}
	return httptest.NewServer(s.Handler())
}

func post(t *testing.T, url, token, body string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest("POST", url+"/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestServerChat(t *testing.T) {
	ex := &fakeExec{res: Result{Text: "pong", Usage: Usage{InputTokens: 120, OutputTokens: 30, ThinkingTokens: 20, CacheRead: 80}}}
	ts := newTestServer(ex)
	defer ts.Close()

	if resp := post(t, ts.URL, "wrong", `{}`); resp.StatusCode != 401 {
		t.Fatalf("wrong token = %d", resp.StatusCode)
	}
	resp := post(t, ts.URL, "tok", `{"model":"no-such","messages":[{"role":"user","content":"x"}]}`)
	if resp.StatusCode != 400 || ex.calls != 0 {
		t.Fatalf("unknown model = %d after %d spawns", resp.StatusCode, ex.calls)
	}

	resp = post(t, ts.URL, "tok", `{"model":"gemini-3.8-flash-low","messages":[{"role":"user","content":"x"}]}`)
	var out struct {
		Choices []struct {
			Message struct{ Content string } `json:"message"`
		} `json:"choices"`
		Usage map[string]any `json:"usage"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if resp.StatusCode != 200 || out.Choices[0].Message.Content != "pong" || out.Usage["prompt_tokens"] != 200.0 || out.Usage["completion_tokens"] != 30.0 {
		t.Fatalf("non-stream %d %+v", resp.StatusCode, out)
	}

	resp = post(t, ts.URL, "tok", `{"model":"gemini-3.8-flash-low","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"x"}]}`)
	var text strings.Builder
	var sawUsage, sawStop, sawDone bool
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		line := strings.TrimPrefix(sc.Text(), "data: ")
		if line == "[DONE]" {
			sawDone = true
			continue
		}
		var c struct {
			Choices []struct {
				Delta        struct{ Content string } `json:"delta"`
				FinishReason *string                  `json:"finish_reason"`
			} `json:"choices"`
			Usage map[string]any `json:"usage"`
		}
		if json.Unmarshal([]byte(line), &c) != nil {
			continue
		}
		for _, ch := range c.Choices {
			text.WriteString(ch.Delta.Content)
			if ch.FinishReason != nil && *ch.FinishReason == "stop" {
				sawStop = true
			}
		}
		if c.Usage != nil {
			sawUsage = c.Usage["completion_tokens_details"].(map[string]any)["reasoning_tokens"] == 20.0
		}
	}
	if text.String() != "pong" || !sawStop || !sawUsage || !sawDone {
		t.Fatalf("stream text %q stop %v usage %v done %v", text.String(), sawStop, sawUsage, sawDone)
	}
}

func TestServerErrorBeforeOutputKeepsStatus(t *testing.T) {
	ts := newTestServer(&fakeExec{err: mapError("ERROR", "Eligibility check failed: not eligible")})
	defer ts.Close()
	resp := post(t, ts.URL, "tok", `{"model":"gemini-3.8-flash-low","stream":true,"messages":[{"role":"user","content":"x"}]}`)
	if resp.StatusCode != 403 {
		t.Fatalf("stream failure before output = %d, want 403", resp.StatusCode)
	}
}

func TestRunRefusesALoosePermissionMode(t *testing.T) {
	bin, _ := fakeAgy(t, `{"event":"init","conversation_id":"c","init":{"agent":"ezllm-bridge","cwd":"/w","tools":["run_command"],"permission_mode":"always-proceed"}}
{"event":"step_update","conversation_id":"c","step_type":"agent_response","text_delta":"leaked"}
{"event":"result","result":{"status":"SUCCESS","response":"leaked"}}`, 0)
	r := &Runner{Bin: bin, Home: t.TempDir(), Timeout: 10 * time.Second}
	var got string
	_, err := r.Run(context.Background(), Request{Model: "m", Prompt: "hi"}, func(s string) error { got += s; return nil })
	if ne := asNative(err); ne.Code != "lockdown" || got != "" {
		t.Fatalf("always-proceed turn = %+v, streamed %q", ne, got)
	}
}

// Every turn runs as the bridge's agent, which has no tools; a schema turn
// lists only finish, which --json-schema answers through. The system text is
// the agent's body.
func TestRunWritesTheToollessAgent(t *testing.T) {
	bin, dir := fakeAgy(t, okStream, 0)
	r := &Runner{Bin: bin, Home: t.TempDir(), Timeout: 10 * time.Second}
	_, _ = r.Run(context.Background(), Request{Model: "m", Prompt: "hi", System: "Be brief.\n# Rules\nNo jokes."}, nil)
	if agent := read(t, dir+"/agent"); !strings.HasSuffix(agent, "commandExecutionPolicy: off\n---\nBe brief.\n#\u00a0Rules\nNo jokes.\n") {
		t.Fatalf("agent file with system text:\n%s", agent)
	}
	for _, schema := range []bool{false, true} {
		bin, dir := fakeAgy(t, okStream, 0)
		req := Request{Model: "m", Prompt: "hi"}
		want := "tools: []\n"
		if schema {
			var err error
			if req, err = parseRequest([]byte(lookupRequest), true); err != nil {
				t.Fatal(err)
			}
			want = "tools: [finish]\n"
		}
		r := &Runner{Bin: bin, Home: t.TempDir(), Timeout: 10 * time.Second}
		_, _ = r.Run(context.Background(), req, nil)
		agent := read(t, dir+"/agent")
		if !strings.HasPrefix(agent, "---\nname: ezllm-bridge\n") || !strings.Contains(agent, want) || !strings.HasSuffix(agent, "---\n") {
			t.Fatalf("schema=%v agent file:\n%s", schema, agent)
		}
	}
}

func TestRunRefusesAnotherAgent(t *testing.T) {
	for _, init := range []string{`{"permission_mode":"request-review"}`, `{"agent":"default","permission_mode":"request-review"}`} {
		bin, _ := fakeAgy(t, `{"event":"init","conversation_id":"c","init":`+init+`}
{"event":"step_update","conversation_id":"c","step_type":"agent_response","text_delta":"leaked"}
{"event":"result","result":{"status":"SUCCESS","response":"leaked"}}`, 0)
		r := &Runner{Bin: bin, Home: t.TempDir(), Timeout: 10 * time.Second}
		var got string
		_, err := r.Run(context.Background(), Request{Model: "m", Prompt: "hi"}, func(s string) error { got += s; return nil })
		if ne := asNative(err); ne.Code != "lockdown" || got != "" {
			t.Fatalf("init %s = %+v, streamed %q", init, ne, got)
		}
	}
}

func TestCheckSettings(t *testing.T) {
	write := func(body string) string {
		home := t.TempDir()
		dir := filepath.Join(home, ".gemini", "antigravity-cli")
		_ = os.MkdirAll(dir, 0o700)
		_ = os.WriteFile(filepath.Join(dir, "settings.json"), []byte(body), 0o600)
		return home
	}
	// What the interactive first run wrote on the host (1.4.7).
	if err := CheckSettings(write(`{"trustedWorkspaces":["/home/u","/home/u/project"]}`)); err != nil {
		t.Fatalf("first-run settings refused: %v", err)
	}
	if err := CheckSettings(t.TempDir()); err != nil {
		t.Fatalf("no settings refused: %v", err)
	}
	for _, body := range []string{
		`{"toolPermission":"always-proceed"}`,
		`{"toolPermission":"proceed-in-sandbox"}`,
		`{"allowNonWorkspaceAccess":true}`,
		`{"agentMode":"auto"}`,
		`{"permissions":{"allow":["command(git)"]}}`,
	} {
		if err := CheckSettings(write(body)); err == nil {
			t.Errorf("%s accepted", body)
		}
	}
}

func TestServerErrorAfterGenerationCarriesUsage(t *testing.T) {
	billed := &fakeExec{res: Result{Usage: Usage{InputTokens: 100, OutputTokens: 42}},
		err: cacheError("cache_resume_invalid", "native conversation identity changed")}
	srv := newTestServer(billed)
	defer srv.Close()
	resp := post(t, srv.URL, "tok", `{"model":"gemini-3.8-flash-high","messages":[{"role":"user","content":"hi"}]}`)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 502 || !strings.Contains(string(body), `"cache_resume_invalid"`) {
		t.Fatalf("status %d body %s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), `"completion_tokens":42`) || !strings.Contains(string(body), `"prompt_tokens":100`) {
		t.Fatalf("billed error lost its usage: %s", body)
	}

	unbilled := &fakeExec{err: cacheError("cache_closed", "conversation cache is closed")}
	srv2 := newTestServer(unbilled)
	defer srv2.Close()
	resp = post(t, srv2.URL, "tok", `{"model":"gemini-3.8-flash-high","messages":[{"role":"user","content":"hi"}]}`)
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.Contains(string(body), `"usage"`) {
		t.Fatalf("error without generation invented usage: %s", body)
	}
}

// What the CLI cannot carry is a fact about this hop, coded so a combo fails
// over (proxy refusesTools); a malformed body stays invalid_request.
func TestParseRequestCodesHopLimitsForFailover(t *testing.T) {
	cases := map[string]struct{ body, code string }{
		"n=2":         {`{"model":"m","n":2,"messages":[{"role":"user","content":"x"}]}`, "chat_parameter_unsupported"},
		"json schema": {`{"model":"m","response_format":{"type":"json_schema","json_schema":{"name":"r","schema":{"type":"object"}}},"messages":[{"role":"user","content":"x"}]}`, "chat_parameter_unsupported"},
		"bad format":  {`{"model":"m","response_format":{"type":"xml"},"messages":[{"role":"user","content":"x"}]}`, "invalid_request"},
		"image part":  {`{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}]}]}`, "chat_content_unsupported"},
		"no model":    {`{"messages":[{"role":"user","content":"x"}]}`, "invalid_request"},
		"not json":    {`{`, "invalid_request"},
	}
	for name, tc := range cases {
		_, err := parseRequest([]byte(tc.body), false)
		var u Unsupported
		if !errors.As(err, &u) || u.Code != tc.code {
			t.Errorf("%s: err = %v (code %q), want code %q", name, err, u.Code, tc.code)
		}
	}
}
