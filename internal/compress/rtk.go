package compress

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
)

// rtk filters terminal/tool output — scope: tool_only, never user prose.
// Contract: never mid-JSON (JSON content skipped whole), fenced regions are
// atomic (never split), error lines always win.
//
// Unit algorithm (docs/design/compression-design.md):
//  1. skip JSON content
//  2. split into units: plain lines + fenced regions (atomic)
//  3. keep head keep_lines + tail keep_lines + every error-signature unit,
//     and in a log the first lines that name a source location
//  4. drop the middle; each contiguous run -> one `[ezllm/rtk: N lines elided]`
//  5. if not strictly smaller, keep the original
//
// toolClasses: resolved tool names are filtered BY CLASS. File reads,
// diffs, and anything UNKNOWN are preserved verbatim — unknown must never
// mean "blindly truncate". Only log-class (build/test/terminal) and
// search-class results are head/tail filtered. See toolClassFor.
func rtk(msgs []any, opts map[string]any) []any {
	keep := intOption(opts, "keep_lines", 6)
	if keep < 0 {
		keep = 6
	}
	overrides := toolClassOverrides(opts)
	// One rule for every shape (parts.go): tool output whose resolved tool
	// is log- or search-class, never JSON, filtered only when it shrinks.
	return editAll(msgs, callNames(msgs, opts), func(p textPart) (string, bool) {
		if p.kind != partToolOutput || p.text == "" || isJSONPayload(p.text) {
			return "", false
		}
		class := toolClassFor(p.tool, overrides)
		if class != toolLog && class != toolSearch {
			return "", false
		}
		filtered, ok := filterToolOutput(p.text, keep, class == toolLog)
		if !ok || len(filtered) >= len(p.text) {
			return "", false // integrity skip or no gain
		}
		return filtered, true
	})
}

// filterToolOutput applies the unit algorithm. ok=false means "skip this
// content" (unclosed fence / degenerate input). located also keeps the first
// maxDiagnostics lines that name a source location: errors in a log, but every
// line of a search result.
func filterToolOutput(content string, keep int, located bool) (string, bool) {
	units, ok := splitUnits(content)
	if !ok || len(units) == 0 {
		return content, false
	}
	n := len(units)
	keepAt := make([]bool, n)
	diagnostics := 0
	for i := 0; i < n; i++ {
		if i < keep || i >= n-keep || isErrorUnit(units[i]) {
			keepAt[i] = true
		} else if located && diagnostics < maxDiagnostics && diagnostic.MatchString(units[i].text) {
			keepAt[i] = true
			diagnostics++
		}
	}
	// Count drops; if nothing drops, no rewrite.
	drops := 0
	for _, k := range keepAt {
		if !k {
			drops++
		}
	}
	if drops == 0 {
		return content, false
	}

	var b strings.Builder
	b.Grow(len(content))
	i := 0
	for i < n {
		if keepAt[i] {
			b.WriteString(units[i].text)
			b.WriteByte('\n')
			i++
			continue
		}
		// contiguous dropped run -> one marker
		run := 0
		for i < n && !keepAt[i] {
			run += 1 + strings.Count(units[i].text, "\n") // a fenced block is many lines
			i++
		}
		b.WriteString("[ezllm/rtk: ")
		b.WriteString(strconv.Itoa(run))
		b.WriteString(" lines elided]\n")
	}
	return strings.TrimRight(b.String(), "\n"), true
}

// unit is one atomic piece of output: a plain line or a whole fenced region.
type unit struct {
	text   string
	inside bool // true for fence-region units (classified as one)
}

// splitUnits splits content into lines, grouping fenced regions as single
// units. ok=false on an unclosed fence (integrity rule: skip content).
func splitUnits(content string) ([]unit, bool) {
	var units []unit
	var fence []string
	var state fenceState
	for _, ln := range strings.Split(content, "\n") {
		inside, closed := state.next(ln)
		if !inside {
			units = append(units, unit{text: ln})
			continue
		}
		fence = append(fence, ln)
		if closed {
			units = append(units, unit{text: strings.Join(fence, "\n"), inside: true})
			fence = nil
		}
	}
	if state.open() {
		return nil, false // unclosed fence: skip this content entirely
	}
	return units, true
}

// errorSignatures mark a line that says what went wrong. "fail" covers fail,
// FAIL:, failed and failure: Go and Jest name a failing test on a line that has
// no other sign of it.
var errorSignatures = []string{
	"error", "fail", "fatal", "panic", "exception", "traceback", "assert",
	"err!", "cannot ", "can't ", "could not", "couldn't", "unable to",
	"undefined", "unresolved", "not found", "no such file", "not ok",
	"denied", "refused", "timed out", "aborted", "killed", "segfault", "core dumped",
}

// isErrorUnit: the line that must survive — build/CLI error signatures.
func isErrorUnit(u unit) bool {
	ls := strings.ToLower(u.text)
	for _, sig := range errorSignatures {
		if strings.Contains(ls, sig) {
			return true
		}
	}
	// exit codes: "exit code 1", "exit status 1", "exit: 1", "exit code -9"
	for rest := ls; ; {
		i := strings.Index(rest, "exit")
		if i < 0 {
			return false
		}
		rest = rest[i+len("exit"):]
		// Skip the separator and an optional "code"/"status" word. (This was
		// TrimLeft with a cutset of those letters, which also ate the start
		// of unrelated words.)
		tail := strings.TrimLeft(rest, " :")
		for _, w := range []string{"code", "status"} {
			tail = strings.TrimPrefix(tail, w)
		}
		tail = strings.TrimPrefix(strings.TrimLeft(tail, " :"), "-")
		if tail != "" && tail[0] >= '1' && tail[0] <= '9' {
			return true
		}
	}
}

// diagnostic is a source location as compilers, linters and test runners print
// it: main.go:12:5:, src/main.rs:3:5, Foo.java:12). The message beside it often
// has no error word at all ("foo_test.go:12: got 1, want 2").
var diagnostic = regexp.MustCompile(`\.[A-Za-z]\w{0,5}:\d+[:)]`)

// maxDiagnostics bounds how many located lines are kept from the middle of an
// output: a compiler's list is short, a grep run in a shell is not.
const maxDiagnostics = 20

func intOption(opts map[string]any, key string, def int) int {
	if opts == nil {
		return def
	}
	switch v := opts[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case json.Number:
		if i, err := v.Int64(); err == nil {
			return int(i)
		}
	}
	return def
}

// toolCallIDOf reads a tool-result message's id: chat's tool_call_id (and
// tool_use_id on messages that carry it at top level).
func toolCallIDOf(mm map[string]any) string {
	if id, _ := mm["tool_call_id"].(string); id != "" {
		return id
	}
	if id, _ := mm["tool_use_id"].(string); id != "" {
		return id
	}
	return ""
}

// toolNamesByCallID maps every tool-call id in the conversation to its
// lowercase tool name: assistant messages' tool_calls[].id +
// .function.name (chat), content blocks of type tool_use (messages), and
// function_call items (responses).
// An id absent from the map is an UNKNOWN tool — preserved, not filtered.
func toolNamesByCallID(msgs []any) map[string]string {
	out := map[string]string{}
	record := func(id, name string) {
		name = strings.ToLower(name)
		if have, ok := out[id]; ok && have != name {
			name = ambiguousTool
		}
		if name != "" {
			out[id] = name
		}
	}
	for _, m := range msgs {
		mm, ok := m.(map[string]any)
		if !ok {
			continue
		}
		if calls, ok := mm["tool_calls"].([]any); ok {
			for _, c := range calls {
				cm, ok := c.(map[string]any)
				if !ok {
					continue
				}
				id, _ := cm["id"].(string)
				if id == "" {
					continue
				}
				if fn, ok := cm["function"].(map[string]any); ok {
					if name, _ := fn["name"].(string); name != "" {
						record(id, name)
					}
				}
				if tu, ok := cm["tool_use"].(map[string]any); ok {
					if name, _ := tu["name"].(string); name != "" {
						record(id, name)
					}
				}
			}
		}
		// Responses API: a function_call item names the tool for its call_id.
		if t, _ := mm["type"].(string); t == "function_call" {
			id, _ := mm["call_id"].(string)
			name, _ := mm["name"].(string)
			if id != "" && name != "" {
				record(id, name)
			}
			continue
		}
		if blocks, ok := mm["content"].([]any); ok {
			for _, b := range blocks {
				bm, ok := b.(map[string]any)
				if !ok {
					continue
				}
				if t, _ := bm["type"].(string); t != "tool_use" {
					continue
				}
				id, _ := bm["id"].(string)
				name, _ := bm["name"].(string)
				if id != "" && name != "" {
					record(id, name)
				}
			}
		}
	}
	return out
}

// ambiguousTool stands for a call id that two different tools used. Some models
// number their calls from zero every turn, and guessing which call a result
// belongs to could cut a file read like a log.
const ambiguousTool = "\x00ambiguous"

// toolClass is the filtering class of a resolved tool name.
type toolClass int

const (
	// toolPreserve is VERBATIM to every engine: file reads, edits and diffs
	// (an agent's next edit quotes this text back and must match it
	// exactly), and anything a profile marks "preserve".
	toolPreserve toolClass = iota
	toolLog                // build/test/terminal output
	toolSearch             // ranked results with paths
	// toolUnknown is an unrecognised tool: never truncated (rtk leaves it
	// alone), but lossless engines (lite, headroom) may still tidy it.
	toolUnknown
)

// Classification is a documented policy, not content sniffing, applied in
// this order (first match wins):
//
//  1. the profile's tool_classes overrides (rtk stage option) — how an app
//     names ITS tools is the operator's knowledge, not a guess baked in here;
//  2. exact built-in names for widely used tools;
//  3. prefixes (read_*, run_*, …);
//  4. names of file reads and edits anywhere in the name, for a tool that
//     carries its server's name in front (desktop-commander_read_file);
//  5. substrings — only long, distinctive tokens: a short token matched
//     inside a name misfires ("rg" in merge_pr, "ls" in list_tools, "web" in
//     webfetch) and head/tail-filters content that is not a log;
//  6. unknown: never truncated (rtk skips it); lossless engines may tidy it.
//
// An MCP tool (mcp__server__tool) is judged by its own name: the server's says
// nothing about it, and "desktop-commander" is not a command. Its short names
// (query, run) are not taken for a shell's either: only 4 and 5 can cut it.
var (
	preserveExact = toolSet("read", "read_file", "view", "cat", "open", "show", "get_file",
		"edit", "edit_file", "multiedit", "write", "write_file", "create", "insert",
		"patch", "apply_patch", "diff", "str_replace", "str_replace_editor",
		"notebook", "notebookedit", "notebookread", "move", "rename", "delete", "undo",
		"commit", "push", "fetch", "webfetch", "web_fetch", "task", "todowrite", "todoread")
	logExact = toolSet("bash", "bashoutput", "shell", "terminal", "exec", "command",
		"run", "run_command", "run_terminal_cmd", "execute_command", "test", "pytest", "jest",
		"vitest", "mocha", "cargo", "npm", "pnpm", "yarn", "make", "bundle", "docker",
		"kubectl", "tail", "system", "script", "build")
	searchExact = toolSet("grep", "glob", "search", "find", "rg", "ls", "list", "list_dir",
		"list_files", "codebase_search", "file_search", "websearch", "web_search", "scan", "query")

	preservePrefixes = []string{"read", "view", "open", "get_file", "show", "edit", "write",
		"patch", "diff", "apply_patch", "str_replace", "create", "insert", "notebook",
		"move", "rename", "delete", "undo", "commit", "push", "fetch", "web_fetch"}
	preserveSubstrings = []string{"read_file", "readfile", "read_text", "read_multiple", "file_read",
		"get_file", "getfile", "view_file", "open_file", "write_file", "edit_file", "edit_block",
		"file_content", "apply_patch", "str_replace", "notebook"}
	logPrefixes     = []string{"run", "exec", "npm", "pnpm", "yarn", "make", "test"}
	logSubstrings   = []string{"bash", "shell", "terminal", "command", "pytest", "vitest", "mocha", "cargo", "docker", "kubectl"}
	searchSubstring = []string{"grep", "glob", "search"}
)

func toolSet(names ...string) map[string]bool {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}

// toolClassFor classifies a resolved (lowercase) tool name; overrides come
// from the rtk stage's tool_classes option and may be nil.
func toolClassFor(name string, overrides map[string]toolClass) toolClass {
	if name == "" {
		return toolUnknown
	}
	if c, ok := overrides[name]; ok {
		return c
	}
	if name == ambiguousTool {
		return toolPreserve
	}
	mcp := strings.HasPrefix(name, "mcp__")
	if mcp {
		name = name[strings.LastIndex(name, "__")+len("__"):]
	}
	switch {
	case preserveExact[name]:
		return toolPreserve
	case logExact[name] && !mcp:
		return toolLog
	case searchExact[name] && !mcp:
		return toolSearch
	}
	for _, t := range preservePrefixes {
		if strings.HasPrefix(name, t) && !mcp {
			return toolPreserve
		}
	}
	for _, t := range preserveSubstrings {
		if strings.Contains(name, t) {
			return toolPreserve
		}
	}
	for _, t := range logPrefixes {
		if strings.HasPrefix(name, t) && !mcp {
			return toolLog
		}
	}
	for _, t := range logSubstrings {
		if strings.Contains(name, t) {
			return toolLog
		}
	}
	for _, t := range searchSubstring {
		if strings.Contains(name, t) {
			return toolSearch
		}
	}
	return toolUnknown
}

// toolClassNames are the values the tool_classes option accepts.
var toolClassNames = map[string]toolClass{"log": toolLog, "search": toolSearch, "preserve": toolPreserve}

// toolClassOverrides reads the rtk stage's tool_classes option:
// {"<tool name>": "log"|"search"|"preserve"}. Names match case-insensitively;
// an unknown class value is ignored (admin validation rejects it on write).
func toolClassOverrides(opts map[string]any) map[string]toolClass {
	raw, ok := opts["tool_classes"].(map[string]any)
	if !ok || len(raw) == 0 {
		return nil
	}
	out := make(map[string]toolClass, len(raw))
	for name, v := range raw {
		s, _ := v.(string)
		if c, ok := toolClassNames[strings.ToLower(strings.TrimSpace(s))]; ok {
			out[strings.ToLower(strings.TrimSpace(name))] = c
		}
	}
	return out
}

// ValidToolClass reports whether v is an accepted tool_classes value.
func ValidToolClass(v string) bool {
	_, ok := toolClassNames[strings.ToLower(strings.TrimSpace(v))]
	return ok
}
