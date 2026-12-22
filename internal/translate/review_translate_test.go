package translate

import (
	"encoding/json"
	"strings"
	"testing"
)

const toolTurn = `{"model":"m","max_tokens":1,"messages":[
 {"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"read","input":{"id":1311768467294899695}},{"type":"tool_use","id":"t2","name":"ls"}]},
 {"role":"user","content":[
  {"type":"tool_result","tool_use_id":"t1","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"QUJD"}}]},
  {"type":"tool_result","tool_use_id":"t2","content":"a.txt"},
  {"type":"document","title":"plan.pdf","source":{"type":"base64","media_type":"application/pdf","data":"QUJD"}}]}]}`

// Claude Code reads a screenshot through a tool. On a translated hop the
// picture follows the tool answers; it used to vanish.
func TestToolResultPicturesSurviveTranslation(t *testing.T) {
	for name, conv := range map[string]func([]byte, string) ([]byte, error){"chat": Request, "responses": AnthropicToResponses} {
		out, err := conv([]byte(toolTurn), "up")
		if err != nil {
			t.Fatal(err)
		}
		got := string(out)
		pic, last := strings.Index(got, "data:image/png;base64,QUJD"), strings.Index(got, "a.txt")
		if pic < 0 || last < 0 || pic < last {
			t.Errorf("%s: the picture must follow every tool answer: %s", name, got)
		}
		if !strings.Contains(got, "plan.pdf was attached here") {
			t.Errorf("%s: the document vanished without a word: %s", name, got)
		}
		if !strings.Contains(got, `1311768467294899695`) {
			t.Errorf("%s: a long id was rounded: %s", name, got)
		}
		if strings.Contains(got, `"arguments":"null"`) {
			t.Errorf("%s: a call without input became null: %s", name, got)
		}
		if name == "responses" && !strings.Contains(got, `"max_output_tokens":16`) {
			t.Errorf("max_tokens 1 is below the Responses floor: %s", got)
		}
	}
}

func TestLongNumbersInToolArgumentsStayExact(t *testing.T) {
	v, err := argumentsObject(`{"id":1311768467294899695}`, "c")
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := json.Marshal(v); string(b) != `{"id":1311768467294899695}` {
		t.Errorf("strict: %s", b)
	}
	if b, _ := json.Marshal(parseToolArguments(`{"id":1311768467294899695}`)); string(b) != `{"id":1311768467294899695}` {
		t.Errorf("legacy: %s", b)
	}
	if _, err := argumentsObject(`{"a":1} x`, "c"); err == nil {
		t.Error("trailing text accepted")
	}
}

// What chat allows and the Messages wire refuses is fitted, not sent to fail.
func TestMessagesRequestFitsTheWire(t *testing.T) {
	enc := func(body, model string) map[string]any {
		ir, err := DecodeChatRequest([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		out, err := EncodeMessagesRequest(ir, model)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		_ = json.Unmarshal(out, &m)
		return m
	}
	m := enc(`{"messages":[{"role":"system","content":"Say hi"}],"temperature":1.7,"top_p":0.9}`, "claude-sonnet-4-5")
	msgs, _ := m["messages"].([]any)
	if len(msgs) != 1 || msgs[0].(map[string]any)["role"] != "user" || m["system"] != nil {
		t.Errorf("a system-only request needs a user message: %v", m)
	}
	if m["temperature"] != 1.0 {
		t.Errorf("temperature %v, want the wire's maximum of 1", m["temperature"])
	}
}
