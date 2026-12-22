package copilotbridge

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Request is one OpenAI chat call reduced to what a `copilot` turn can carry: a
// system text, the conversation, the caller's tools, one model, one stream flag.
//
// The conversation comes two ways. Native holds it as real turns, for a CLI that
// can import history (history.go). Transcript flattens prior turns into a
// deterministic text (the agy rule, docs/design/antigravity-subscription-design.md
// §3) for an older CLI, for a history the import cannot carry, and for `-p`,
// which also has no system-prompt flag, so its Prompt carries the system text too.
type Request struct {
	Model string
	// Effort is the client's reasoning_effort, sent as the session's
	// inference.reasoningEffort (the -p fallback: --reasoning-effort).
	Effort string
	// ParallelTools is parallel_tool_calls, sent as
	// inference.allowMultipleToolCalls when the client set it.
	ParallelTools *bool
	// Verbosity is the client's verbosity (low, medium or high), sent as the
	// session's inference.verbosity; empty means the API's default, medium.
	Verbosity string
	// MaxOutputTokens is max_completion_tokens, or max_tokens without it; 0
	// when the client set neither. Only the channel can honour it.
	MaxOutputTokens int
	// ResponseFormat is a json_schema response_format in the SDK's shape, for
	// session.send; nil for text. Only the channel can honour it.
	ResponseFormat map[string]any
	// Native is the conversation as the CLI's import events; nil when only the
	// flattened Transcript can carry it.
	Native       *NativeTurn
	Stream       bool
	IncludeUsage bool
	// Prompt is system + transcript, for the `copilot -p` fallback.
	Prompt string
	// System and Transcript are the two halves separately, for the channel, which
	// has a real system message.
	System     string
	Transcript string
	// SystemLen and Turns are for the operator log only: they make an
	// unexpectedly huge flattened prompt explainable after the fact.
	SystemLen int
	Turns     int
	// Tools are the caller's functions (channel.go).
	Tools       []toolDef
	Choice      toolChoice
	Attachments []ImageAttachment
}

// Unsupported is a request the bridge refuses before anything is spawned.
type Unsupported struct {
	Code string
	Msg  string
}

func (u Unsupported) Error() string { return "copilot-bridge: " + u.Msg }

type chatRequest struct {
	Model               string          `json:"model"`
	Messages            []chatMessage   `json:"messages"`
	Stream              bool            `json:"stream"`
	StreamOptions       *streamOptions  `json:"stream_options"`
	Tools               json.RawMessage `json:"tools"`
	ToolChoice          json.RawMessage `json:"tool_choice"`
	Functions           json.RawMessage `json:"functions"`
	MaxTokens           json.RawMessage `json:"max_tokens"`
	MaxCompletionTokens json.RawMessage `json:"max_completion_tokens"`
	ResponseFormat      *formatIn       `json:"response_format"`
	N                   *int            `json:"n"`
	ReasoningEffort     string          `json:"reasoning_effort"`
	Reasoning           *struct {
		Effort string `json:"effort"`
	} `json:"reasoning"`
	ParallelToolCalls *bool  `json:"parallel_tool_calls"`
	Verbosity         string `json:"verbosity"`
}

// effortLevels are the reasoning efforts the CLI takes (copilot
// --reasoning-effort); which ones a model supports is the model's to decide.
var effortLevels = map[string]bool{"none": true, "minimal": true, "low": true, "medium": true, "high": true, "xhigh": true, "max": true}

// apiDefaultEffort is the effort each Copilot Claude model runs at on the
// Messages API when a request sets none (platform docs, "Effort"). The CLI sends
// medium for every model instead (measured on CLI 1.0.114), a level below the
// API's high on Claude Sonnet 5.5, so the bridge sends these itself. A model's
// default behaves as no effort at all, so a model not listed is left to the CLI.
var apiDefaultEffort = map[string]string{
	"claude-haiku-5.5":  "medium",
	"claude-opus-5.5":   "medium",
	"claude-sonnet-5.5": "high",
}

// formatIn is response_format as the Chat Completions API takes it.
type formatIn struct {
	Type       string `json:"type"`
	JSONSchema *struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Schema      json.RawMessage `json:"schema"`
		Strict      *bool           `json:"strict"`
	} `json:"json_schema"`
}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type chatMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCalls  []toolCallIn    `json:"tool_calls"`
	ToolCallID string          `json:"tool_call_id"`
	Name       string          `json:"name"`
}

// ParseRequest validates and flattens. Every refusal is typed so the ledger's
// [cause] marker says what actually happened.
func ParseRequest(body []byte) (Request, error) {
	var in chatRequest
	if err := json.Unmarshal(body, &in); err != nil {
		return Request{}, Unsupported{Code: "invalid_request", Msg: "body is not a valid chat completion request"}
	}
	// Only function tools exist on this wire (tools.go).
	defs, err := parseTools(in.Tools)
	if err != nil {
		return Request{}, err
	}
	names := map[string]bool{}
	for _, d := range defs {
		names[d.Function.Name] = true
	}
	choice, err := parseToolChoice(in.ToolChoice, names)
	if err != nil {
		return Request{}, err
	}
	if choice.None {
		defs = nil // the caller forbade calls this turn
	}
	if choice.Required || choice.Name != "" {
		return Request{}, Unsupported{Code: "chat_tools_unsupported", Msg: "forced tool choices are not supported on this Copilot hop"}
	}
	limit, err := outputLimit(in.MaxCompletionTokens, in.MaxTokens)
	if err != nil {
		return Request{}, err
	}
	if len(in.Functions) > 0 && string(in.Functions) != "null" && string(in.Functions) != "[]" {
		return Request{}, Unsupported{Code: "chat_tools_unsupported",
			Msg: "legacy function calling is not supported on this Copilot hop"}
	}
	if in.N != nil && *in.N > 1 {
		return Request{}, Unsupported{Code: "chat_parameter_unsupported", Msg: "n > 1 is not supported on this Copilot hop"}
	}
	format, err := responseFormat(in.ResponseFormat)
	if err != nil {
		return Request{}, err
	}
	if format != nil && ignoresSchema(in.Model) {
		return Request{}, Unsupported{Code: "chat_parameter_unsupported", Msg: "response_format json_schema is not supported for " + strings.TrimSpace(in.Model) + " on this Copilot hop"}
	}

	effort := in.ReasoningEffort
	if effort == "" && in.Reasoning != nil {
		effort = in.Reasoning.Effort // the Responses-style object some chat clients send
	}
	effort = strings.ToLower(strings.TrimSpace(effort))
	if effort != "" && !effortLevels[effort] {
		return Request{}, Unsupported{Code: "invalid_request", Msg: "reasoning_effort " + effort + " must be none, minimal, low, medium, high, xhigh or max"}
	}
	if effort == "" {
		effort = apiDefaultEffort[strings.TrimSpace(in.Model)]
	}
	verbosity := strings.ToLower(strings.TrimSpace(in.Verbosity))
	switch verbosity {
	case "", "low", "medium", "high":
	default:
		return Request{}, Unsupported{Code: "invalid_request", Msg: fmt.Sprintf("verbosity %q must be low, medium or high", in.Verbosity)}
	}

	req := Request{Model: strings.TrimSpace(in.Model), Stream: in.Stream, Effort: effort, ParallelTools: in.ParallelToolCalls, Verbosity: verbosity, MaxOutputTokens: limit, ResponseFormat: format}
	if in.StreamOptions != nil {
		req.IncludeUsage = in.StreamOptions.IncludeUsage
	}

	var sys []string
	var turns []string
	imageBytes := 0
	callName := map[string]string{} // tool_call id -> function name, for result turns
	var history historyBuilder
	for _, m := range in.Messages {
		before := len(req.Attachments)
		text, plain, err := contentWithImages(m.Content, &req.Attachments, &imageBytes)
		var limit Unsupported
		if errors.As(err, &limit) {
			return Request{}, limit
		}
		if err != nil {
			return Request{}, Unsupported{Code: "invalid_request", Msg: err.Error()}
		}
		if len(req.Attachments) != before && strings.ToLower(strings.TrimSpace(m.Role)) != "user" {
			return Request{}, Unsupported{Code: "chat_content_unsupported", Msg: "image attachments are supported only in user messages"}
		}
		switch strings.ToLower(strings.TrimSpace(m.Role)) {
		case "system", "developer":
			sys = append(sys, text)
		case "assistant":
			history.assistant(plain, m.ToolCalls)
			for _, tc := range m.ToolCalls {
				callName[tc.ID] = tc.Function.Name
				text += "\n" + renderCall(tc)
			}
			turns = append(turns, "Assistant: "+strings.TrimSpace(text))
		case "user":
			history.user(plain, req.Attachments[before:])
			turns = append(turns, "User: "+text)
		case "tool":
			history.tool(m.ToolCallID, plain)
			name := callName[m.ToolCallID]
			if name == "" {
				name = m.Name
			}
			turns = append(turns, fmt.Sprintf("Tool result for %s (%s):\n%s", name, m.ToolCallID, text))
		default:
			return Request{}, Unsupported{Code: "invalid_request", Msg: "unknown role " + m.Role}
		}
	}
	if len(turns) == 0 {
		return Request{}, Unsupported{Code: "invalid_request", Msg: "no user message"}
	}

	sysText := strings.Join(sys, "\n\n")
	req.System = sysText
	req.Transcript = strings.Join(turns, "\n\n")
	req.Tools, req.Choice = defs, choice
	req.Native = history.finish(len(defs) > 0)
	var b strings.Builder
	if sysText != "" {
		b.WriteString("System instructions:\n")
		b.WriteString(sysText)
		b.WriteString("\n\nConversation:\n")
	}
	b.WriteString(req.Transcript)
	req.Prompt = b.String()
	req.SystemLen = len(sysText)
	req.Turns = len(turns)
	return req, nil
}

// responseFormat maps a json_schema response_format onto the SDK's
// ResponseFormat, strict included as sent: the SDK passes it to OpenAI models, and
// Anthropic models always enforce the schema. The SDK has no json_object.
func responseFormat(in *formatIn) (map[string]any, error) {
	if in == nil || in.Type == "" || in.Type == "text" {
		return nil, nil
	}
	if in.Type != "json_schema" {
		return nil, Unsupported{Code: "chat_parameter_unsupported", Msg: "response_format " + in.Type + " is not supported on this Copilot hop"}
	}
	js := in.JSONSchema
	if js == nil || strings.TrimSpace(js.Name) == "" || !strings.HasPrefix(strings.TrimSpace(string(js.Schema)), "{") {
		return nil, Unsupported{Code: "invalid_request", Msg: "response_format json_schema needs a name and a schema object"}
	}
	schema := map[string]any{"name": js.Name, "schema": js.Schema}
	if js.Description != "" {
		schema["description"] = js.Description
	}
	if js.Strict != nil {
		schema["strict"] = *js.Strict
	}
	return map[string]any{"type": "json_schema", "jsonSchema": schema}, nil
}

// ignoresSchema says whether a model's reply may ignore a json_schema: Gemini
// models answered in free text, strict or not (measured live on CLI 1.0.123
// with gemini-4-hydrogen), and auto may pick one. Refused, another hop can
// hold the reply to the schema.
func ignoresSchema(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	return m == "auto" || strings.HasPrefix(m, "gemini-")
}

// outputLimit is the first limit set, max_completion_tokens before the older
// max_tokens, as positive integers the way the Chat Completions API takes them.
func outputLimit(fields ...json.RawMessage) (int, error) {
	for _, raw := range fields {
		if s := strings.TrimSpace(string(raw)); s == "" || s == "null" {
			continue
		}
		var n int
		if err := json.Unmarshal(raw, &n); err != nil || n < 1 {
			return 0, Unsupported{Code: "invalid_request", Msg: "max_tokens and max_completion_tokens must be positive integers"}
		}
		return n, nil
	}
	return 0, nil
}
