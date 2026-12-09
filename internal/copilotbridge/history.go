package copilotbridge

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"
)

// Native history: CLI 1.0.116 and newer load a conversation into a fresh session
// (session.history.importConversation), so the model gets the caller's turns as
// real messages, tool calls and results included, as on a direct API call. The
// flattened transcript stays for an older CLI, for -p, and for a history the
// CLI's events cannot carry exactly.

// importedMessagePrefix marks the assistant messages the bridge imports. The CLI
// echoes every imported event to the client, and a model's own message never
// carries such an id, so the turn loop can tell the two apart.
const importedMessagePrefix = "ezllm-history-"

// NativeTurn is a request as the CLI's own events. History is imported into the
// session, then Final is sent as the user's message. Without a Final the request
// ended with tool results, and the model runs over the history, as the CLI's own
// tool loop does after a tool.
type NativeTurn struct {
	History []importEvent
	Final   *finalMessage
}

type importEvent struct {
	Type string         `json:"type"`
	Data map[string]any `json:"data"`
}

type finalMessage struct {
	Text        string
	Attachments []ImageAttachment
}

// historyBuilder collects the events message by message. Whatever the events
// cannot carry as the API would sets flat, and the request is flattened instead.
type historyBuilder struct {
	events  []importEvent
	open    map[string]bool // calls still waiting for their result
	toolUse bool            // the history holds a call or a result
	images  int             // user messages with images
	last    string
	replies int
	flat    bool
}

func (h *historyBuilder) user(text string, images []ImageAttachment) {
	// A call left unanswered, or an empty message: the API refuses both.
	if len(h.open) > 0 || (strings.TrimSpace(text) == "" && len(images) == 0) {
		h.flat = true
	}
	data := map[string]any{"content": text}
	if len(images) > 0 {
		data["attachments"] = images
		h.images++
	}
	h.events = append(h.events, importEvent{Type: "user.message", Data: data})
	h.last = "user"
}

func (h *historyBuilder) assistant(text string, calls []toolCallIn) {
	// Calls left unanswered, or a conversation that does not open with the user.
	if len(h.open) > 0 || h.last == "" {
		h.flat = true
	}
	if h.open == nil {
		h.open = map[string]bool{}
	}
	h.replies++
	data := map[string]any{"messageId": importedMessagePrefix + strconv.Itoa(h.replies), "content": text}
	requests := make([]map[string]any, 0, len(calls))
	starts := make([]importEvent, 0, len(calls))
	for _, tc := range calls {
		// Arguments stay as sent; anything but a JSON object would reach the
		// model as something other than what the client wrote.
		args := strings.TrimSpace(tc.Function.Arguments)
		if args == "" {
			args = "{}"
		}
		if tc.ID == "" || tc.Function.Name == "" || h.open[tc.ID] || !strings.HasPrefix(args, "{") || !json.Valid([]byte(args)) {
			h.flat = true
			continue
		}
		raw := json.RawMessage(args)
		requests = append(requests, map[string]any{"name": tc.Function.Name, "toolCallId": tc.ID, "arguments": raw})
		starts = append(starts, importEvent{Type: "tool.execution_start", Data: map[string]any{"toolCallId": tc.ID, "toolName": tc.Function.Name, "arguments": raw}})
		h.open[tc.ID] = true
		h.toolUse = true
	}
	if len(requests) > 0 {
		data["toolRequests"] = requests
	} else if strings.TrimSpace(text) == "" {
		h.flat = true // an empty reply, which the API refuses
	}
	h.events = append(h.events, importEvent{Type: "assistant.message", Data: data})
	h.events = append(h.events, starts...)
	h.last = "assistant"
}

func (h *historyBuilder) tool(id, text string) {
	if !h.open[id] {
		h.flat = true // a result for no call that is waiting
	}
	delete(h.open, id)
	h.toolUse = true
	h.events = append(h.events, importEvent{Type: "tool.execution_complete", Data: map[string]any{"toolCallId": id, "success": true, "result": map[string]any{"content": text}}})
	h.last = "tool"
}

// finish is the native form, or nil when the request must be flattened. A tool
// history needs declared tools (the API refuses tool blocks without them), and a
// reply prefilled with an assistant message has no event. Images go only with
// the final message, as they do today: whether the CLI keeps an imported
// message's attachments is unmeasured, and losing one would be silent.
func (h *historyBuilder) finish(tools bool) *NativeTurn {
	if h.flat || len(h.open) > 0 || (h.toolUse && !tools) {
		return nil
	}
	switch h.last {
	case "user":
		last := h.events[len(h.events)-1]
		images, _ := last.Data["attachments"].([]ImageAttachment)
		if h.images > 0 && (h.images > 1 || len(images) == 0) {
			return nil
		}
		text, _ := last.Data["content"].(string)
		return &NativeTurn{History: h.events[:len(h.events)-1], Final: &finalMessage{Text: text, Attachments: images}}
	case "tool":
		if h.images > 0 {
			return nil
		}
		return &NativeTurn{History: h.events}
	}
	return nil
}

// canImport reports whether the CLI has session.history.importConversation. It
// asks once per child and with no session: a CLI without the method answers
// "Unhandled method" (-32601, CLI 1.0.114), one with it "Session not found"
// (CLI 1.0.123). Nothing is created and nothing is billed.
func (c *rpcConn) canImport() bool {
	if !c.importChecked {
		c.importChecked = true
		err := c.call("session.history.importConversation", map[string]any{"sessionId": "", "events": []any{}}, nil)
		var re *rpcError
		c.importOK = err == nil || (errors.As(err, &re) && re.Code != -32601)
	}
	return c.importOK
}

// openSession creates the turn's session. An imported turn loads its history
// first. If the CLI refuses that history nothing has been billed, so the session
// is deleted and the turn runs flattened in a new one.
func (c *rpcConn) openSession(turn *ChannelTurn) (string, error) {
	id, err := c.createSession(*turn)
	if err != nil || !turn.imported || len(turn.Native.History) == 0 {
		return id, err
	}
	start := time.Now()
	err = c.call("session.history.importConversation", map[string]any{"sessionId": id, "events": turn.Native.History}, nil)
	// The CLI echoes every imported event before it answers. None of them is
	// the model's, so none may be read as the reply.
	c.queue = nil
	if err == nil {
		if c.observe != nil {
			c.observe("history_import", time.Since(start))
		}
		return id, nil
	}
	if c.observe != nil {
		c.observe("history_import_refused", time.Since(start))
	}
	if !c.deleteSession(id) {
		c.tainted = true // a session may be left behind: this child is not reused
	}
	turn.imported = false
	return c.createSession(*turn)
}

func (c *rpcConn) createSession(turn ChannelTurn) (string, error) {
	var created struct {
		SessionID string `json:"sessionId"`
	}
	if err := c.call("session.create", c.createParams(turn), &created); err != nil {
		return "", classifyCreate(err)
	}
	if created.SessionID == "" || (c.strict && c.retired[created.SessionID]) {
		return "", errors.New("copilot-bridge: empty or reused session id")
	}
	c.session = created.SessionID
	return created.SessionID, nil
}
