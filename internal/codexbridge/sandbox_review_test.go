package codexbridge

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/c4lyp5o/ezllm/internal/bridgeutil"
)

func writeFile(t *testing.T, path, text string, mode os.FileMode) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), mode); err != nil {
		t.Fatal(err)
	}
	return path
}

// The exec fallback is a Codex child like any other: same walls.
func TestExecFallbackCannotEscapeEither(t *testing.T) {
	requireLandlock(t)
	r, home := fakeRunner(t, "write_probe")
	r.Channel = ChannelExec
	r.Sandbox = &Sandbox{Helper: os.Args[0]}
	outside := t.TempDir()
	secret := writeFile(t, filepath.Join(outside, "master.key"), "s3cret", 0o600)
	escape := filepath.Join(outside, "escaped.txt")
	writeFile(t, filepath.Join(home, "probe_target"), escape+"\n"+secret, 0o600)
	if res, err := r.Run(context.Background(), simpleRequest(), nil); err != nil || res.Text != "Bonjour !" {
		t.Fatalf("a sandboxed exec must still answer: %q %v", res.Text, err)
	}
	b, err := os.ReadFile(filepath.Join(home, "probe_result.json"))
	if err != nil || strings.Count(string(b), "permission denied") != 2 {
		t.Fatalf("escape attempts: %s (%v), want both denied", b, err)
	}
}

// run starts a script as the CLI inside the real domain and returns its output.
func runConfined(t *testing.T, script, bin, codexHome string) string {
	t.Helper()
	writeFile(t, bin, "#!/bin/sh\n"+script+"\n", 0o755)
	name, args := (&Sandbox{Helper: os.Args[0]}).wrap(bin, nil, t.TempDir(), codexHome)
	out, _ := exec.Command(name, args...).CombinedOutput()
	return string(out)
}

// A CLI kept in ~/bin or straight in the home folder opens neither the home
// nor the logins in it.
func TestTheCLIsPlaceDoesNotOpenTheHome(t *testing.T) {
	requireLandlock(t)
	for name, rel := range map[string]string{"in ~/bin": "bin/codex", "in ~": "codex"} {
		home := t.TempDir()
		t.Setenv("HOME", home)
		secret := writeFile(t, filepath.Join(home, ".ssh", "id"), "topsecret", 0o600)
		login := filepath.Join(home, ".codex-sub")
		if err := os.Mkdir(login, 0o700); err != nil {
			t.Fatal(err)
		}
		out := runConfined(t, "echo started; cat "+secret, filepath.Join(home, rel), login)
		if !strings.Contains(out, "started") || strings.Contains(out, "topsecret") {
			t.Errorf("%s: %q", name, out)
		}
	}
}

// A release keeps the folder above bin/: codex-path/ is beside it.
func TestAReleaseKeepsItsRoot(t *testing.T) {
	root := t.TempDir()
	bin := writeFile(t, filepath.Join(root, "bin", "codex"), "x", 0o755)
	if got := binRoot(bin); got != filepath.Join(root, "bin") {
		t.Errorf("a plain folder: %s", got)
	}
	writeFile(t, filepath.Join(root, "codex-package.json"), "{}", 0o600)
	if got := binRoot(bin); got != root {
		t.Errorf("a release: %s", got)
	}
	if got := binRoot("/x/node_modules/@openai/codex/bin/codex.js"); got != "/x/node_modules/@openai/codex" {
		t.Errorf("an npm package: %s", got)
	}
}

// The operator's own certificates reach the child that is told to use them.
func TestCustomCertificatesAreReadable(t *testing.T) {
	requireLandlock(t)
	certs := t.TempDir()
	file := writeFile(t, filepath.Join(certs, "ca.pem"), "MY-CA", 0o600)
	dir := filepath.Join(certs, "dir")
	one := writeFile(t, filepath.Join(dir, "one.pem"), "ONE-CA", 0o600)
	t.Setenv("SSL_CERT_FILE", file)
	t.Setenv("SSL_CERT_DIR", "/etc/ssl/certs"+string(os.PathListSeparator)+dir)
	out := runConfined(t, "cat "+file+" "+one, filepath.Join(t.TempDir(), "codex"), t.TempDir())
	if !strings.Contains(out, "MY-CA") || !strings.Contains(out, "ONE-CA") {
		t.Errorf("the child read %q", out)
	}
	t.Setenv("SSL_CERT_FILE", "")
	t.Setenv("SSL_CERT_DIR", "/etc/ssl/certs")
	if got := trustAccess(); slices.Contains(got, "/etc/ssl/certs") {
		t.Errorf("a folder already open is listed again: %v", got)
	}
}

// A launcher whose real program keeps the output open cannot hold the start.
func TestCheckCommandEndsWithItsDeadline(t *testing.T) {
	bin := writeFile(t, filepath.Join(t.TempDir(), "cli"), "#!/bin/sh\nsleep 60 &\nwait\n", 0o755)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	began := time.Now()
	if _, err := bridgeutil.CheckCommand(ctx, bin).CombinedOutput(); err == nil || time.Since(began) > 10*time.Second {
		t.Fatalf("after %s: %v", time.Since(began), err)
	}
}

// The same when that program left the process group, where the kill misses it.
func TestCheckCommandLeavesADetachedChildBehind(t *testing.T) {
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("no setsid here")
	}
	bin := writeFile(t, filepath.Join(t.TempDir(), "cli"), "#!/bin/sh\nsetsid sleep 15 &\nwait\n", 0o755)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	began := time.Now()
	if _, err := bridgeutil.CheckCommand(ctx, bin).CombinedOutput(); err == nil || time.Since(began) > 10*time.Second {
		t.Fatalf("after %s: %v", time.Since(began), err)
	}
}

func TestNotLoggedInIsNotLoggedIn(t *testing.T) {
	home := t.TempDir()
	writeFile(t, filepath.Join(home, "auth.json"), "{}", 0o600)
	var features strings.Builder
	for _, f := range LockdownFeatures {
		features.WriteString(f + " stable false\n")
	}
	script := `case "$*" in
*--version*) echo codex-cli 1.0.0;;
*"features list"*) cat <<'F'
` + features.String() + `F
;;
*generate-json-schema*) for a; do d=$a; done; mkdir -p "$d"; echo '"initialize" "thread/start" "turn/start" "model/list" "account/rateLimits/read"' > "$d/ClientRequest.json"; echo '"item/agentMessage/delta" "turn/completed" "thread/tokenUsage/updated" "error"' > "$d/ServerNotification.json";;
*"login status"*) echo "Not logged in";;
esac`
	bin := writeFile(t, filepath.Join(t.TempDir(), "codex"), "#!/bin/sh\n"+script+"\n", 0o755)
	if _, err := RunPreflight(context.Background(), bin, home); err == nil || !strings.Contains(err.Error(), "login check failed") {
		t.Fatalf("err = %v, want the login check to fail", err)
	}
}
