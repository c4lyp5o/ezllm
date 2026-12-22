package proxy

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/c4lyp5o/ezllm/internal/provider"
)

// The key a caller signs in to ezllm with never reaches a provider, whichever
// header its SDK puts it in. x-goog-api-key is how Gemini apps send it.
func TestCallerKeyNeverReachesTheProvider(t *testing.T) {
	var got http.Header
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer up.Close()
	req, body := reqWithBody(`{"model":"m","messages":[]}`)
	for _, h := range []string{"Authorization", "X-Api-Key", "X-Goog-Api-Key", "Api-Key", "Cookie", "Proxy-Authorization"} {
		req.Header.Set(h, "ezllm-caller-secret")
	}
	if _, _, err := newDispatcher().ForwardCandidates(context.Background(), httptest.NewRecorder(), req, []Route{textRoute(up.URL, "m")}, body); err != nil {
		t.Fatal(err)
	}
	for k, vs := range got {
		if strings.Contains(strings.Join(vs, " "), "ezllm-caller-secret") {
			t.Errorf("%s carried the caller's ezllm key to the provider", k)
		}
	}
}

// Java's HttpClient offers an h2c upgrade on every plain-HTTP request. That is
// about its connection to ezllm; repeated to an HTTP/2 provider, Go refuses
// to send the request at all.
func TestConnectionHeadersStayOnTheirHop(t *testing.T) {
	var got http.Header
	up := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	up.EnableHTTP2 = true
	up.StartTLS()
	defer up.Close()
	req, body := reqWithBody(`{"model":"m","messages":[]}`)
	req.Header.Set("Connection", "Upgrade, HTTP2-Settings, X-Hop")
	req.Header.Set("Upgrade", "h2c")
	req.Header.Set("HTTP2-Settings", "AAEAAEAAAAIAAAAB")
	req.Header.Set("X-Hop", "1")
	req.Header.Set("Openai-Beta", "kept")
	rec := httptest.NewRecorder()
	d := NewDispatcher(up.Client(), provider.NewRegistry(up.Client()))
	d.SetRetries(0)
	if _, _, err := d.ForwardCandidates(context.Background(), rec, req, []Route{textRoute(up.URL, "m")}, body); err != nil {
		t.Fatalf("the provider was never reached: %v", err)
	}
	if got.Get("Openai-Beta") != "kept" {
		t.Error("an ordinary header was dropped")
	}
	for _, h := range []string{"Upgrade", "Http2-Settings", "X-Hop"} {
		if got.Get(h) != "" {
			t.Errorf("%s reached the provider", h)
		}
	}
}

// Headers in which a provider speaks for its own site must not speak for
// ezllm's: a second Access-Control-Allow-Origin makes a browser refuse the
// answer, and HSTS would bind the operator's own domain.
func TestProviderSiteHeadersAreNotRepeated(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, h := range []string{"Access-Control-Allow-Origin", "Access-Control-Expose-Headers", "Strict-Transport-Security", "Alt-Svc", "Content-Security-Policy", "Nel", "Report-To", "Reporting-Endpoints"} {
			w.Header().Set(h, "upstream")
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Request-Id", "req_1")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer up.Close()
	req, body := reqWithBody(`{"model":"m","messages":[]}`)
	rec := httptest.NewRecorder()
	rec.Header().Set("Access-Control-Allow-Origin", "https://app.example.com")
	if _, _, err := newDispatcher().ForwardCandidates(context.Background(), rec, req, []Route{textRoute(up.URL, "m")}, body); err != nil {
		t.Fatal(err)
	}
	for k, vs := range rec.Header() {
		if strings.Contains(strings.Join(vs, " "), "upstream") {
			t.Errorf("%s: %v came from the provider", k, vs)
		}
	}
	if rec.Header().Get("X-Request-Id") != "req_1" {
		t.Error("the provider's request id was lost")
	}
}

// A picture's base64 is not text: a model reads it as a few thousand tokens at
// most. Counted by the byte, one screenshot outgrew a 200k window.
func TestContextFilterDoesNotCountMediaAsText(t *testing.T) {
	up := upstub(t, http.StatusOK, `{"ok":true}`)
	defer up.Close()
	blob := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("\x89PNG\x00\xfe", 200_000)))
	for name, part := range map[string]string{
		"chat image":      `{"type":"image_url","image_url":{"url":"data:image/png;base64,` + blob + `"}}`,
		"anthropic image": `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + blob + `"}}`,
		"audio":           `{"type":"input_audio","input_audio":{"data":"` + blob + `","format":"wav"}}`,
		"responses image": `{"type":"input_image","image_url":"data:image/png;base64,` + blob + `"}`,
	} {
		rt := textRoute(up.URL, "m")
		rt.Account.MaxContextTokens = 200_000
		req, body := reqWithBody(`{"model":"m","messages":[{"role":"user","content":[` + part + `]}]}`)
		if _, _, err := newDispatcher().ForwardCandidates(context.Background(), httptest.NewRecorder(), req, []Route{rt}, body); err != nil {
			t.Errorf("%s refused: %v", name, err)
		}
	}
	// An uploaded file is not a prompt at all.
	rt := textRoute(up.URL, "whisper")
	rt.Surface, rt.Account.MaxContextTokens = provider.SurfaceAudioSTT, 1000
	form := "--b\r\nContent-Disposition: form-data; name=\"model\"\r\n\r\nm\r\n--b\r\nContent-Disposition: form-data; name=\"file\"; filename=\"a.wav\"\r\n\r\n" + strings.Repeat("a", 100_000) + "\r\n--b--\r\n"
	req := httptest.NewRequest("POST", "/v1/audio/transcriptions", strings.NewReader(form))
	if _, _, err := newDispatcher().ForwardCandidates(context.Background(), httptest.NewRecorder(), req, []Route{rt}, []byte(form)); err != nil {
		t.Errorf("an audio upload was refused: %v", err)
	}
	// Long text that merely sits in a "data" field still counts.
	rt = textRoute(up.URL, "m")
	rt.Account.MaxContextTokens = 1000
	req, body := reqWithBody(`{"model":"m","messages":[{"role":"user","content":"` + strings.Repeat("plain words ", 1000) + `"}]}`)
	_, _, err := newDispatcher().ForwardCandidates(context.Background(), httptest.NewRecorder(), req, []Route{rt}, body)
	var tooLong *RequestTooLong
	if !errors.As(err, &tooLong) || tooLong.Max != 1000 {
		t.Errorf("err = %v, want RequestTooLong with the largest window", err)
	}
}
