package copilotbridge

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Pictures another provider may take fail over; broken ones end the request.
func TestImageLimitsAreCodedForFailover(t *testing.T) {
	good := imageFixture(t, false)
	for name, c := range map[string]struct {
		urls         []string
		role, detail string
		code         string
	}{
		"remote":    {[]string{"https://example.com/a.png"}, "user", "", "chat_content_unsupported"},
		"webp":      {[]string{strings.Replace(good, "image/png", "image/webp", 1)}, "user", "", "chat_content_unsupported"},
		"five":      {[]string{good, good, good, good, good}, "user", "", "chat_content_unsupported"},
		"detail":    {[]string{good}, "user", "high", "chat_content_unsupported"},
		"tool role": {[]string{good}, "tool", "", "chat_content_unsupported"},
		"broken":    {[]string{"data:image/png;base64,!!"}, "user", "", "invalid_request"},
	} {
		_, err := ParseRequest(imageRequest(c.urls, c.role, c.detail))
		var u Unsupported
		if !errors.As(err, &u) || u.Code != c.code {
			t.Errorf("%s: err = %v (code %q), want code %q", name, err, u.Code, c.code)
		}
		if strings.Count(u.Error(), "copilot-bridge:") != 1 {
			t.Errorf("%s: message %q", name, u.Error())
		}
	}
}

func TestTooLongPromptIsTheClients400(t *testing.T) {
	for _, words := range []string{
		"prompt token count of 200001 exceeds the limit of 128000",
		"model max prompt tokens exceeded",
		"prompt is too long: 1000001 tokens > 1000000 maximum",
	} {
		rec := httptest.NewRecorder()
		(&Server{}).writeErr(rec, ClassifyExit(errors.New("exit 1"), words))
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"context_length_exceeded"`) {
			t.Errorf("%q: %d %s", words, rec.Code, rec.Body)
		}
	}
}

// Every child starts in the bridge's own empty folder, not the shared temp
// folder, where a CLI would read instruction files anyone may have left. The
// folder comes back if a cleaner took it, and goes when the bridge stops.
func TestChannelRunsInItsOwnFolder(t *testing.T) {
	for _, warm := range []bool{false, true} {
		where := filepath.Join(t.TempDir(), "cwd")
		r := &Runner{Bin: stubCLI(t, "pwd > "+where+"\nexit 1"), WarmPool: warm}
		r.init()
		if err := os.RemoveAll(r.workDir); err != nil {
			t.Fatal(err)
		}
		_, _ = r.RunChannel(context.Background(), ChannelTurn{Model: "auto", Prompt: "x"}, nil)
		got, err := os.ReadFile(where)
		if err != nil {
			t.Fatalf("warm=%v: the CLI never started: %v", warm, err)
		}
		if strings.TrimSpace(string(got)) != r.workDir {
			t.Errorf("warm=%v: cwd = %s, want %s", warm, got, r.workDir)
		}
		r.Close()
		if _, err := os.Stat(r.workDir); !os.IsNotExist(err) {
			t.Errorf("warm=%v: the folder outlived the bridge", warm)
		}
	}
}

func TestVersionCheckHidesTheMasterKey(t *testing.T) {
	t.Setenv("EZLLM_MASTER_KEY", "secret")
	if v := CLIVersion(stubCLI(t, `[ -z "$EZLLM_MASTER_KEY" ] && echo "GitHub Copilot CLI 1.0.105."`)); v != "1.0.105" {
		t.Fatalf("version = %q: the CLI saw the master key", v)
	}
}

// One id the bridge cannot serve must not hide every other model.
func TestCatalogLeavesOutAnUnusableID(t *testing.T) {
	msg := func(body string) string {
		return fmt.Sprintf("printf 'Content-Length: %d\\r\\n\\r\\n%s'\n", len(body), body)
	}
	bin := stubCLI(t, msg(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":4}}`)+
		msg(`{"jsonrpc":"2.0","id":2,"result":{"models":[{"id":"good-model"},{"id":"bad model"}]}}`)+"cat >/dev/null")
	r := &Runner{Bin: bin}
	defer r.Close()
	models, err := r.ListModels(context.Background())
	if err != nil || len(models) != 2 || models[1].ID != "good-model" {
		t.Fatalf("models = %+v, err = %v", models, err)
	}
}
