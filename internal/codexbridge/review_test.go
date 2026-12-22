package codexbridge

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A resumed turn hands Codex the pictures of a tool result, not just its text.
func TestResumedTurnKeepsPicturesInToolResults(t *testing.T) {
	const picture = "data:image/png;base64,AAAA"
	parsed, err := ParseRequest([]byte(`{"model":"gpt-6-luna","messages":[{"role":"user","content":"look"},` +
		`{"role":"assistant","content":null,"tool_calls":[{"id":"call-a","type":"function","function":{"name":"shot","arguments":"{}"}}]},` +
		`{"role":"tool","tool_call_id":"call-a","content":[{"type":"text","text":"31C"},{"type":"image_url","image_url":{"url":"` + picture + `"}}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	r, home := fakeRunner(t, "tools")
	if _, err := r.Run(context.Background(), weatherRequest(), nil); err != nil {
		t.Fatal(err)
	}
	follow := weatherRequest()
	follow.ToolResults, follow.toolParts = parsed.ToolResults, parsed.toolParts
	if _, err := r.Run(context.Background(), follow, nil); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(home, "tool_result.json"))
	if err != nil {
		t.Fatal(err)
	}
	if want := `[{"text":"31C","type":"inputText"},{"imageUrl":"` + picture + `","type":"inputImage"}]`; !strings.Contains(string(b), want) {
		t.Fatalf("tool result = %s, want %s", b, want)
	}
}

// An effort this hop's model lacks is no reason to end a combo.
func TestUnofferedEffortIsCodedForFailover(t *testing.T) {
	rec := do(t, testServer(&fakeExec{}), "POST", "/v1/chat/completions", `{"model":"gpt-6.1-sol","reasoning_effort":"ultra","messages":[{"role":"user","content":"hi"}]}`, "secret")
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), `"chat_parameter_unsupported"`) {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
}
