package agybridge

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A valid request this hop cannot carry fails over; invalid_request would end it.
func TestToolLimitsAreCodedForFailover(t *testing.T) {
	many := make([]string, 129)
	for i := range many {
		many[i] = fmt.Sprintf(`{"type":"function","function":{"name":"f%d"}}`, i)
	}
	for name, c := range map[string]struct{ body, code string }{
		"schema ref":      {strings.Replace(lookupRequest, `"key":{"type":"string"}`, `"key":{"$ref":"#/$defs/key"}`, 1), "chat_tools_unsupported"},
		"129 tools":       {`{"model":"m","tools":[` + strings.Join(many, ",") + `],"messages":[{"role":"user","content":"x"}]}`, "chat_tools_unsupported"},
		"legacy":          {`{"model":"m","functions":[{"name":"f"}],"messages":[{"role":"user","content":"x"}]}`, "chat_tools_unsupported"},
		"n=2":             {strings.Replace(lookupRequest, `"messages":`, `"n":2,"messages":`, 1), "chat_parameter_unsupported"},
		"response format": {strings.Replace(lookupRequest, `"messages":`, `"response_format":{"type":"json_object"},"messages":`, 1), "chat_parameter_unsupported"},
		"unknown choice":  {strings.Replace(lookupRequest, `"messages":`, `"tool_choice":"maybe","messages":`, 1), "invalid_request"},
	} {
		_, err := parseRequest([]byte(c.body), true)
		var u Unsupported
		if !errors.As(err, &u) || u.Code != c.code {
			t.Errorf("%s: err = %v (code %q), want code %q", name, err, u.Code, c.code)
		}
	}
}

// A history from another model may reuse ids each turn, send no arguments as ""
// and hold more calls than this hop makes itself.
func TestToolHistoryFromAnotherModelIsAccepted(t *testing.T) {
	turn := `{"role":"assistant","content":null,"tool_calls":[{"id":"call_0","type":"function","function":{"name":"lookup","arguments":""}}]},{"role":"tool","tool_call_id":"call_0","content":"ok"}`
	var calls, results []string
	for i := range maxToolCalls + 1 {
		calls = append(calls, fmt.Sprintf(`{"id":"p%d","type":"function","function":{"name":"lookup","arguments":"{}"}}`, i))
		results = append(results, fmt.Sprintf(`{"role":"tool","tool_call_id":"p%d","content":"ok"}`, i))
	}
	body := `{"model":"m",` + lookupTools + `,"messages":[{"role":"user","content":"x"},` + turn + `,` + turn +
		`,{"role":"assistant","content":null,"tool_calls":[` + strings.Join(calls, ",") + `]},` + strings.Join(results, ",") + `]}`
	req, err := parseRequest([]byte(body), true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(req.Prompt, `"arguments":"{}"`) || strings.Contains(req.Prompt, `"arguments":""`) {
		t.Fatal("empty arguments were not written as an empty object")
	}
	// Two calls with one id in the same reply still cannot be told apart.
	twice := `{"model":"m",` + lookupTools + `,"messages":[{"role":"assistant","content":null,"tool_calls":[` + calls[0] + `,` + calls[0] + `]},` + results[0] + `]}`
	if _, err := parseRequest([]byte(twice), true); err == nil {
		t.Fatal("one id for two open calls was accepted")
	}
}

func TestTooLongPromptIsTheClients400(t *testing.T) {
	ne := mapError("ERROR", "The input token count (1200000) exceeds the maximum number of tokens allowed (1048576).")
	if ne.Status != 400 || ne.Code != "context_length_exceeded" {
		t.Fatalf("got %d %s, want 400 context_length_exceeded", ne.Status, ne.Code)
	}
}

func TestLongStderrLineDoesNotStallTheTurn(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "out"), []byte(okStream+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "agy")
	script := "#!/bin/sh\ncat >/dev/null\nhead -c 3000000 /dev/zero | tr '\\0' x >&2\ncat " + dir + "/out\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	r := &Runner{Bin: bin, Home: dir, Timeout: 8 * time.Second}
	if _, err := r.Run(context.Background(), Request{Model: "m", Prompt: "hi"}, nil); err != nil {
		t.Fatalf("turn failed: %v", err)
	}
}

// Unreadable output ends the turn at once, not at its deadline.
func TestUnreadableOutputFreesTheSlot(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "agy")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\ncat >/dev/null\nhead -c 9000000 /dev/zero | tr '\\0' x\nsleep 60\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	r := &Runner{Bin: bin, Home: dir, Timeout: time.Minute}
	began := time.Now()
	_, err := r.Run(context.Background(), Request{Model: "m", Prompt: "hi"}, nil)
	if err == nil || !strings.Contains(err.Error(), "unreadable") || time.Since(began) > 10*time.Second {
		t.Fatalf("after %s: %v", time.Since(began), err)
	}
}
