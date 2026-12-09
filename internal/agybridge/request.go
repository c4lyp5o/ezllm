package agybridge

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// Request is one OpenAI Chat Completions call, reduced to what one headless
// `agy -p` turn takes: a single prompt. agy has no system-prompt flag and no
// history replay, so system text and prior turns travel inside the prompt as a
// deterministic transcript (docs/design/antigravity-subscription-design.md §3).
type Request struct {
	Model        string
	Stream       bool
	IncludeUsage bool
	Prompt       string
	// Effort is the client's reasoning_effort; the server turns it into the
	// model of that level (effortModel).
	Effort            string
	Adapter           *toolAdapter
	cacheWork         string
	cacheConversation string
}

// Unsupported is a request the bridge refuses before anything is spawned.
type Unsupported struct {
	Code string
	Msg  string
}

func (u Unsupported) Error() string { return "agy-bridge: " + u.Msg }

// reasoning_effort is never passed as --effort: every model the CLI lists fixes
// its own level (…-low, …-high, or none), and the CLI refuses the turn when
// --effort names another one (measured, 1.5.13 and 1.5.16). The server instead
// picks the listed model of that level (effortModel), as the CLI docs offer:
// "--model gemini-4-neon-xhigh or --effort xhigh".
type chatRequest struct {
	Model          string          `json:"model"`
	Messages       []chatMessage   `json:"messages"`
	Stream         bool            `json:"stream"`
	StreamOptions  *streamOptions  `json:"stream_options"`
	N              *int            `json:"n"`
	Tools          json.RawMessage `json:"tools"`
	ToolChoice     json.RawMessage `json:"tool_choice"`
	ParallelTools  *bool           `json:"parallel_tool_calls"`
	Functions      json.RawMessage `json:"functions"`
	ResponseFormat *struct {
		Type string `json:"type"`
	} `json:"response_format"`
	ReasoningEffort string `json:"reasoning_effort"`
	Reasoning       *struct {
		Effort string `json:"effort"`
	} `json:"reasoning"`
}

// effortLevels are the CLI's levels, lowest first (agy --effort).
var effortLevels = []string{"low", "medium", "high", "xhigh", "max"}

// effortModel is the listed model of the client's effort level: the requested
// model with its level suffix replaced (gemini-4-hydrogen-medium at high is
// gemini-4-hydrogen-high), or the highest listed level below it. minimal and
// none are low. A model with no listed levels, or an unknown effort, is kept:
// that model decides, as before.
func effortModel(model, effort string, models []Model) string {
	effort = strings.ToLower(strings.TrimSpace(effort))
	if effort == "minimal" || effort == "none" {
		effort = "low"
	}
	at := slices.Index(effortLevels, effort)
	if at < 0 {
		return model
	}
	base := model
	for _, l := range effortLevels {
		if strings.HasSuffix(model, "-"+l) {
			base = strings.TrimSuffix(model, "-"+l)
			break
		}
	}
	listed := map[string]bool{}
	for _, m := range models {
		listed[m.ID] = true
	}
	for ; at >= 0; at-- {
		if c := base + "-" + effortLevels[at]; listed[c] {
			return c
		}
	}
	return model
}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type chatMessage struct {
	Role         string          `json:"role"`
	Content      json.RawMessage `json:"content"`
	ToolCalls    json.RawMessage `json:"tool_calls"`
	ToolCallID   string          `json:"tool_call_id"`
	FunctionCall json.RawMessage `json:"function_call"`
}

type contentPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// effort is the client's reasoning effort: reasoning_effort, or the
// Responses-style reasoning object some chat clients send.
func (cr chatRequest) effort() string {
	if cr.ReasoningEffort == "" && cr.Reasoning != nil {
		return cr.Reasoning.Effort
	}
	return cr.ReasoningEffort
}

func present(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return s != "" && s != "null" && s != "[]"
}

// parseRequest validates a chat body. With enableTools (the default wherever the
// CLI supports --json-schema) client tools go through the structured-output
// adapter; without it the surface is text-only. Images and unsupported tool shapes are refused
// rather than dropped.
func parseRequest(body []byte, enableTools bool) (Request, error) {
	var cr chatRequest
	if err := json.Unmarshal(body, &cr); err != nil {
		return Request{}, Unsupported{Code: "invalid_request", Msg: "request body is not valid JSON: " + err.Error()}
	}
	if strings.TrimSpace(cr.Model) == "" {
		return Request{}, Unsupported{Code: "invalid_request", Msg: "model is required"}
	}
	hasTools := present(cr.Tools) || present(cr.Functions)
	for _, m := range cr.Messages {
		hasTools = hasTools || m.Role == "tool" || present(m.ToolCalls) || present(m.FunctionCall)
	}
	if enableTools && (hasTools || present(cr.ToolChoice)) {
		return parseAdaptedRequest(cr)
	}
	if hasTools {
		return Request{}, Unsupported{Code: "chat_tools_unsupported", Msg: "client tools are not supported by the Antigravity bridge"}
	}
	if cr.N != nil && *cr.N != 1 {
		return Request{}, Unsupported{Code: "chat_parameter_unsupported", Msg: "n must be 1: the subscription generates one choice per turn"}
	}
	if len(cr.Messages) == 0 {
		return Request{}, Unsupported{Code: "invalid_request", Msg: "messages must not be empty"}
	}

	req := Request{Model: cr.Model, Stream: cr.Stream, Effort: cr.effort()}
	if cr.StreamOptions != nil {
		req.IncludeUsage = cr.StreamOptions.IncludeUsage
	}
	var system []string
	var turns []chatMessage
	for _, m := range cr.Messages {
		text, err := contentText(m.Content)
		if err != nil {
			return Request{}, err
		}
		switch m.Role {
		case "system", "developer":
			if text != "" {
				system = append(system, text)
			}
		case "user", "assistant":
			turns = append(turns, chatMessage{Role: m.Role, Content: mustRaw(text)})
		case "tool":
			return Request{}, Unsupported{Code: "chat_tools_unsupported", Msg: "tool messages are not supported by the Antigravity bridge"}
		default:
			return Request{}, Unsupported{Code: "invalid_request", Msg: fmt.Sprintf("unknown message role %q", m.Role)}
		}
	}
	if len(turns) == 0 || turns[len(turns)-1].Role != "user" {
		return Request{}, Unsupported{Code: "invalid_request", Msg: "the last message must be from the user"}
	}
	if rf := cr.ResponseFormat; rf != nil {
		switch rf.Type {
		case "", "text":
		case "json_object":
			system = append(system, "Respond with a single valid JSON object and nothing else.")
		case "json_schema":
			// A valid request this CLI cannot constrain: another hop can.
			return Request{}, Unsupported{Code: "chat_parameter_unsupported", Msg: "response_format json_schema is not supported on this Antigravity hop"}
		default:
			return Request{}, Unsupported{Code: "invalid_request", Msg: fmt.Sprintf("response_format type %q is not supported", rf.Type)}
		}
	}
	req.Prompt = buildPrompt(system, turns)
	return req, nil
}

// buildPrompt renders instructions and turns as one prompt. A lone user
// message with no instructions passes through unchanged; otherwise the framing
// is deterministic so the same history yields the same prefix (prompt caching
// is prefix-based).
func buildPrompt(system []string, turns []chatMessage) string {
	latest := rawText(turns[len(turns)-1].Content)
	if len(system) == 0 && len(turns) == 1 {
		return latest
	}
	var b strings.Builder
	if len(system) > 0 {
		b.WriteString("<instructions>\n")
		b.WriteString(strings.TrimSpace(strings.Join(system, "\n\n")))
		b.WriteString("\n</instructions>\n\n")
	}
	if history := turns[:len(turns)-1]; len(history) > 0 {
		b.WriteString("Earlier turns of this conversation, oldest first:\n\n")
		for _, m := range history {
			fmt.Fprintf(&b, "<turn role=%q>\n%s\n</turn>\n", m.Role, strings.TrimSpace(rawText(m.Content)))
		}
		b.WriteString("\nReply to the latest user message:\n\n")
	}
	b.WriteString(latest)
	return b.String()
}

func contentText(raw json.RawMessage) (string, error) {
	if !present(raw) {
		return "", nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s, nil
	}
	var parts []contentPart
	if err := json.Unmarshal(raw, &parts); err != nil {
		return "", Unsupported{Code: "invalid_request", Msg: "message content must be a string or an array of content parts"}
	}
	var texts []string
	for _, p := range parts {
		switch p.Type {
		case "text", "input_text":
			texts = append(texts, p.Text)
		default:
			return "", Unsupported{Code: "chat_content_unsupported", Msg: fmt.Sprintf("content part type %q is not supported: the Antigravity bridge takes text only", p.Type)}
		}
	}
	return strings.Join(texts, "\n"), nil
}

func mustRaw(s string) json.RawMessage {
	b, _ := json.Marshal(s)
	return b
}

func rawText(raw json.RawMessage) string {
	var s string
	_ = json.Unmarshal(raw, &s)
	return s
}
