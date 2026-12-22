package compress

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"
)

// headroom is the SmartCrusher-style tabular engine (omniroute reference:
// "lossless tabular compaction of homogeneous JSON-array payloads into a
// columnar form"). Every key is paid once instead of once per row.
//
// Scope (same tool_only contract as rtk): tool output in any shape (parts.go)
// whose content is a pure JSON array of objects sharing ONE key set. Everything
// else — prose, JSON objects, mixed shapes, user/system traffic — passes
// through untouched.
//
// Wire form (one marker line + columnar JSON, both lines the whole content):
//
//	[ezllm/headroom: 3 rows columnar, lossless — row i = i-th element of each column]
//	{"id":[1,2,3],"name":["a","b","c"]}
//
// Lossless by construction: the columns hold every value, so a reader zips
// the columns to recover each row (key order may differ — JSON objects are
// unordered; values are exact, numbers round-trip via json.Number).
//
// Skips (keep the original bytes) when: not a JSON array, rows are not all
// objects, key sets differ across rows, fewer than min_rows rows (default 4),
// or the columnar encoding is not strictly smaller than the original.
func headroom(msgs []any, opts map[string]any) []any {
	minRows := intOption(opts, "min_rows", 4)
	if minRows < 1 {
		minRows = 1
	}
	classes := toolClassOverrides(opts)
	return editAll(msgs, callNames(msgs, opts), func(p textPart) (string, bool) {
		if p.kind != partToolOutput || p.text == "" {
			return "", false // scope: tool_only, in every shape
		}
		if toolClassFor(p.tool, classes) == toolPreserve {
			return "", false // a file read ships byte-identical (see lite)
		}
		compacted, ok := compactTable(p.text, minRows)
		if !ok || len(compacted) >= len(p.text) {
			return "", false // no gain: keep the original bytes
		}
		return compacted, true
	})
}

// hasDuplicateKeys reports whether any JSON object in s repeats a key.
// Token-level walk with explicit state: inside an object, tokens alternate
// key/value — a string token seen while expecting a key is a key. decoder.
// Token surfaces every key in order (duplicates included), unlike the map
// decode used for compaction, which keeps only the last value per key.
func hasDuplicateKeys(s string) bool {
	dec := json.NewDecoder(strings.NewReader(s))
	type frame struct {
		seen      map[string]bool
		expectKey bool // object frames only; arrays ignore
		isObject  bool
	}
	var stack []frame
	for {
		tok, err := dec.Token()
		if err != nil {
			return false // malformed was gated by json.Valid earlier
		}
		switch t := tok.(type) {
		case json.Delim:
			switch t {
			case '{':
				stack = append(stack, frame{seen: map[string]bool{}, expectKey: true, isObject: true})
			case '[':
				stack = append(stack, frame{})
			case '}', ']':
				if len(stack) > 0 {
					stack = stack[:len(stack)-1]
				}
				// A closed container is a VALUE in its parent object.
				if len(stack) > 0 && stack[len(stack)-1].isObject {
					stack[len(stack)-1].expectKey = true
				}
			}
		case string:
			if len(stack) > 0 {
				top := &stack[len(stack)-1]
				if top.isObject && top.expectKey {
					if top.seen[t] {
						return true
					}
					top.seen[t] = true
					top.expectKey = false
					continue
				}
				if top.isObject {
					top.expectKey = true // this string was the value
				}
			}
		default:
			// Numbers, bools, null: values in an object flip expectation.
			if len(stack) > 0 {
				top := &stack[len(stack)-1]
				if top.isObject {
					top.expectKey = true
				}
			}
		}
	}
}

// compactTable rewrites a homogeneous JSON-array payload into the columnar
// wire form. ok=false = leave this content alone (see skip rules above).
func compactTable(content string, minRows int) (string, bool) {
	trimmed := content
	if !json.Valid([]byte(trimmed)) {
		return "", false
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber() // exact number round-trip (64-bit ids, decimals)
	var rows []any
	if err := dec.Decode(&rows); err != nil || len(rows) == 0 {
		return "", false // not a JSON array
	}
	// Consume trailing whitespace-only remainder; anything else means the
	// content is not a single pure array.
	if dec.More() {
		return "", false
	}
	if len(rows) < minRows {
		return "", false
	}
	if hasDuplicateKeys(trimmed) {
		// Map decode keeps only the LAST value per key, so columnar form
		// would silently drop earlier duplicates — the "lossless" claim
		// fails. Detect at token level and keep the original bytes.
		return "", false
	}

	var keys []string
	for i, r := range rows {
		obj, isObj := r.(map[string]any)
		if !isObj || len(obj) == 0 {
			return "", false // tabular needs object rows with columns
		}
		if i == 0 {
			for k := range obj {
				keys = append(keys, k)
			}
			sort.Strings(keys) // deterministic wire form
		} else if len(obj) != len(keys) {
			return "", false // ragged rows: not a table
		} else {
			for _, k := range keys {
				if _, ok := obj[k]; !ok {
					return "", false // key sets differ across rows
				}
			}
		}
	}

	cols := make(map[string]any, len(keys))
	for _, k := range keys {
		col := make([]any, len(rows))
		for i, r := range rows {
			col[i] = r.(map[string]any)[k]
		}
		cols[k] = col
	}
	// Without HTML escaping: the model reads this text, and <a> must not reach
	// it as \u003ca\u003e.
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if enc.Encode(cols) != nil {
		return "", false
	}
	body := strings.TrimSuffix(b.String(), "\n")
	// Half a surrogate pair decodes to U+FFFD: that would not be lossless.
	if strings.ContainsRune(body, utf8.RuneError) && !strings.ContainsRune(content, utf8.RuneError) {
		return "", false
	}
	marker := fmt.Sprintf("[ezllm/headroom: %d rows columnar, lossless — row i = i-th element of each column]",
		len(rows))
	return marker + "\n" + body, true
}
