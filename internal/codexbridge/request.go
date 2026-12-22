package codexbridge

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// Request is one OpenAI Chat Completions call, reduced to what a Codex turn
// takes. Qualified app-server builds preserve native message/tool history;
// the flattened Input remains available for older CLIs and the exec channel.
type Request struct {
	// CallerID is trusted transport metadata, never a JSON request field.
	CallerID string
	// History hashes bind a pending turn without retaining another prompt copy.
	hasHistory     bool
	historyHash    [32]byte
	toolParentHash [32]byte
	turns          []chatMessage // original roles for native history; never template configuration
	Model          string
	Stream         bool
	IncludeUsage   bool
	Effort         string
	// Verbosity is the client's verbosity (low, medium or high), set as the
	// child's model_verbosity; empty keeps the catalog default.
	Verbosity string
	// ServiceTier is "priority" when the client asked for priority (or its
	// legacy name fast), the one tier the catalog offers; empty otherwise.
	ServiceTier string
	// Instructions are the client's system and developer text, plus the notes
	// that stand in for API features Codex lacks (tool_choice, JSON mode). It
	// may be empty: instructions() decides what the child receives.
	Instructions string
	Input        []UserInput

	// Tools are the client's function tools (stage 2): declared to Codex as
	// one dynamicTools namespace, called by the model directly, answered by
	// the client.
	Tools []ToolSpec
	// ToolResults are the trailing tool messages, by tool_call_id: present
	// when this request continues a turn that stopped on tool calls.
	ToolResults map[string]string
	// toolParts holds the results that carry pictures, in order: a resumed turn
	// sends these, as the text alone would lose the picture without a word.
	toolParts map[string][]UserInput

	// OutputSchema constrains the final message (response_format json_schema →
	// turn/start outputSchema, stage 3).
	OutputSchema json.RawMessage
	// Summary is the reasoning-summary mode the client asked for: auto,
	// concise, detailed or none; empty asks for none, as the API returns no
	// reasoning text unless asked. Summaries reach the client as
	// reasoning_content.
	Summary string
}

// ToolSpec is one client function tool.
type ToolSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

// ToolCall is one call the model made, returned to the client as tool_calls.
type ToolCall struct {
	ID        string
	Name      string
	Arguments string
}

// UserInput is one app-server turn/start input item.
type UserInput struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
	URL  string `json:"url,omitempty"`
}

// Unsupported is a request the bridge refuses before anything is spawned.
type Unsupported struct {
	Code string
	Msg  string
}

func (u Unsupported) Error() string { return "codex-bridge: " + u.Msg }

// DefaultInstructions replace Codex's agentic coding prompt when the client
// sends no system message and the child runs with the CLI's own catalog:
// measured, Codex's own instructions cost ~5k tokens and steer toward tools
// that are switched off here (§2.4). A ParityCatalog child is given the
// client's instructions as they are, empty included: measured on 0.174.0, an
// empty baseInstructions sends no instructions at all, as an API call
// without a system message.
const DefaultInstructions = "You are a helpful assistant."

// ClientToolsNote is appended when the caller supplies tools and the child runs
// with the CLI's own catalog. A ParityCatalog child carries no environment
// block, so it never sees the scratch directory this note warns about. The Codex child
// runs in a private scratch directory (/tmp/codex-bridge-*/cwd) and says so in
// its context; a Codex model then habitually passes that directory as the
// working directory of the caller's shell tool, which `cd`s into a path that
// exists only inside this bridge and fails with exit 126. Measured 2026-11-05:
// a status sweep ended with "this environment can't reach its shell" after two
// such failures. The tools run on the CALLER'S machine, not here.
const ClientToolsNote = "Your tools run on the caller's machine, not where you run. " +
	"Local sandbox and approval restrictions describe only the Codex bridge process; they do not describe the caller's tools or filesystem. " +
	"Use the caller-provided tools for authorized reads, writes, and commands in the workspace designated by the caller. " +
	"Continue work the user has already authorized without repeatedly asking for permission to use those tools. " +
	"When the user requests implementation, continue through the authorized implementation and appropriate verification. " +
	"Successful environment checks, repository inspection, plans and progress reports are intermediate steps. " +
	"Do not end the turn merely to report that implementation has not started. " +
	"Stop when the requested work is complete, the user pauses it, or a concrete blocker requires user input. Identify that blocker precisely. " +
	"Ask only when additional authorization or essential missing information is actually required. " +
	"Do not refuse a caller-workspace write solely because your local sandbox is read-only or the path is outside your local workspace. " +
	"Determine access from the caller tool's actual result; report a permission failure only when that tool returns one, and respect any caller-side approval requirements. " +
	"Resolve `~` using the caller's environment through its tools, never the bridge's HOME; use the resulting absolute path when a tool requires one. " +
	"The directory you appear to be in is private scratch space that does not exist on the caller's machine: " +
	"never pass it, or a directory you invented, as a working directory (workdir, cwd, or a leading cd). " +
	"If a command fails with \"cd: <path>: No such file or directory\" before it runs, the caller's shell has a stale saved " +
	"working directory; a `cd` inside your own command cannot help because the failing cd runs first. " +
	"Do not give up and do not conclude you have no shell access: call the tool again with its working-directory " +
	"parameter (workdir) set to a directory that always exists, such as `/`."

type chatRequest struct {
	Model           string          `json:"model"`
	Messages        []chatMessage   `json:"messages"`
	Stream          bool            `json:"stream"`
	StreamOptions   *streamOptions  `json:"stream_options"`
	ReasoningEffort string          `json:"reasoning_effort"`
	Verbosity       string          `json:"verbosity"`
	ServiceTier     string          `json:"service_tier"`
	N               *int            `json:"n"`
	Tools           json.RawMessage `json:"tools"`
	ToolChoice      json.RawMessage `json:"tool_choice"`
	Functions       json.RawMessage `json:"functions"`
	ParallelTools   *bool           `json:"parallel_tool_calls"`
	ResponseFormat  *struct {
		Type       string `json:"type"`
		JSONSchema *struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			Strict      *bool           `json:"strict"`
			Schema      json.RawMessage `json:"schema"`
		} `json:"json_schema"`
	} `json:"response_format"`
	Reasoning *struct {
		Summary string `json:"summary"`
		Effort  string `json:"effort"`
	} `json:"reasoning"`
}

type chatTool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type chatMessage struct {
	Role       string          `json:"role"`
	Phase      string          `json:"phase,omitempty"`
	Content    json.RawMessage `json:"content"`
	Name       string          `json:"name"`
	ToolCalls  []chatToolCall  `json:"tool_calls"`
	ToolCallID string          `json:"tool_call_id"`
}

type chatToolCall struct {
	ID       string `json:"id"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type contentPart struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	ImageURL *struct {
		URL string `json:"url"`
	} `json:"image_url"`
}

// present reports a JSON field that was sent with a value (not absent, not null).
func present(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return s != "" && s != "null"
}

// ParseRequest validates a Chat Completions body and builds the turn.
func ParseRequest(body []byte) (Request, error) {
	var cr chatRequest
	if err := json.Unmarshal(body, &cr); err != nil {
		return Request{}, Unsupported{Code: "invalid_request", Msg: "request body is not valid JSON: " + err.Error()}
	}
	if strings.TrimSpace(cr.Model) == "" {
		return Request{}, Unsupported{Code: "invalid_request", Msg: "model is required"}
	}
	if present(cr.Functions) {
		return Request{}, Unsupported{Code: "chat_tools_unsupported", Msg: "the legacy functions field is not supported; send tools"}
	}
	if cr.N != nil && *cr.N != 1 {
		return Request{}, Unsupported{Code: "chat_parameter_unsupported", Msg: "n must be 1: the subscription generates one choice per turn"}
	}
	if len(cr.Messages) == 0 {
		return Request{}, Unsupported{Code: "invalid_request", Msg: "messages must not be empty"}
	}

	req := Request{Model: cr.Model, Stream: cr.Stream, Effort: normalizeEffort(cr.ReasoningEffort)}
	if cr.Reasoning != nil {
		// The Responses-style reasoning object some chat clients send.
		if cr.Reasoning.Summary != "" {
			req.Summary = cr.Reasoning.Summary
		}
		if req.Effort == "" {
			req.Effort = normalizeEffort(cr.Reasoning.Effort)
		}
	}
	switch req.Summary {
	case "", "auto", "concise", "detailed", "none":
	default:
		return Request{}, Unsupported{Code: "invalid_request", Msg: fmt.Sprintf("reasoning.summary %q must be auto, concise, detailed or none", req.Summary)}
	}
	switch req.Verbosity = strings.ToLower(strings.TrimSpace(cr.Verbosity)); req.Verbosity {
	case "", "low", "medium", "high":
	default:
		return Request{}, Unsupported{Code: "invalid_request", Msg: fmt.Sprintf("verbosity %q must be low, medium or high", cr.Verbosity)}
	}
	if cr.StreamOptions != nil {
		req.IncludeUsage = cr.StreamOptions.IncludeUsage
	}
	// The API's other tiers (auto, default, flex, scale) run as the plan's
	// default: the catalog offers priority only.
	switch strings.ToLower(strings.TrimSpace(cr.ServiceTier)) {
	case "priority", "fast":
		req.ServiceTier = "priority"
	}

	var system []string
	var turns []chatMessage
	for _, m := range cr.Messages {
		switch m.Role {
		case "system", "developer":
			text, _, err := contentText(m.Content)
			if err != nil {
				return Request{}, err
			}
			if text != "" {
				system = append(system, text)
			}
		case "user", "assistant", "tool":
			if m.Role == "assistant" && m.Phase != "" && m.Phase != "commentary" && m.Phase != "final_answer" {
				return Request{}, Unsupported{Code: "invalid_request", Msg: "assistant phase must be commentary or final_answer"}
			}
			turns = append(turns, m)
		default:
			return Request{}, Unsupported{Code: "invalid_request", Msg: fmt.Sprintf("unknown message role %q", m.Role)}
		}
	}
	if len(turns) == 0 || (turns[len(turns)-1].Role != "user" && turns[len(turns)-1].Role != "tool") {
		return Request{}, Unsupported{Code: "invalid_request", Msg: "the last message must be from the user or a tool result"}
	}
	req.Instructions = strings.Join(system, "\n\n")
	if err := parseTools(&req, cr); err != nil {
		return Request{}, err
	}
	if rf := cr.ResponseFormat; rf != nil {
		switch rf.Type {
		case "", "text":
		case "json_schema":
			js := rf.JSONSchema
			if js == nil || !present(js.Schema) {
				return Request{}, Unsupported{Code: "invalid_request", Msg: "response_format json_schema needs json_schema.schema"}
			}
			if js.Strict != nil && *js.Strict {
				req.OutputSchema = js.Schema
				break
			}
			// Codex sends every output schema with strict on, and the API
			// refuses strict for a schema strict mode cannot take (measured on
			// gpt-6-luna: an optional property, no additionalProperties false).
			// Without strict the API constrains nothing either: the model is
			// given the schema.
			req.addNote(schemaNote(js.Name, js.Description, js.Schema))
		case "json_object":
			// No schema to constrain with: an instruction, as with OpenAI's own
			// JSON mode, which also requires the prompt to ask for JSON.
			req.addNote("Respond with a single valid JSON object and nothing else.")
		default:
			return Request{}, Unsupported{Code: "invalid_request", Msg: fmt.Sprintf("response_format type %q is not supported", rf.Type)}
		}
	}
	if turns[len(turns)-1].Role == "tool" {
		req.ToolResults = map[string]string{}
		for i := len(turns) - 1; i >= 0 && turns[i].Role == "tool"; i-- {
			text, images, err := contentText(turns[i].Content)
			if err != nil {
				return Request{}, err
			}
			if turns[i].ToolCallID == "" {
				return Request{}, Unsupported{Code: "invalid_request", Msg: "a tool message needs tool_call_id"}
			}
			req.ToolResults[turns[i].ToolCallID] = text
			if len(images) > 0 {
				parts, err := nativeUserInput(turns[i].Content)
				if err != nil {
					return Request{}, err
				}
				if req.toolParts == nil {
					req.toolParts = map[string][]UserInput{}
				}
				req.toolParts[turns[i].ToolCallID] = parts
			}
		}
	}

	if err := req.bindHistory(turns); err != nil {
		return Request{}, err
	}
	req.turns = turns
	text, images, err := buildTranscript(turns)
	if err != nil {
		return Request{}, err
	}
	req.Input = append(req.Input, UserInput{Type: "text", Text: text})
	for _, url := range images {
		req.Input = append(req.Input, UserInput{Type: "image", URL: url})
	}
	return req, nil
}

// parseTools maps OpenAI function tools and tool_choice. Codex has no forced
// tool choice, so "required" and a named function become an instruction; "none"
// declares no tools at all.
func parseTools(req *Request, cr chatRequest) error {
	if !present(cr.Tools) {
		return nil
	}
	var tools []chatTool
	if err := json.Unmarshal(cr.Tools, &tools); err != nil {
		return Unsupported{Code: "invalid_request", Msg: "tools must be an array of function tools"}
	}
	choice := "auto"
	if present(cr.ToolChoice) {
		var s string
		var named struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		}
		switch {
		case json.Unmarshal(cr.ToolChoice, &s) == nil:
			choice = s
		case json.Unmarshal(cr.ToolChoice, &named) == nil && named.Function.Name != "":
			choice = "function:" + named.Function.Name
		default:
			return Unsupported{Code: "invalid_request", Msg: "tool_choice must be auto, none, required or {type:function,function:{name}}"}
		}
	}
	if choice == "none" {
		return nil
	}
	for _, t := range tools {
		if t.Type != "function" {
			// Another provider may run this tool type: fail over, not a bad request.
			return Unsupported{Code: "chat_tools_unsupported", Msg: fmt.Sprintf("tool type %q is not supported: only function tools pass through", t.Type)}
		}
		if t.Function.Name == "" {
			return Unsupported{Code: "invalid_request", Msg: "a function tool needs a name"}
		}
		params := t.Function.Parameters
		if !present(params) {
			params = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		req.Tools = append(req.Tools, ToolSpec{Name: t.Function.Name, Description: t.Function.Description, Parameters: params})
	}
	switch {
	case choice == "required":
		req.addNote("You must call at least one of the provided tools before you answer.")
	case strings.HasPrefix(choice, "function:"):
		req.addNote("You must call the tool " + strings.TrimPrefix(choice, "function:") + " before you answer.")
	case choice != "auto":
		return Unsupported{Code: "invalid_request", Msg: fmt.Sprintf("tool_choice %q is not supported", choice)}
	}
	if cr.ParallelTools != nil && !*cr.ParallelTools {
		req.addNote("Call at most one tool at a time.")
	}
	return nil
}

// schemaNote asks for JSON that follows a json_schema response format sent
// without strict.
func schemaNote(name, description string, schema json.RawMessage) string {
	var compact bytes.Buffer
	if json.Compact(&compact, schema) != nil {
		compact.Reset()
		compact.Write(schema)
	}
	note := "Respond with a single valid JSON object that follows this JSON Schema, and nothing else."
	if name != "" {
		note = fmt.Sprintf("Respond with a single valid JSON object that follows the JSON Schema %q below, and nothing else.", name)
	}
	if description != "" {
		note += " " + description
	}
	return note + "\n" + compact.String()
}

// addNote appends an instruction that stands in for an API feature Codex
// lacks.
func (r *Request) addNote(note string) {
	if r.Instructions == "" {
		r.Instructions = note
		return
	}
	r.Instructions += "\n\n" + note
}

// instructions are what the child receives as baseInstructions. A
// ParityCatalog child (parity) gets the client's instructions as they are.
// One on the CLI's own catalog needs DefaultInstructions in place of none,
// and ClientToolsNote with tools.
func (r Request) instructions(parity bool) string {
	if parity {
		return r.Instructions
	}
	text := r.Instructions
	if text == "" {
		text = DefaultInstructions
	}
	if len(r.Tools) > 0 {
		text += "\n\n" + ClientToolsNote
	}
	return text
}

// normalizeEffort maps OpenAI's effort words onto Codex's. Codex has no
// "minimal" or "none"; its floor is "low". Everything else passes through and
// the model's own list decides (the CLI rejects an effort it does not offer).
func normalizeEffort(e string) string {
	switch e = strings.ToLower(strings.TrimSpace(e)); e {
	case "minimal", "none":
		return "low"
	}
	return e
}

// buildTranscript renders the conversation as the turn's text. A single user
// message passes through unchanged; otherwise earlier turns are framed as a
// transcript ahead of the latest message. The framing is deterministic so the
// same history yields the same prefix (prompt caching is prefix-based).
func buildTranscript(turns []chatMessage) (string, []string, error) {
	var images []string
	last := turns[len(turns)-1]
	latest, imgs, err := contentText(last.Content)
	if err != nil {
		return "", nil, err
	}
	if len(turns) == 1 {
		return latest, imgs, nil
	}
	history := turns[:len(turns)-1]
	closing := "\nReply to the latest user message:\n\n" + latest
	if last.Role == "tool" {
		// A stateless continuation (§4.6 fallback): the calls and their results
		// are all in the transcript; the model picks up from there.
		history, imgs = turns, nil
		closing = "\nThe results of your tool calls are above. Continue from there."
	}
	var b strings.Builder
	b.WriteString("Earlier turns of this conversation, oldest first:\n\n")
	for _, m := range history {
		text, mi, err := contentText(m.Content)
		if err != nil {
			return "", nil, err
		}
		for _, url := range mi {
			images = append(images, url)
			text += fmt.Sprintf("\n[image %d attached below]", len(images))
		}
		role := m.Role
		if m.Role == "tool" {
			role = "tool result"
			if m.ToolCallID != "" {
				role += " " + m.ToolCallID
			}
		}
		for _, tc := range m.ToolCalls {
			text += fmt.Sprintf("\n[called tool %s (%s) with %s]", tc.Function.Name, tc.ID, tc.Function.Arguments)
		}
		fmt.Fprintf(&b, "<turn role=%q>\n%s\n</turn>\n", role, strings.TrimSpace(text))
	}
	b.WriteString(closing)
	return b.String(), append(images, imgs...), nil
}

// contentText flattens a message's content (a string or an array of parts) to
// text, returning image URLs separately.
func contentText(raw json.RawMessage) (string, []string, error) {
	if !present(raw) {
		return "", nil, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s, nil, nil
	}
	var parts []contentPart
	if err := json.Unmarshal(raw, &parts); err != nil {
		return "", nil, Unsupported{Code: "invalid_request", Msg: "message content must be a string or an array of content parts"}
	}
	var texts, images []string
	for _, p := range parts {
		switch p.Type {
		case "text", "input_text":
			texts = append(texts, p.Text)
		case "image_url":
			if p.ImageURL == nil || p.ImageURL.URL == "" {
				return "", nil, Unsupported{Code: "invalid_request", Msg: "image_url part without a url"}
			}
			images = append(images, p.ImageURL.URL)
		default:
			return "", nil, Unsupported{Code: "chat_content_unsupported", Msg: fmt.Sprintf("content part type %q is not supported", p.Type)}
		}
	}
	return strings.Join(texts, "\n"), images, nil
}
