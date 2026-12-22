package server

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/c4lyp5o/ezllm/internal/geminiweb"
)

const geminiWebChat = geminiWebBridgePrefix + "/chat/completions"

// Empty tools and the text format ask for nothing.
func TestWebBridgesTakeEmptyToolsAndTextFormat(t *testing.T) {
	b, id, _ := newBridgeFixture(t, genFrame("hello", true, "c"))
	w := bridgeReq(t, b, "POST", geminiWebChat, `{"model":"gemini-pro","messages":[{"role":"user","content":"x"}],"tools":[],"response_format":{"type":"text"}}`, id)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "hello") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	for in, want := range map[string]bool{"json_object": true, "json_schema": true, "text": false} {
		if webBridgeWantsFormat(map[string]any{"type": in}) != want {
			t.Errorf("format %s: want %v", in, want)
		}
	}
}

// No answer is a failure with a reason, streamed or not.
func TestGeminiWebEmptyAnswerIsAnError(t *testing.T) {
	for _, stream := range []string{"false", "true"} {
		b, id, _ := newBridgeFixture(t, genFrame("", true, "c"))
		w := bridgeReq(t, b, "POST", geminiWebChat, `{"model":"gemini-pro","stream":`+stream+`,"messages":[{"role":"user","content":"x"}]}`, id)
		if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "without an answer") {
			t.Errorf("stream=%s: %d %s", stream, w.Code, w.Body)
		}
	}
}

// An unreachable web app is not a signed-out account.
func TestGeminiWebOutageIsNotADeadLogin(t *testing.T) {
	b, id, up := newBridgeFixture(t, "")
	up.Close()
	for _, path := range []string{geminiWebBridgePrefix + "/models", geminiWebChat} {
		body, method := "", "GET"
		if path == geminiWebChat {
			method, body = "POST", `{"model":"gemini-pro","messages":[{"role":"user","content":"x"}]}`
		}
		if w := bridgeReq(t, b, method, path, body, id); w.Code != http.StatusBadGateway || strings.Contains(w.Body.String(), "authentication_error") {
			t.Errorf("%s: %d %s, want 502", path, w.Code, w.Body)
		}
	}
}

// A session the web app refuses is opened again, and a failed rotation is not
// tried on every request.
func TestGeminiWebRefusedSessionIsReopened(t *testing.T) {
	b, id, _ := newBridgeFixtureGenStatus(t, "", http.StatusBadRequest)
	tries := 0
	b.rotate = func(context.Context, *geminiweb.Client) (string, error) { tries++; return "", errors.New("no") }
	chat := func() int {
		return bridgeReq(t, b, "POST", geminiWebChat, `{"model":"gemini-pro","messages":[{"role":"user","content":"x"}]}`, id).Code
	}
	if code := chat(); code != http.StatusBadGateway {
		t.Fatalf("code = %d", code)
	}
	if len(b.clients) != 0 {
		t.Error("the refused session stayed cached")
	}
	now := time.Now()
	b.now = func() time.Time { return now }
	for range 3 {
		if w := bridgeReq(t, b, "GET", geminiWebBridgePrefix+"/models", "", id); w.Code != http.StatusOK {
			t.Fatalf("models: %d %s", w.Code, w.Body)
		}
	}
	if tries != 2 {
		t.Errorf("rotation tried %d times, want once per session", tries)
	}
	now = now.Add(geminiWebRotateRetry)
	bridgeReq(t, b, "GET", geminiWebBridgePrefix+"/models", "", id)
	if tries != 3 {
		t.Errorf("rotation tried %d times, want one more after a minute", tries)
	}
}
