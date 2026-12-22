package claudebridge

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A request the bridge cannot use is the client's 400. Past ParseRequest it was
// a 502, which the gateway sends again and which rests a healthy login.
func TestBadMessagesAreTheClientsMistake(t *testing.T) {
	f := &fakeExec{}
	for name, c := range map[string]struct{ body, code string }{
		"unknown role": {`{"model":"sonnet","messages":[{"role":"tool","content":"x"},{"role":"user","content":"hi"}]}`, "invalid_request"},
		"no content":   {`{"model":"sonnet","messages":[{"role":"user"},{"role":"user","content":"hi"}]}`, "invalid_request"},
		"bad system":   {`{"model":"sonnet","system":7,"messages":[{"role":"user","content":"hi"}]}`, "invalid_request"},
		// Valid on the API, so another hop may take it.
		"system role": {`{"model":"sonnet","messages":[{"role":"system","content":"x"},{"role":"user","content":"hi"}]}`, "chat_tools_unsupported"},
	} {
		rec := post(t, testServer(f), c.body)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"code":"`+c.code+`"`) {
			t.Errorf("%s: %d %s, want 400 %s", name, rec.Code, rec.Body, c.code)
		}
	}
}

func TestRefusedBodiesAndModelsKeepTheirStatus(t *testing.T) {
	for _, c := range []struct {
		code, text string
		status     int
		errType    string
	}{
		{"invalid_request", `tools.0.input_schema: "oauth" is not valid`, 400, "invalid_request_error"},
		{"", `API Error: 400 messages.1: tool_use ids without tool_result, see login tool`, 400, "invalid_request_error"},
		{"model_not_found", "", 404, "not_found_error"},
		{"", "There's an issue with the selected model (x). It may not exist or you may not have access to it.", 404, "not_found_error"},
		{"", "API Error: 400 You're out of credits", 402, "billing_error"},
	} {
		if status, errType := MapNativeError(c.code, c.text); status != c.status || errType != c.errType {
			t.Errorf("MapNativeError(%q, %q) = %d/%s, want %d/%s", c.code, c.text, status, errType, c.status, c.errType)
		}
	}
}

// A finished answer survives a failure after it without streaming too.
func TestNonStreamKeepsTheAnswerWhenOnlyTheExitFailed(t *testing.T) {
	frames := fixtureFrames(t, "m2_single.jsonl")
	rec := post(t, testServer(&fakeExec{frames: frames, err: errors.New("native exited 1")}), weatherToolRequest+`}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"stop_reason":"tool_use"`) {
		t.Fatalf("complete answer lost: %d %s", rec.Code, rec.Body)
	}
	rec = post(t, testServer(&fakeExec{err: errors.New("native exited 1")}), weatherToolRequest+`}`)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("a run without an answer = %d, want 502", rec.Code)
	}
}

// A stderr line over any reader's limit must not stall the CLI.
func TestLongStderrLineDoesNotStallTheTurn(t *testing.T) {
	dir := t.TempDir()
	fixture, err := filepath.Abs(filepath.Join("testdata", "m2_single.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "fake-claude")
	script := "#!/bin/sh\ncat >/dev/null\nhead -c 3000000 /dev/zero | tr '\\0' x >&2\ncat " + fixture + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	r := &Runner{Bin: bin, ConfigDir: dir, Timeout: 8 * time.Second}
	req := Request{Model: "claude-sonnet", MaxTokens: 16, Messages: []Message{{Role: "user", Content: json.RawMessage(`"hi"`)}}}
	if _, err := r.Run(context.Background(), req, "sonnet", nil); err != nil {
		t.Fatalf("turn failed: %v", err)
	}
}

// Output the bridge cannot read, or a CLI that never exits, frees the slot.
func TestUnreadableOrStuckCLIFreesTheSlot(t *testing.T) {
	for name, c := range map[string]struct {
		script  string
		timeout time.Duration
		status  int
	}{
		"line over the limit": {"head -c 9000000 /dev/zero | tr '\\0' x\nsleep 60", time.Minute, 502},
		"output closed":       {"exec >&- 2>&-\nsleep 60", 3 * time.Second, 504},
	} {
		dir := t.TempDir()
		bin := filepath.Join(dir, "fake-claude")
		if err := os.WriteFile(bin, []byte("#!/bin/sh\ncat >/dev/null\n"+c.script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		r := &Runner{Bin: bin, ConfigDir: dir, Timeout: c.timeout}
		req := Request{Model: "claude-sonnet", MaxTokens: 16, Messages: []Message{{Role: "user", Content: json.RawMessage(`"hi"`)}}}
		done := make(chan error, 1)
		go func() {
			_, err := r.Run(context.Background(), req, "sonnet", nil)
			done <- err
		}()
		select {
		case err := <-done:
			var ne *NativeError
			if !errors.As(err, &ne) || ne.Status != c.status {
				t.Errorf("%s: err = %v, want status %d", name, err, c.status)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: the run still holds its slot", name)
		}
	}
}
