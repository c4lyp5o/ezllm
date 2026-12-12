package translate

import (
	"encoding/json"
	"strings"
	"testing"
)

// Mixed text/image turns must keep block order: [image A, text, image B]
// renders text-first, then both images, only because the old renderer
// collected text and images into separate slices. Order is meaning (a
// caption belongs to the image it follows).
func TestChatContentPreservesBlockOrder(t *testing.T) {
	got := chatContentFromBlocks([]Block{
		{Kind: BlockImage, ImageURL: "data:a"},
		{Kind: BlockText, Text: "middle"},
		{Kind: BlockImage, ImageURL: "data:b"},
	})
	b, _ := json.Marshal(got)
	var parts []map[string]any
	if err := json.Unmarshal(b, &parts); err != nil {
		t.Fatalf("content is not a parts array: %s", b)
	}
	if len(parts) != 3 {
		t.Fatalf("parts = %d, want 3: %s", len(parts), b)
	}
	if parts[0]["type"] != "image_url" || parts[1]["type"] != "text" || parts[1]["text"] != "middle" || parts[2]["type"] != "image_url" {
		t.Errorf("order changed: %s", b)
	}
}

// An assistant image must stay an assistant item on the Responses wire,
// not be rewritten into a user turn.
func TestResponsesAssistantImageKeepsRole(t *testing.T) {
	ir := &RequestIR{Turns: []Turn{
		{Role: RoleAssistant, Blocks: []Block{
			{Kind: BlockText, Text: "look"},
			{Kind: BlockImage, ImageURL: "data:img"},
		}},
	}}
	out, err := EncodeResponsesRequest(ir, "up/model")
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	i := strings.Index(s, "input_image")
	if i < 0 {
		t.Fatalf("no image part in %s", s)
	}
	if !strings.Contains(s[max(0, i-120):i], `"role":"assistant"`) {
		t.Errorf("image part is not under an assistant role: %s", s)
	}
	if strings.Contains(s, `"role":"user"`) {
		t.Errorf("assistant image leaked as a user turn: %s", s)
	}
}

// The legacy shape is preserved: text-only turns still render as one
// plain string (joined with \n), never an array.
func TestChatContentTextOnlyStaysString(t *testing.T) {
	got := chatContentFromBlocks([]Block{
		{Kind: BlockText, Text: "one"},
		{Kind: BlockText, Text: "two"},
	})
	if s, ok := got.(string); !ok || s != "one\ntwo" {
		t.Fatalf("got %#v, want \"one\\ntwo\"", got)
	}
}

// Malformed or non-object tool_use.input must error, not be silently
// replaced with "{}" — inventing empty arguments executes a different
// tool call than the model asked for. Absent input stays "{}".
func TestArgumentsFromInputRejectsMalformed(t *testing.T) {
	for _, raw := range []string{`"a string"`, `[1,2]`, `42`, `{bad json`} {
		if got, err := argumentsFromInput([]byte(raw), "call_1"); err == nil {
			t.Errorf("input %s: got %q, want error (never invent {})", raw, got)
		}
	}
	for _, raw := range []string{"", "null"} {
		got, err := argumentsFromInput([]byte(raw), "call_1")
		if err != nil || got != "{}" {
			t.Errorf("input %q: got %q, %v; want {} nil", raw, got, err)
		}
	}
	got, err := argumentsFromInput([]byte(`{"x":1}`), "call_1")
	if err != nil || got != `{"x":1}` {
		t.Errorf("object input: got %q, %v", got, err)
	}
}
