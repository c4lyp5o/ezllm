package jsonbody

import (
	"bytes"
	"encoding/json"
	"testing"
)

// The ledger's case (Vercel AI Gateway, 2026-12-19): an assistant message with
// "tool_calls": null. Only that member goes; every other byte stays.
func TestDropNullToolCallsRemovesOnlyTheNull(t *testing.T) {
	for _, c := range []struct{ name, in, want string }{
		{"last member",
			`{"model":"m","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"ok","tool_calls":null}]}`,
			`{"model":"m","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"ok"}]}`},
		{"middle member",
			`{"messages":[{"role":"assistant", "tool_calls" : null, "content":"ok"}]}`,
			`{"messages":[{"role":"assistant", "content":"ok"}]}`},
		{"first member",
			`{"messages":[{"tool_calls":null,"role":"assistant","content":"ok"}]}`,
			`{"messages":[{"role":"assistant","content":"ok"}]}`},
		{"only member",
			`{"messages":[{"tool_calls":null}]}`,
			`{"messages":[{}]}`},
		{"every message",
			`{"messages":[{"role":"assistant","tool_calls":null},{"role":"user","content":"x"},{"role":"assistant","tool_calls":null}]}`,
			`{"messages":[{"role":"assistant"},{"role":"user","content":"x"},{"role":"assistant"}]}`},
	} {
		out, changed := DropNullToolCalls([]byte(c.in))
		if !changed || string(out) != c.want {
			t.Errorf("%s:\n got %s (changed=%v)\nwant %s", c.name, out, changed, c.want)
			continue
		}
		if !json.Valid(out) {
			t.Errorf("%s: output is not valid JSON: %s", c.name, out)
		}
	}
}

// Everything else passes through as the same slice: other providers see the
// bytes they saw before.
func TestDropNullToolCallsLeavesOtherBodiesAlone(t *testing.T) {
	for name, in := range map[string]string{
		"no null":             `{"model":"m","messages":[{"role":"user","content":"hi"}]}`,
		"real tool calls":     `{"messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"1","type":"function","function":{"name":"f","arguments":"{}"}}]}]}`,
		"empty tool calls":    `{"messages":[{"role":"assistant","tool_calls":[]}]}`,
		"null content only":   `{"messages":[{"role":"assistant","content":null}]}`,
		"null outside":        `{"tool_calls":null,"messages":[{"role":"user","content":"hi"}]}`,
		"null in a tool":      `{"messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"f","parameters":{"tool_calls":null}}}]}`,
		"null in text":        `{"messages":[{"role":"user","content":"\"tool_calls\":null"}]}`,
		"nested deeper":       `{"messages":[{"role":"assistant","meta":{"tool_calls":null}}]}`,
		"anthropic shape":     `{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}],"system":null}`,
		"not an object":       `[{"tool_calls":null}]`,
		"malformed":           `{"messages":[{"tool_calls":null`,
		"messages not array":  `{"messages":{"tool_calls":null}}`,
		"string-valued field": `{"messages":[{"role":"assistant","tool_calls":"null"}]}`,
	} {
		raw := []byte(in)
		out, changed := DropNullToolCalls(raw)
		if changed || !bytes.Equal(out, raw) || &out[0] != &raw[0] {
			t.Errorf("%s: changed=%v, out %s; want the input slice untouched", name, changed, out)
		}
	}
}
