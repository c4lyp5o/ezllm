package compress

import (
	"fmt"
	"strings"
	"testing"
)

func lines(prefix string, n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "%s %d done\n", prefix, i)
	}
	return b.String()
}

// "Errors and failures are kept" covers the ones with no "error" in them.
func TestRTKKeepsEveryKindOfFailure(t *testing.T) {
	failures := []string{
		"--- FAIL: TestFoo (0.00s)",
		"    foo_test.go:12: got 1, want 2",
		"./main.go:12:5: missing return",
		"  --> src/main.rs:3:5",
		"	at com.acme.Foo.bar(Foo.java:12)",
		"not ok 4 - parses",
		"sh: jq: command not found",
		"E   assert 1 == 2",
		"dial tcp: connection refused",
		"process exiting; exit code -9",
	}
	log := lines("ok   pkg", 20) + strings.Join(failures, "\n") + "\n" + lines("step", 20)
	out, ok := filterToolOutput(log, 6, true)
	if !ok {
		t.Fatal("a long log was not filtered")
	}
	for _, f := range failures {
		if !strings.Contains(out, f) {
			t.Errorf("lost: %q", f)
		}
	}
	if strings.Contains(out, "ok   pkg 10 done") || strings.Contains(out, "step 5 done") {
		t.Error("the noise must still go")
	}
}

// A grep run in a shell names a location on every line: it still shrinks.
func TestRTKBoundsLocatedLines(t *testing.T) {
	var b strings.Builder
	for i := range 300 {
		fmt.Fprintf(&b, "src/file.go:%d: value\n", i)
	}
	found := strings.TrimSpace(b.String())
	out, _ := filterToolOutput(found, 6, true)
	if n := strings.Count(out, "src/file.go:"); n != 12+maxDiagnostics {
		t.Errorf("kept %d located lines, want %d", n, 12+maxDiagnostics)
	}
	out, _ = filterToolOutput(found, 6, false)
	if n := strings.Count(out, "src/file.go:"); n != 12 {
		t.Errorf("a search result kept %d lines, want its head and tail (12)", n)
	}
}

func TestRTKMarkerCountsTheLinesInAFence(t *testing.T) {
	out, _ := filterToolOutput(lines("a", 2)+"```\nx\ny\n```\n"+strings.TrimSpace(lines("b", 2)), 2, true)
	if !strings.Contains(out, "[ezllm/rtk: 4 lines elided]") {
		t.Errorf("marker: %s", out)
	}
}

// A server's name in front of a tool must not turn a file read into a log.
func TestFileReadsKeepTheirClassBehindAServerName(t *testing.T) {
	for name, want := range map[string]toolClass{
		"mcp__desktop-commander__read_file":     toolPreserve,
		"desktop-commander_read_file":           toolPreserve,
		"desktop-commander_edit_block":          toolPreserve,
		"mcp__filesystem__read_multiple_files":  toolPreserve,
		"mcp__github__get_file_contents":        toolPreserve,
		"mcp__desktop-commander__start_process": toolUnknown,
		"mcp__postgres__query":                  toolUnknown,
		"mcp__box__run_shell":                   toolLog,
		"mcp__github__search_code":              toolSearch,
		"execute_command":                       toolLog,
		ambiguousTool:                           toolPreserve,
	} {
		if got := toolClassFor(name, nil); got != want {
			t.Errorf("%s: class %d, want %d", name, got, want)
		}
	}
	if got := toolClassFor("mcp__desktop-commander__read_file", map[string]toolClass{"mcp__desktop-commander__read_file": toolLog}); got != toolLog {
		t.Error("the profile's own word must win")
	}
}

// Models that number calls from zero every turn give two tools one id.
func TestAReusedCallIDIsNotGuessed(t *testing.T) {
	file := lines("line", 60)
	body := bodyOf(
		toolCallMsg("call_0", "read_file"),
		map[string]any{"role": "tool", "tool_call_id": "call_0", "content": file},
		toolCallMsg("call_0", "bash"),
		map[string]any{"role": "tool", "tool_call_id": "call_0", "content": "ok"},
	)
	out, _ := ApplyWithSession(body, fullProfile(Stage{Engine: "rtk"}), nil, "", nil)
	if got := msgContent(t, out, 1); got != file {
		t.Error("a file read was cut because a later bash call reused its id")
	}
	// The same tool twice is no doubt at all.
	if n := toolNamesByCallID([]any{toolCallMsg("call_0", "bash"), toolCallMsg("call_0", "bash")})["call_0"]; n != "bash" {
		t.Errorf("one tool under one id = %q", n)
	}
}

// A block fenced with four backticks may hold three: what is inside is code.
func TestNestedFencesStayVerbatim(t *testing.T) {
	inner := "````md\n```sh\n# this is really very important\necho a\n\n\n\necho b\n```\n````"
	tilde := "~~~\nreally very\n\n\n\nx   \n~~~"
	in := "Look, really:\n" + inner + "\nand\n" + tilde + "\nThat is really all."
	packs, _ := loadCavemanPacks()
	out, _, ok := condenseProse(in, packs, intensityStandard)
	if !ok || !strings.Contains(out, inner) || !strings.Contains(out, tilde) || strings.Contains(out, "is really all") {
		t.Errorf("caveman: ok=%v\n%s", ok, out)
	}
	if out, ok := cleanText(in, 1); !ok || !strings.Contains(out, inner) || !strings.Contains(out, tilde) {
		t.Errorf("lite: ok=%v\n%s", ok, out)
	}
	if _, ok := splitUnits("```\ncode\n```js\nmore"); ok {
		t.Error("a line that opens a fence closed one")
	}
	if u, ok := splitUnits("```inline``` text"); !ok || u[0].inside {
		t.Error("a code span was taken for a fence")
	}
}

// The model reads the table as text: markup stays markup, and a value that
// cannot survive decoding keeps the original.
func TestHeadroomKeepsTextAsWritten(t *testing.T) {
	row := `{"a_rather_long_column_name":"<b>&</b>","another_long_column_name":1}`
	out, ok := compactTable("["+strings.Repeat(row+",", 5)+row+"]", 4)
	if !ok || !strings.Contains(out, "<b>&</b>") || strings.Contains(out, `\u003c`) {
		t.Errorf("ok=%v %s", ok, out)
	}
	half := strings.Replace(row, "<b>&</b>", `\ud800`, 1)
	if _, ok := compactTable("["+strings.Repeat(row+",", 5)+half+"]", 4); ok {
		t.Error("half a surrogate pair was replaced in a lossless table")
	}
}

// What the rules delete must not carry meaning.
func TestCavemanLeavesMeaningAlone(t *testing.T) {
	packs, diags := loadCavemanPacks()
	if len(diags) > 0 {
		t.Fatal(diags)
	}
	for in, want := range map[string]string{
		// a question stays a question
		"I was wondering if the cache is shared.": "whether the cache is shared.",
		// indentation of unfenced code
		"Fix this:\nservices:\n    web:\n        image: nginx": "",
		"def f(x):\n    if x:\n        return 1":               "",
		"a    b\n    c":                                        "a b\n    c",
		// subjects inside a sentence
		"It breaks when I just want to read the file.": "",
		"What I would like you to do is test it.":      "",
		"I just want to read the file.":                "read the file.",
		// hedges and amounts
		"The two files are basically the same.": "",
		"Basically, it works.":                  "it works.",
		"Quite a few tests fail.":               "",
		// resemblance and definition
		"Make sure it looks like the mockup.": "",
		"Express a in terms of b.":            "",
		// lines stay lines
		"- fix this right now\n- then that": "",
		"I mean it, really\n\n## Next":      "",
	} {
		if want == "" {
			want = in
		}
		if got, _, _ := condenseProse(in, packs, intensityStandard); got != want {
			t.Errorf("%q\n -> %q\nwant %q", in, got, want)
		}
	}
	if _, diag, ok := validateRule("en", "filler", rawRule{Name: "x", Pattern: "a long phrase", Replacement: new(string), Where: "somewhere"}); ok || !strings.Contains(diag, "somewhere") {
		t.Errorf("an unknown where was accepted (%q)", diag)
	}
}

// Through the engine, a search result is cut to its head and tail, located or not.
func TestRTKSearchResultsAreNotDiagnostics(t *testing.T) {
	var b strings.Builder
	for i := range 100 {
		fmt.Fprintf(&b, "src/file.go:%d: value\n", i)
	}
	msgs := []any{toolCallMsg("c", "grep"), map[string]any{"role": "tool", "tool_call_id": "c", "content": strings.TrimSpace(b.String())}}
	out, _ := rtk(msgs, map[string]any{"keep_lines": 3})[1].(map[string]any)["content"].(string)
	if n := strings.Count(out, "src/file.go:"); n != 6 {
		t.Errorf("kept %d lines, want 6", n)
	}
}
