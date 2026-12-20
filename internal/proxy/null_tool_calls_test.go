package proxy

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/c4lyp5o/ezllm/internal/jsonbody"
	"github.com/c4lyp5o/ezllm/internal/provider"
)

// A chat request's "tool_calls": null is dropped on the way to the provider
// (Vercel AI Gateway refuses it); every other request goes out exactly as the
// model swap alone would send it.
func TestHopBodyDropsNullToolCallsOnChatOnly(t *testing.T) {
	withNull := []byte(`{"model":"alias","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"ok","tool_calls":null},{"role":"user","content":"more"}],"stream":true}`)
	original := append([]byte(nil), withNull...)

	chat := testRoute("http://up.invalid", provider.SurfaceChat)
	for name, doc := range map[string]*jsonbody.BodyDoc{"shared doc": jsonbody.Open(withNull), "no doc": nil} {
		got, _, err := prepareHopBody(withNull, chat, doc)
		if err != nil {
			t.Fatal(err)
		}
		var parsed struct {
			Model    string           `json:"model"`
			Stream   bool             `json:"stream"`
			Messages []map[string]any `json:"messages"`
		}
		if err := json.Unmarshal(got, &parsed); err != nil {
			t.Fatalf("%s: %v (%s)", name, err, got)
		}
		if parsed.Model != chat.Model || !parsed.Stream || len(parsed.Messages) != 3 {
			t.Fatalf("%s: hop body = %s, want the swapped model and every message", name, got)
		}
		if _, still := parsed.Messages[1]["tool_calls"]; still {
			t.Fatalf("%s: tool_calls null reached the provider: %s", name, got)
		}
		if parsed.Messages[1]["content"] != "ok" {
			t.Fatalf("%s: the assistant message lost its content: %s", name, got)
		}
	}
	if !bytes.Equal(withNull, original) {
		t.Fatal("the client's body was mutated in place")
	}

	// Other providers are not affected: a chat body without the null, and a
	// non-chat request carrying the same key, go out as the model swap alone.
	plain := []byte(`{"model":"alias","messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"1","type":"function","function":{"name":"f","arguments":"{}"}}]}]}`)
	anthropic := testRoute("http://up.invalid", provider.SurfaceAnthropic)
	anthropic.Account.Kind = provider.KindAnthropicCompat
	for name, c := range map[string]struct {
		body []byte
		rt   Route
	}{
		"chat without the null":    {plain, chat},
		"anthropic with the field": {withNull, anthropic},
	} {
		got, _, err := prepareHopBody(c.body, c.rt, nil)
		if err != nil {
			t.Fatal(err)
		}
		want, _, err := SwapModel(c.body, c.rt.Model)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("%s: hop body changed beyond the model swap:\n got %s\nwant %s", name, got, want)
		}
	}
}
