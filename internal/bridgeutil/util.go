package bridgeutil

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// TailBuffer keeps the last lines of a CLI child's stderr for error reports:
// diagnosis, not noise. A failure whose output went to /dev/null cannot be
// diagnosed later. The zero value keeps 40 lines and is safe for concurrent use.
type TailBuffer struct {
	mu    sync.Mutex
	lines []string
}

const tailLines = 40

// maxTailBytes bounds the WHOLE tail, not just the line count: 40 lines at
// a 1 MiB scanner cap joined into an error string is 40 MiB of client-facing
// (and ledger) text. 64 KiB keeps the diagnostic head/tail of a failure
// readable without the error becoming the payload.
const maxTailBytes = 64 << 10

// Add appends a line, dropping the oldest past the line and byte limits.
func (t *TailBuffer) Add(line string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(line) > maxTailBytes {
		line = line[:maxTailBytes]
	}
	t.lines = append(t.lines, line)
	// Drop oldest until both bounds hold, but always keep the newest line.
	for len(t.lines) > 1 && (len(t.lines) > tailLines || tailBytes(t.lines) > maxTailBytes) {
		t.lines = t.lines[1:]
	}
}

func tailBytes(lines []string) int {
	n := 0
	for _, l := range lines {
		n += len(l) + len(" | ")
	}
	return n
}

// Tail joins the kept lines with " | " ("" when nothing was written).
func (t *TailBuffer) Tail() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.Join(t.lines, " | ")
}

// maxDrainLine bounds what DrainLines keeps of one stderr line (the first
// 1 MiB, the same cap the bridge runners' scanners used). The drain itself
// is not bounded by it — see DrainLines.
const maxDrainLine = 1 << 20

// DrainLines reads r line by line into tb until EOF. It replaces the
// bufio.Scanner drains the bridge runners used for a child's stderr: a
// scanner stops forever at the first line longer than its token cap, the
// pipe fills, and the CLI blocks writing stderr while holding the bridge
// slot until timeout (Codex shipped exactly that: default 64 KiB cap, no
// Buffer call). DrainLines never stops early — an over-long line is kept
// truncated and draining continues, so the child can always make progress.
func DrainLines(r io.Reader, tb *TailBuffer) {
	br := bufio.NewReaderSize(r, 64*1024)
	var line []byte
	kept := 0 // bytes of the current line kept so far (capped)
	flush := func() {
		if len(line) > 0 {
			tb.Add(string(line))
		}
		line = line[:0]
		kept = 0
	}
	for {
		piece, err := br.ReadSlice('\n')
		if len(piece) > 0 {
			if kept < maxDrainLine {
				n := min(len(piece), maxDrainLine-kept)
				line = append(line, piece[:n]...)
				kept += n
			}
			// A piece ending in \n completes the line.
			if piece[len(piece)-1] == '\n' {
				text := strings.TrimSuffix(string(line), "\n")
				tb.Add(strings.TrimSuffix(text, "\r"))
				line = line[:0]
				kept = 0
			}
		}
		switch err {
		case nil, bufio.ErrBufferFull:
			continue
		default:
			flush() // final unterminated line, if any
			return
		}
	}
}

// WriteJSONBytes answers with an already-encoded JSON body.
func WriteJSONBytes(w http.ResponseWriter, status int, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// RandomHex returns n random bytes as hex, for response and turn ids.
// crypto/rand.Read does not fail on supported platforms.
func RandomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// HelpHasFlag reports whether --help lists flag as a whole word: followed by
// a space, tab, newline, "=" or ",", never as the prefix of a longer flag.
func HelpHasFlag(help, flag string) bool {
	for i := 0; ; {
		j := strings.Index(help[i:], flag)
		if j < 0 {
			return false
		}
		end := i + j + len(flag)
		if end == len(help) || strings.ContainsRune(" \t\r\n=,", rune(help[end])) {
			return true
		}
		i = end
	}
}

// CheckCommand is a short CLI run for a start check: ctx ends the whole process
// group, and a process that keeps the output open cannot hold the start past
// it. A CLI installed by npm is a launcher whose real program outlives a plain
// kill, and reading its output would then wait forever.
func CheckCommand(ctx context.Context, bin string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, bin, args...)
	SetProcessGroup(cmd)
	cmd.Cancel = func() error { KillGroup(cmd); return nil }
	cmd.WaitDelay = 2 * time.Second
	return cmd
}
