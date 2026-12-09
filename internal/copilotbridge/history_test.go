package copilotbridge

import (
	"encoding/json"
	"strings"
	"testing"
)

// nativeTurnFor is the turn bridge.go builds for body.
func nativeTurnFor(t *testing.T, body string) ChannelTurn {
	t.Helper()
	req, err := ParseRequest([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	return ChannelTurn{Model: req.Model, System: req.System, Prompt: req.Transcript, Tools: req.Tools, Choice: req.Choice, Attachments: req.Attachments, Native: req.Native}
}

func eventTypes(h []importEvent) string {
	types := make([]string, len(h))
	for i, e := range h {
		types[i] = e.Type
	}
	return strings.Join(types, " ")
}

const (
	toolDecl    = `"tools":[{"type":"function","function":{"name":"get_weather","parameters":{"type":"object","properties":{"city":{"type":"string"}}}}}]`
	toolHistory = `{"role":"user","content":"Weather in Paris and Rome?"},` +
		`{"role":"assistant","content":"Checking both.","tool_calls":[` +
		`{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Paris\",\"n\":12345678901234567890}"}},` +
		`{"id":"call_2","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Rome\"}"}}]},` +
		`{"role":"tool","tool_call_id":"call_1","content":"18 C"},` +
		`{"role":"tool","tool_call_id":"call_2","content":"21 C"}`
)

func TestHistoryBecomesTheCLIsOwnEvents(t *testing.T) {
	// The last user message is sent, not imported.
	req, err := ParseRequest([]byte(`{"model":"m","messages":[{"role":"system","content":"S"},{"role":"user","content":"first"},{"role":"assistant","content":"one"},{"role":"user","content":"second"}]}`))
	if err != nil || req.Native == nil || req.Native.Final == nil || req.Native.Final.Text != "second" || eventTypes(req.Native.History) != "user.message assistant.message" {
		t.Fatalf("multi-turn: %+v (%v)", req.Native, err)
	}
	if id, _ := req.Native.History[1].Data["messageId"].(string); !strings.HasPrefix(id, importedMessagePrefix) {
		t.Errorf("an imported reply must carry the marked id the turn loop skips: %q", id)
	}
	// Ending with tool results: everything is imported and nothing is sent.
	req, err = ParseRequest([]byte(`{"model":"m",` + toolDecl + `,"messages":[` + toolHistory + `]}`))
	if err != nil || req.Native == nil || req.Native.Final != nil {
		t.Fatalf("tool results: %+v (%v)", req.Native, err)
	}
	want := "user.message assistant.message tool.execution_start tool.execution_start tool.execution_complete tool.execution_complete"
	if got := eventTypes(req.Native.History); got != want {
		t.Fatalf("events = %s\nwant %s", got, want)
	}
	b, _ := json.Marshal(req.Native.History[1])
	if !strings.Contains(string(b), `"arguments":{"city":"Paris","n":12345678901234567890}`) || !strings.Contains(string(b), `"content":"Checking both."`) {
		t.Errorf("a call must reach the model as the client wrote it: %s", b)
	}
	b, _ = json.Marshal(req.Native.History[4])
	if string(b) != `{"type":"tool.execution_complete","data":{"result":{"content":"18 C"},"success":true,"toolCallId":"call_1"}}` {
		t.Errorf("result = %s", b)
	}
	// One message alone is sent as written, with nothing imported.
	req, _ = ParseRequest([]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`))
	if req.Native == nil || len(req.Native.History) != 0 || req.Native.Final.Text != "hi" {
		t.Fatalf("single message: %+v", req.Native)
	}
}

// What the events cannot carry as the API would is flattened, as before.
func TestHistoryTheEventsCannotCarryIsFlattened(t *testing.T) {
	img := `{"type":"image_url","image_url":{"url":"` + imageFixture(t, false) + `"}}`
	cases := map[string]string{
		"tool history, no tools":    `{"model":"m","messages":[` + toolHistory + `]}`,
		"tool history, choice none": `{"model":"m",` + toolDecl + `,"tool_choice":"none","messages":[` + toolHistory + `]}`,
		"call left unanswered": `{"model":"m",` + toolDecl + `,"messages":[{"role":"user","content":"a"},` +
			`{"role":"assistant","content":"","tool_calls":[{"id":"c","type":"function","function":{"name":"get_weather","arguments":"{}"}}]},{"role":"user","content":"b"}]}`,
		"result for no call": `{"model":"m",` + toolDecl + `,"messages":[{"role":"user","content":"a"},{"role":"tool","tool_call_id":"x","content":"r"}]}`,
		"arguments not an object": `{"model":"m",` + toolDecl + `,"messages":[{"role":"user","content":"a"},` +
			`{"role":"assistant","content":"","tool_calls":[{"id":"c","type":"function","function":{"name":"get_weather","arguments":"[1]"}}]},{"role":"tool","tool_call_id":"c","content":"r"}]}`,
		"ends with a prefill":      `{"model":"m","messages":[{"role":"user","content":"a"},{"role":"assistant","content":"The answer is"}]}`,
		"opens with a reply":       `{"model":"m","messages":[{"role":"assistant","content":"hello"},{"role":"user","content":"a"}]}`,
		"empty message":            `{"model":"m","messages":[{"role":"user","content":" "},{"role":"assistant","content":"x"},{"role":"user","content":"a"}]}`,
		"empty reply":              `{"model":"m","messages":[{"role":"user","content":"a"},{"role":"assistant","content":""},{"role":"user","content":"b"}]}`,
		"image in an earlier turn": `{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"see"},` + img + `]},{"role":"assistant","content":"ok"},{"role":"user","content":"and?"}]}`,
	}
	for name, body := range cases {
		req, err := ParseRequest([]byte(body))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if req.Native != nil {
			t.Errorf("%s: imported %s, want the flattened transcript", name, eventTypes(req.Native.History))
		}
		if req.Transcript == "" {
			t.Errorf("%s: no transcript to fall back on", name)
		}
	}
	// An image in the final message goes with it, without the transcript's marker.
	req, err := ParseRequest([]byte(`{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"what is this?"},` + img + `]}]}`))
	if err != nil || req.Native == nil || req.Native.Final.Text != "what is this?" || len(req.Native.Final.Attachments) != 1 {
		t.Fatalf("final image: %+v (%v)", req.Native, err)
	}
}

func createdSystem(t *testing.T, f *fakeCLI) string {
	t.Helper()
	var create struct {
		SystemMessage struct {
			Content string `json:"content"`
		} `json:"systemMessage"`
	}
	if err := json.Unmarshal(f.params["session.create"], &create); err != nil {
		t.Fatal(err)
	}
	return create.SystemMessage.Content
}

func (f *fakeCLI) count(m string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == m {
			n++
		}
	}
	return n
}

// The import echoes the history back, a tool call included, before it answers.
// None of it is the reply: the turn reads only what the model says after.
func TestNativeTurnImportsTheHistoryAndSendsTheLastMessage(t *testing.T) {
	turn := nativeTurnFor(t, `{"model":"m","messages":[{"role":"system","content":"Be brief."},`+toolHistory+`,{"role":"assistant","content":"Paris 18 C, Rome 21 C."},{"role":"user","content":"Warmer?"}],`+toolDecl+`}`)
	f := &fakeCLI{canImport: true, events: []string{`{"type":"assistant.message","data":{"content":"Rome."}}`, evIdle}}
	res, err := f.drive(t, turn, nil)
	if err != nil || res.Text != "Rome." || len(res.ToolCalls) != 0 {
		t.Fatalf("res = %+v, err = %v: an echoed call was read as the reply", res, err)
	}
	var send struct{ Prompt string }
	if err := json.Unmarshal(f.params["session.send"], &send); err != nil || send.Prompt != "Warmer?" {
		t.Errorf("session.send = %s: the message goes as written, with no transcript", f.params["session.send"])
	}
	if got := createdSystem(t, f); got != "Be brief." {
		t.Errorf("system = %q: a native turn carries no note on reading a transcript", got)
	}
	var imported struct{ Events []importEvent }
	json.Unmarshal(f.params["session.history.importConversation"], &imported)
	if len(imported.Events) != 7 || f.count("session.history.importConversation") != 2 {
		t.Errorf("import calls %d (a probe, then the history), events %d", f.count("session.history.importConversation"), len(imported.Events))
	}
}

// An echo can arrive after the import answers: it is still not the reply.
func TestALateEchoIsNotTheReply(t *testing.T) {
	turn := nativeTurnFor(t, `{"model":"m",`+toolDecl+`,"messages":[`+toolHistory+`]}`)
	f := &fakeCLI{canImport: true, lateEcho: true, events: []string{`{"type":"assistant.message","data":{"content":"Rome is warmer."}}`, evIdle}}
	res, err := f.drive(t, turn, nil)
	if err != nil || res.Text != "Rome is warmer." || len(res.ToolCalls) != 0 {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
}

// Ending with tool results, the model runs over the imported history, as the
// CLI's own loop does after a tool: an empty batch, not a new user prompt.
func TestToolResultsRunOverTheImportedHistory(t *testing.T) {
	turn := nativeTurnFor(t, `{"model":"m",`+toolDecl+`,"messages":[`+toolHistory+`]}`)
	f := &fakeCLI{canImport: true, events: []string{`{"type":"assistant.message","data":{"content":"Rome."}}`, evIdle}}
	if _, err := f.drive(t, turn, nil); err != nil {
		t.Fatal(err)
	}
	if f.called("session.send") || string(f.params["session.sendMessages"]) != `{"messages":[],"sessionId":"s1"}` {
		t.Fatalf("send %v, sendMessages %s", f.called("session.send"), f.params["session.sendMessages"])
	}
}

// A CLI without the import (1.0.114) runs the transcript, note and all.
func TestACLIWithoutImportGetsTheTranscript(t *testing.T) {
	turn := nativeTurnFor(t, `{"model":"m","messages":[{"role":"system","content":"Be brief."},{"role":"user","content":"first"},{"role":"assistant","content":"one"},{"role":"user","content":"second"}]}`)
	f := &fakeCLI{events: []string{`{"type":"assistant.message","data":{"content":"x"}}`, evIdle}}
	if _, err := f.drive(t, turn, nil); err != nil {
		t.Fatal(err)
	}
	var send struct{ Prompt string }
	json.Unmarshal(f.params["session.send"], &send)
	if send.Prompt != turn.Prompt || !strings.HasPrefix(send.Prompt, "User: first") || !strings.Contains(createdSystem(t, f), plainNote) {
		t.Fatalf("prompt %q, system %q", send.Prompt, createdSystem(t, f))
	}
	if f.count("session.history.importConversation") != 1 {
		t.Errorf("only the probe may reach a CLI without the import")
	}
}

// A history the CLI refuses costs nothing: that session goes, and the turn runs
// as a transcript in a new one.
func TestARefusedImportFallsBackToTheTranscript(t *testing.T) {
	turn := nativeTurnFor(t, `{"model":"m","messages":[{"role":"user","content":"first"},{"role":"assistant","content":"one"},{"role":"user","content":"second"}]}`)
	f := &fakeCLI{canImport: true, importErr: "invalid event", events: []string{`{"type":"assistant.message","data":{"content":"x"}}`, evIdle}}
	res, err := f.drive(t, turn, nil)
	if err != nil || res.Text != "x" {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	var send struct{ Prompt string }
	json.Unmarshal(f.params["session.send"], &send)
	if f.count("session.create") != 2 || f.count("session.delete") < 1 || send.Prompt != turn.Prompt || !strings.Contains(createdSystem(t, f), plainNote) {
		t.Fatalf("creates %d, deletes %d, prompt %q", f.count("session.create"), f.count("session.delete"), send.Prompt)
	}
}

// A lone message needs no import: it runs natively on a CLI without one, with no
// probe, no transcript and no note.
func TestALoneMessageIsNativeOnAnyCLI(t *testing.T) {
	turn := nativeTurnFor(t, `{"model":"m","messages":[{"role":"system","content":"Be brief."},{"role":"user","content":"hi"}]}`)
	f := &fakeCLI{events: []string{`{"type":"assistant.message","data":{"content":"x"}}`, evIdle}}
	if _, err := f.drive(t, turn, nil); err != nil {
		t.Fatal(err)
	}
	var send struct{ Prompt string }
	json.Unmarshal(f.params["session.send"], &send)
	if send.Prompt != "hi" || createdSystem(t, f) != "Be brief." || f.called("session.history.importConversation") {
		t.Fatalf("prompt %q, system %q, import asked: %v", send.Prompt, createdSystem(t, f), f.called("session.history.importConversation"))
	}
}
