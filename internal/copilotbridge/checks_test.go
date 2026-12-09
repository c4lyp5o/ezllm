package copilotbridge

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// These tests drive the bridge-check surface against a real subprocess stub, so
// the framing, the argv and the child handling are exercised — never the live
// CLI, and never a premium request.

const versionStub = "GitHub Copilot CLI 1.0.105."

// preflightStub answers --version and speaks the handshake plus a created (then
// deleted) session. Everything here is what the static tier must accept.
func preflightStub(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	b.WriteString(`if [ "$1" = "--version" ]; then echo "` + versionStub + `"; exit 0; fi` + "\n")
	emit := func(s string) { fmt.Fprintf(&b, "printf 'Content-Length: %d\\r\\n\\r\\n%%s' '%s'\n", len(s), s) }
	emit(fmt.Sprintf(`{"id":1,"result":{"protocolVersion":%d}}`, channelProtocolVersion))
	emit(`{"id":2,"result":{"sessionId":"s1"}}`)
	emit(`{"id":3,"result":{}}`)
	b.WriteString("cat >/dev/null\n")
	return stubCLI(t, b.String())
}

func TestPreflightAcceptsAWorkingCLI(t *testing.T) {
	bin := preflightStub(t)
	pre, err := RunPreflight(context.Background(), bin, t.TempDir())
	if err != nil {
		t.Fatalf("RunPreflight: %v", err)
	}
	if pre.Version != "1.0.105" {
		t.Errorf("version = %q, want 1.0.105", pre.Version)
	}
	if pre.ProtocolVersion != channelProtocolVersion {
		t.Errorf("protocol = %d, want %d", pre.ProtocolVersion, channelProtocolVersion)
	}
}

// The release that matter most: a channel at another protocol version is the
// undocumented-surface break this check exists for.
func TestPreflightRefusesAForeignChannelProtocol(t *testing.T) {
	var b strings.Builder
	b.WriteString(`if [ "$1" = "--version" ]; then echo "` + versionStub + `"; exit 0; fi` + "\n")
	emit := func(s string) { fmt.Fprintf(&b, "printf 'Content-Length: %d\\r\\n\\r\\n%%s' '%s'\n", len(s), s) }
	emit(`{"id":1,"result":{"protocolVersion":99}}`)
	b.WriteString("cat >/dev/null\n")
	bin := stubCLI(t, b.String())

	_, err := RunPreflight(context.Background(), bin, t.TempDir())
	if err == nil {
		t.Fatal("a protocol-99 channel passed the preflight")
	}
	if !strings.Contains(err.Error(), "protocol 99") {
		t.Errorf("err = %v, want it to name the protocol it found", err)
	}
}

// A refused session is a login that does not work, and it must be reported as
// that — not as a broken channel.
func TestPreflightReportsALoginThatCannotCreateASession(t *testing.T) {
	var b strings.Builder
	b.WriteString(`if [ "$1" = "--version" ]; then echo "` + versionStub + `"; exit 0; fi` + "\n")
	emit := func(s string) { fmt.Fprintf(&b, "printf 'Content-Length: %d\\r\\n\\r\\n%%s' '%s'\n", len(s), s) }
	emit(fmt.Sprintf(`{"id":1,"result":{"protocolVersion":%d}}`, channelProtocolVersion))
	emit(`{"id":2,"error":{"code":-32000,"message":"Not logged in. Run copilot login."}}`)
	b.WriteString("cat >/dev/null\n")
	bin := stubCLI(t, b.String())

	_, err := RunPreflight(context.Background(), bin, t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "login") {
		t.Fatalf("err = %v, want a login problem", err)
	}
}

func TestPreflightRefusesAMissingBinary(t *testing.T) {
	if _, err := RunPreflight(context.Background(), filepath.Join(t.TempDir(), "nope"), t.TempDir()); err == nil {
		t.Fatal("a missing binary passed the preflight")
	}
}

// liveStub answers each turn from a state file: the first child reports a tool
// batch, later children report text — which is the shape of a real tool loop.
func liveStub(t *testing.T, toolNames []string) string {
	t.Helper()
	dir := t.TempDir()
	count := filepath.Join(dir, "n")
	var b strings.Builder
	b.WriteString(`if [ "$1" = "--version" ]; then echo "` + versionStub + `"; exit 0; fi` + "\n")
	b.WriteString(`n=$(cat ` + count + ` 2>/dev/null || echo 0); echo $((n+1)) > ` + count + "\n")
	emit := func(s string) { fmt.Fprintf(&b, "printf 'Content-Length: %d\\r\\n\\r\\n%%s' '%s'\n", len(s), s) }
	emit(fmt.Sprintf(`{"id":1,"result":{"protocolVersion":%d}}`, channelProtocolVersion))

	var calls []string
	for i, n := range toolNames {
		calls = append(calls, fmt.Sprintf(`{"name":%q,"toolCallId":"call_%d","arguments":{"city":"Kuala Lumpur"}}`, n, i))
	}
	batched := `{"type":"assistant.message","data":{"content":"","toolRequests":[` + strings.Join(calls, ",") + `]}}`
	answered := `{"type":"assistant.message","data":{"content":"It is 31 degrees in Kuala Lumpur.","model":"gpt-6.1-sol"}}`
	b.WriteString(`if [ "$n" = "0" ]; then` + "\n")
	emit(`{"id":2,"result":{"sessionId":"s1"}}`)
	emit(`{"id":3,"result":{"messageId":"m1"}}`)
	emit(`{"method":"session.event","params":{"sessionId":"s1","event":` + batched + `}}`)
	b.WriteString(`else` + "\n")
	// The replay carries a tool history, so the bridge first asks whether the
	// CLI can import it: this one is CLI 1.0.114, which cannot.
	emit(`{"id":2,"error":{"code":-32601,"message":"Unhandled method session.history.importConversation"}}`)
	emit(`{"id":3,"result":{"sessionId":"s1"}}`)
	emit(`{"id":4,"result":{"messageId":"m1"}}`)
	emit(`{"method":"session.event","params":{"sessionId":"s1","event":` + answered + `}}`)
	b.WriteString("fi\n")
	emit(`{"method":"session.event","params":{"sessionId":"s1","event":{"type":"session.usage_checkpoint","data":{"totalNanoAiu":960000.0,"totalPremiumRequests":1,"accountingSnapshot":{"totalPremiumRequestCost":1.0,"tokenDetails":{"input":{"tokenCount":71},"cache_read":{"tokenCount":0},"cache_write":{"tokenCount":0},"output":{"tokenCount":5}}}}}}}`)
	emit(`{"method":"session.event","params":{"sessionId":"s1","event":{"type":"session.idle","data":{}}}}`)
	b.WriteString("cat >/dev/null\n")
	return stubCLI(t, b.String())
}

func liveRunner(t *testing.T, bin string) *Runner {
	t.Helper()
	return &Runner{Bin: bin, Home: t.TempDir(), Timeout: 20 * time.Second}
}

func TestLiveToolsAcceptsARealBatch(t *testing.T) {
	bin := liveStub(t, []string{"weather", "clock"})
	if err := LiveTools(context.Background(), liveRunner(t, bin), "auto"); err != nil {
		t.Fatalf("LiveTools: %v", err)
	}
}

// An undeclared tool coming back is exactly the failure the channel has to make
// impossible: the CLI's own tools must never reach a caller.
func TestLiveToolsRefusesAnUndeclaredTool(t *testing.T) {
	bin := liveStub(t, []string{"bash"})
	err := LiveTools(context.Background(), liveRunner(t, bin), "auto")
	if err == nil || !strings.Contains(err.Error(), "never declared") {
		t.Fatalf("err = %v, want an undeclared-tool refusal", err)
	}
}

// A model that calls nothing leaves the batch path unproven, and the check must
// say so rather than pass on the replay turn.
func TestLiveToolsRefusesAnEmptyBatch(t *testing.T) {
	bin := liveStub(t, nil)
	err := LiveTools(context.Background(), liveRunner(t, bin), "auto")
	if err == nil || !strings.Contains(err.Error(), "asked for no tool") {
		t.Fatalf("err = %v, want an empty-batch refusal", err)
	}
}

// The plain check passes a pong only with token counts. AI credits alone are
// what CLI 1.0.115 to 1.0.121 reported before the bridge read assistant.usage.
func TestLivePlainNeedsTokenCounts(t *testing.T) {
	slim := `{"type":"session.usage_checkpoint","data":{"totalNanoAiu":770000,"totalPremiumRequests":1}}`
	for _, tc := range []struct {
		name   string
		usage  []string // session events after the answer
		wantOK bool
	}{
		{"CLI 1.0.114 checkpoint", []string{`{"type":"session.usage_checkpoint","data":{"totalNanoAiu":960000.0,"totalPremiumRequests":1,"accountingSnapshot":{"totalPremiumRequestCost":1.0,"tokenDetails":{"input":{"tokenCount":9},"cache_read":{"tokenCount":0},"cache_write":{"tokenCount":0},"output":{"tokenCount":1}}}}}`}, true},
		{"per-call tokens", []string{`{"type":"assistant.usage","data":{"model":"claude-haiku-5.5","inputTokens":57,"outputTokens":4,"cacheReadTokens":0,"cacheWriteTokens":0}}`, slim}, true},
		{"AI credits alone", []string{slim}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var b strings.Builder
			b.WriteString(`if [ "$1" = "--version" ]; then echo "` + versionStub + `"; exit 0; fi` + "\n")
			emit := func(s string) { fmt.Fprintf(&b, "printf 'Content-Length: %d\\r\\n\\r\\n%%s' '%s'\n", len(s), s) }
			event := func(e string) { emit(`{"method":"session.event","params":{"sessionId":"s1","event":` + e + `}}`) }
			emit(fmt.Sprintf(`{"id":1,"result":{"protocolVersion":%d}}`, channelProtocolVersion))
			emit(`{"id":2,"result":{"sessionId":"s1"}}`)
			emit(`{"id":3,"result":{"messageId":"m1"}}`)
			event(`{"type":"assistant.message","data":{"content":"pong"}}`)
			for _, e := range tc.usage {
				event(e)
			}
			event(`{"type":"session.idle","data":{}}`)
			b.WriteString("cat >/dev/null\n")
			err := LivePlain(context.Background(), liveRunner(t, stubCLI(t, b.String())), "auto")
			if tc.wantOK && err != nil {
				t.Fatalf("LivePlain: %v", err)
			}
			if !tc.wantOK && (err == nil || !strings.Contains(err.Error(), "no token counts")) {
				t.Fatalf("err = %v, want a token-count refusal", err)
			}
		})
	}
}

// A successful plain answer to a tool prompt must be a refusal, not a nil-error
// dereference in the qualification gate.
func TestLiveToolsRefusesPlainAnswerWithoutPanicking(t *testing.T) {
	bin := liveStub(t, nil)
	body, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(body), "\n")
	length := regexp.MustCompile(`Content-Length: (\d+)`)
	for i, line := range lines {
		if !strings.Contains(line, `"content":"","toolRequests":[]`) {
			continue
		}
		updated := strings.Replace(line, `"content":"","toolRequests":[]`, `"content":"No tool needed","toolRequests":[]`, 1)
		match := length.FindStringSubmatch(line)
		n, _ := strconv.Atoi(match[1])
		lines[i] = length.ReplaceAllString(updated, "Content-Length: "+strconv.Itoa(n+len(updated)-len(line)))
	}
	body = []byte(strings.Join(lines, "\n"))
	if err := os.WriteFile(bin, body, 0o700); err != nil {
		t.Fatal(err)
	}
	err = LiveTools(context.Background(), liveRunner(t, bin), "auto")
	if err == nil || !strings.Contains(err.Error(), "asked for no tool") {
		t.Fatalf("got %v", err)
	}
}

// A CLI hands over to the newest unpacked release unless told not to.
func TestCLIVersionReportsThisBinary(t *testing.T) {
	bin := stubCLI(t, `case "$*" in *--no-auto-update*) echo "GitHub Copilot CLI 1.0.112.";; *) echo "GitHub Copilot CLI 1.0.114.";; esac`)
	if got := CLIVersion(bin); got != "1.0.112" {
		t.Fatalf("version = %q, want the binary's own 1.0.112", got)
	}
}
