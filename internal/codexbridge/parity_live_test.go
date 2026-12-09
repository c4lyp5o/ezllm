package codexbridge

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A turn through the bridge sends what the same request sends to the API, and
// tool calls are plain (parallel) function calls. Before the parity catalog
// and QuietContext, the plain turn below cost 5,164 input tokens; with both,
// 18: the request upstream held the two messages and nothing else. The bounds
// leave room for the model's own framing but fail the moment any CLI context
// (skills, environment, multi-agent, code mode: 2,000 tokens or more), a
// second copy of the system prompt, or a fork template's seed comes back.
// EZLLM_CODEX_LIVE=1; EZLLM_CODEX_LIVE_MODEL picks the model (default
// gpt-6-luna).
func TestLiveParityTurnCostsWhatAnAPICallCosts(t *testing.T) {
	model := os.Getenv("EZLLM_CODEX_LIVE_MODEL")
	if model == "" {
		model = "gpt-6-luna"
	}
	parse := func(t *testing.T, body map[string]any) Request {
		t.Helper()
		body["model"] = model
		raw, _ := json.Marshal(body)
		req, err := ParseRequest(raw)
		if err != nil {
			t.Fatal(err)
		}
		return req
	}
	newRunner := func(t *testing.T, cache bool) *Runner {
		r := liveRunner(t)
		// production runs both where the CLI supports them
		r.ForkCache, r.NativeHistory = cache, true
		// The copy goes in a temp folder, not the operator's CODEX_HOME: this
		// runner has no sandbox, so the child can read it there.
		r.Catalog = &ParityCatalog{Source: filepath.Join(r.CodexHome, "models_cache.json"), Dir: t.TempDir(), Logf: t.Logf}
		if r.Catalog.Path() == "" {
			t.Fatal("no parity catalog from the CLI's catalog cache")
		}
		t.Cleanup(r.Shutdown)
		return r
	}

	for _, cache := range []bool{false, true} {
		t.Run(fmt.Sprintf("plain/cache=%t", cache), func(t *testing.T) {
			r := newRunner(t, cache)
			for i := 0; i < 2; i++ {
				res, err := r.Run(context.Background(), parse(t, map[string]any{"messages": []any{
					map[string]any{"role": "system", "content": "Be brief."},
					map[string]any{"role": "user", "content": "Reply with exactly: ok"}}}), nil)
				if err != nil {
					t.Fatal(err)
				}
				t.Logf("turn %d: %q, usage %+v", i+1, res.Text, res.Usage)
				if !strings.Contains(strings.ToLower(res.Text), "ok") || res.Usage.InputTokens == 0 || res.Usage.InputTokens > 30 {
					t.Fatalf("turn %d: text %q, usage %+v (want under 30 input tokens)", i+1, res.Text, res.Usage)
				}
			}
			if cache && r.CacheHits() == 0 {
				t.Fatal("the second turn did not reuse the template")
			}
		})
	}

	t.Run("tools", func(t *testing.T) {
		r := newRunner(t, true)
		tools := []any{map[string]any{"type": "function", "function": map[string]any{
			"name": "get_weather", "description": "Current weather for a city.",
			"parameters": map[string]any{"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}, "required": []string{"city"}}}}}
		history := []any{map[string]any{"role": "user", "content": "What is the weather in Kuala Lumpur and in Penang? Use the tool for each city."}}
		res, err := r.Run(context.Background(), parse(t, map[string]any{"tools": tools, "messages": history}), nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("tool turn: calls %+v", res.ToolCalls)
		if len(res.ToolCalls) == 0 {
			t.Fatalf("no tool call: %q", res.Text)
		}
		var calls []any
		for _, c := range res.ToolCalls {
			if c.Name != "get_weather" {
				t.Fatalf("call to %q", c.Name)
			}
			calls = append(calls, map[string]any{"id": c.ID, "type": "function", "function": map[string]any{"name": c.Name, "arguments": c.Arguments}})
		}
		history = append(history, map[string]any{"role": "assistant", "content": res.Text, "tool_calls": calls})
		for _, c := range res.ToolCalls {
			history = append(history, map[string]any{"role": "tool", "tool_call_id": c.ID, "content": "31C and sunny"})
		}
		// One call per city in one reply is the API's default; a model may
		// still take two replies, and then the second call arrives here.
		res, err = r.Run(context.Background(), parse(t, map[string]any{"tools": tools, "messages": history}), nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("after the results: %q, calls %d, usage %+v", res.Text, len(res.ToolCalls), res.Usage)
		if res.Usage.InputTokens > 400 {
			t.Fatalf("usage %+v (want under 400 input tokens)", res.Usage)
		}
		if len(res.ToolCalls) == 0 && !strings.Contains(res.Text, "31") {
			t.Fatalf("the tool results did not reach the answer: %q", res.Text)
		}
	})
}
