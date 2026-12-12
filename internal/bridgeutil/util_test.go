package bridgeutil

import (
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func TestTailBufferKeepsTheLastFortyLines(t *testing.T) {
	var tb TailBuffer
	if tb.Tail() != "" {
		t.Fatal("empty buffer not empty")
	}
	for i := range 45 {
		tb.Add("l" + strconv.Itoa(i))
	}
	got := strings.Split(tb.Tail(), " | ")
	if len(got) != 40 || got[0] != "l5" || got[39] != "l44" {
		t.Fatalf("tail = %d lines, first %q last %q", len(got), got[0], got[len(got)-1])
	}
}

// A scanner-based stderr drain dies on the first line longer than its token
// cap; the pipe then fills, the CLI blocks writing stderr, and the bridge
// slot wedges until timeout. DrainLines must keep draining past an
// over-long line (truncating what it keeps) and still deliver later lines.
// The tail is byte-bounded as a whole, not just line-bounded: forty
// near-1MiB lines must not join into a multi-MiB error string, and the
// most recent lines are the ones that survive.
func TestTailBufferByteBound(t *testing.T) {
	var tb TailBuffer
	big := strings.Repeat("x", 32<<10)
	for i := 0; i < 10; i++ {
		tb.Add(big)
	}
	tb.Add("the actual failure")
	got := tb.Tail()
	if len(got) > maxTailBytes+16 {
		t.Fatalf("tail = %d bytes, want <= ~%d", len(got), maxTailBytes)
	}
	if !strings.HasSuffix(got, "the actual failure") {
		t.Errorf("tail lost the most recent line: %.60q…", got)
	}
}

func TestDrainLinesSurvivesOverlongLine(t *testing.T) {
	var tb TailBuffer
	in := "short one\n" + strings.Repeat("x", 2<<20) + "\nshort two\n"
	DrainLines(strings.NewReader(in), &tb)
	tail := tb.Tail()
	// The line AFTER the over-long one proves draining continued past it.
	// (The line before may be evicted by the tail's byte cap — that is
	// TestTailBufferByteBound's contract; the drain's is survival.)
	if !strings.Contains(tail, "short two") {
		t.Errorf("tail lost the line after the over-long one — the drain stopped: %.80q…", tail)
	}
	if len(tail) > maxTailBytes+16 {
		t.Errorf("tail is %d bytes, want the whole tail byte-bounded", len(tail))
	}
}

func TestWriteJSONBytesAndRandomHex(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteJSONBytes(rec, 418, []byte(`{"ok":true}`))
	if rec.Code != 418 || rec.Header().Get("Content-Type") != "application/json" || rec.Body.String() != `{"ok":true}` {
		t.Fatalf("got %d %q %q", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	if a, b := RandomHex(12), RandomHex(12); len(a) != 24 || a == b {
		t.Fatalf("RandomHex = %q, %q", a, b)
	}
}
