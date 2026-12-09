package claudebridge

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A turn through the bridge runs as the same request would on the API: no
// context the client did not send beyond Claude Code's two system blocks, the
// API's thinking and context defaults instead of the CLI's, model ids the API
// knows, automatic caching, and replies a client can send back. On CLI 2.1.332
// the middle four subtests failed before the fix each guards; plain and the
// round trip fail once the CLI adds context of its own or changes its frames.
// EZLLM_CLAUDE_LIVE=1; EZLLM_CLAUDE_LIVE_MODEL picks
// the model (default claude-haiku-5-5), EZLLM_CLAUDE_LIVE_CONFIG the login
// folder (default ~/.claude-sub).
func TestLiveParityTurnRunsAsOnTheAPI(t *testing.T) {
	if os.Getenv("EZLLM_CLAUDE_LIVE") != "1" {
		t.Skip("set EZLLM_CLAUDE_LIVE=1 to run against the logged-in Claude Code CLI")
	}
	home, _ := os.UserHomeDir()
	model := os.Getenv("EZLLM_CLAUDE_LIVE_MODEL")
	if model == "" {
		model = "claude-haiku-5-5"
	}
	config := os.Getenv("EZLLM_CLAUDE_LIVE_CONFIG")
	if config == "" {
		config = filepath.Join(home, ".claude-sub")
	}
	r := &Runner{Bin: filepath.Join(home, ".local/share/claude-bridge/current/claude"), ConfigDir: config,
		Timeout: 3 * time.Minute, MaxConcurrent: 1}
	// run returns the reply and the prompt tokens the upstream call reported
	// at message_start, before the CLI's end-of-turn total.
	run := func(t *testing.T, body map[string]any) (*StreamWriter, int, error) {
		t.Helper()
		if _, ok := body["model"]; !ok {
			body["model"] = model
		}
		if _, ok := body["max_tokens"]; !ok {
			body["max_tokens"] = 64
		}
		raw, _ := json.Marshal(body)
		req, err := ParseRequest(raw)
		if err != nil {
			t.Fatal(err)
		}
		alias, err := ModelAlias(req.Model)
		if err != nil {
			t.Fatal(err)
		}
		sw := &StreamWriter{}
		start := 0
		_, err = r.Run(context.Background(), req, alias, func(f Frame) error {
			var ev struct {
				Type    string `json:"type"`
				Message struct {
					Usage Usage `json:"usage"`
				} `json:"message"`
			}
			if f.Type == "stream_event" && start == 0 && json.Unmarshal(f.Event, &ev) == nil && ev.Type == "message_start" {
				u := ev.Message.Usage
				start = u.InputTokens + u.CacheCreationInputTokens + u.CacheReadInputTokens
			}
			return sw.Handle(f)
		})
		return sw, start, err
	}
	okTurn := func(extra map[string]any) map[string]any {
		body := map[string]any{"system": "Be brief.", "messages": []any{map[string]any{"role": "user", "content": "Reply with exactly: ok"}}}
		for k, v := range extra {
			body[k] = v
		}
		return body
	}
	prompt := func(u Usage) int { return u.InputTokens + u.CacheCreationInputTokens + u.CacheReadInputTokens }

	t.Run("plain", func(t *testing.T) {
		sw, _, err := run(t, okTurn(nil))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(strings.ToLower(sw.text.String()), "ok") {
			t.Errorf("answer %q", sw.text.String())
		}
		if n := prompt(sw.usage); n > ParityInputLimit {
			t.Errorf("plain turn cost %d prompt tokens (limit %d): the CLI adds context the client did not send", n, ParityInputLimit)
		}
		t.Logf("plain turn: %d prompt tokens", prompt(sw.usage))
	})
	t.Run("thinking disabled", func(t *testing.T) {
		if _, _, err := run(t, okTurn(map[string]any{"thinking": map[string]any{"type": "disabled"}})); err != nil {
			t.Fatalf("the API accepts this request: %v", err)
		}
	})
	t.Run("1m model id", func(t *testing.T) {
		if _, _, err := run(t, okTurn(map[string]any{"model": model + "[1m]"})); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("no thinking by default before Claude 5", func(t *testing.T) {
		sw, _, err := run(t, okTurn(map[string]any{"model": "claude-haiku-4-5"}))
		if err != nil {
			if strings.Contains(err.Error(), "selected model") {
				t.Skip("this login no longer serves claude-haiku-4-5")
			}
			t.Fatal(err)
		}
		var details struct {
			Thinking int `json:"thinking_tokens"`
		}
		_ = json.Unmarshal(sw.outputDetails, &details)
		if details.Thinking > 0 || sw.usage.OutputTokens > 16 {
			t.Errorf("thought for %d tokens (%d output) on a request the API answers without thinking", details.Thinking, sw.usage.OutputTokens)
		}
	})
	t.Run("automatic caching", func(t *testing.T) {
		var log strings.Builder
		for i := 0; i < 160; i++ {
			fmt.Fprintf(&log, "Record %d: valve %d on line %d reads %d psi. ", i, i%4, i*7%13, i*37%101)
		}
		body := func() map[string]any {
			return map[string]any{"cache_control": map[string]any{"type": "ephemeral"}, "messages": []any{
				map[string]any{"role": "user", "content": "Here is a plant log.\n" + log.String()},
				map[string]any{"role": "assistant", "content": "Noted. What would you like to know?"},
				map[string]any{"role": "user", "content": "Reply with exactly: ok"}}}
		}
		var read int
		for i := 0; i < 2; i++ {
			sw, _, err := run(t, body())
			if err != nil {
				t.Fatal(err)
			}
			read = sw.usage.CacheReadInputTokens
			t.Logf("call %d: input %d, cache write %d, cache read %d", i+1, sw.usage.InputTokens, sw.usage.CacheCreationInputTokens, read)
		}
		if read == 0 {
			t.Error("the second call read nothing from the cache")
		}
	})
	// A non-stream reply is assembled from the CLI's per-block frames. Sent
	// back with the tool results, as a client does, it must be a valid next
	// request: thinking blocks keep their signatures and no block carries a
	// field the API refuses. Its usage is the one upstream call's.
	t.Run("tool turn round-trips", func(t *testing.T) {
		tools := []any{map[string]any{"name": "get_weather", "description": "Current temperature of a city, in degrees Celsius.",
			"input_schema": map[string]any{"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}, "required": []any{"city"}}}}
		// The arithmetic makes the model think before it calls the tool.
		question := map[string]any{"role": "user", "content": "Work out 17 × 23 first. If the result is odd, use the tool for Rome; if it is even, for Paris. Then report that city's temperature."}
		turn := func(messages ...any) map[string]any {
			return map[string]any{"max_tokens": 4000, "output_config": map[string]any{"effort": "max"}, "tools": tools, "messages": messages}
		}
		sw, start, err := run(t, turn(question))
		if err != nil {
			t.Fatal(err)
		}
		reply := sw.Message(model)
		content, _ := reply["content"].([]map[string]any)
		var results []any
		thought := false
		for _, b := range content {
			switch b["type"] {
			case "thinking":
				thought = true
				if sig, _ := b["signature"].(string); sig == "" {
					t.Error("a thinking block lost its signature: the client cannot send it back")
				}
			case "tool_use":
				input, _ := b["input"].(map[string]any)
				temp := "18"
				if city, _ := input["city"].(string); strings.Contains(strings.ToLower(city), "rome") {
					temp = "24"
				}
				results = append(results, map[string]any{"type": "tool_result", "tool_use_id": b["id"], "content": temp})
			}
		}
		if reply["stop_reason"] != "tool_use" || len(results) == 0 {
			t.Fatalf("no tool call: %v", reply)
		}
		if total := prompt(sw.usage); total > start+start/10 {
			t.Errorf("usage counts more than the one upstream call: %d prompt tokens against %d at message_start", total, start)
		}
		t.Logf("thinking block: %t, tool calls: %d, prompt tokens %d (message_start %d)", thought, len(results), prompt(sw.usage), start)
		next, _, err := run(t, turn(question, map[string]any{"role": "assistant", "content": content}, map[string]any{"role": "user", "content": results}))
		if err != nil {
			t.Fatalf("the reply did not round-trip: %v", err)
		}
		if next.stopReasonOr("end_turn") == "end_turn" && !strings.Contains(next.text.String(), "24") {
			t.Errorf("answer %q, want Rome's 24", next.text.String())
		}
	})
}
