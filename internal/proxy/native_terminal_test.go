package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/c4lyp5o/ezllm/internal/provider"
)

func TestNativeStreamRequiresTerminalEvent(t *testing.T) {
	cases := []struct {
		name     string
		surface  provider.Surface
		body     string
		complete bool
		error    string
	}{
		{"chat cut", provider.SurfaceChat, "data: {\"choices\":[]}\n\n", false, "\n\ndata: {\"error\":{\"type\":\"server_error\",\"message\":\"upstream stream ended without a terminal event\"}}\n\n"},
		{"chat done", provider.SurfaceChat, "data: [DONE]\n\n", true, ""},
		{"messages cut", provider.SurfaceAnthropic, "data: {\"type\":\"message_delta\"}\n\n", false, "\n\nevent: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"upstream stream ended without a terminal event\"}}\n\n"},
		{"messages stop", provider.SurfaceAnthropic, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n", true, ""},
		{"responses completed", provider.SurfaceResponses, "data: {\"type\":\"response.completed\"}\n\n", true, ""},
		{"responses incomplete", provider.SurfaceResponses, "data: {\"type\":\"response.incomplete\"}\n\n", true, ""},
		{"responses cut", provider.SurfaceResponses, "data: {\"type\":\"response.output_text.delta\"}\n\n", false, "\n\nevent: error\ndata: {\"type\":\"error\",\"code\":\"server_error\",\"message\":\"upstream stream ended without a terminal event\"}\n\n"},
		{"chat upstream error", provider.SurfaceChat, "data: {\"error\":{\"message\":\"overloaded\"}}\n\n", false, ""},
		{"messages upstream error", provider.SurfaceAnthropic, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n", false, ""},
		{"responses upstream error", provider.SurfaceResponses, "event: error\ndata: {\"type\":\"error\",\"code\":\"server_error\",\"message\":\"boom\"}\n\n", false, ""},
		{"chat error null", provider.SurfaceChat, "data: {\"error\":null,\"choices\":[]}\n\n", false, "\n\ndata: {\"error\":{\"type\":\"server_error\",\"message\":\"upstream stream ended without a terminal event\"}}\n\n"},
		{"chat partial line", provider.SurfaceChat, "data: {\"choices\":", false, "\n\ndata: {\"error\":{\"type\":\"server_error\",\"message\":\"upstream stream ended without a terminal event\"}}\n\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := &http.Response{StatusCode: 200, Header: http.Header{}, Body: http.NoBody}
			resp.Body = httpBody(tc.body)
			rec := httptest.NewRecorder()
			_, _, _, err := newDispatcher().streamCopyTracked(context.Background(), rec, resp, tc.surface, provider.UsageConventionAuto, time.Now(), true)
			if (err == nil) != tc.complete {
				t.Fatalf("error = %v, complete = %v", err, tc.complete)
			}
			if rec.Body.String() != tc.body+tc.error {
				t.Fatalf("stream changed: %q", rec.Body.String())
			}
		})
	}
}

func httpBody(s string) io.ReadCloser { return io.NopCloser(strings.NewReader(s)) }

func TestNativeCleanEOFCutMarksDispatchTruncated(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n")
	}))
	defer up.Close()
	req, body := reqWithBody(`{"model":"day","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	rec := httptest.NewRecorder()
	_, res, err := newDispatcher().ForwardCandidates(context.Background(), rec, req, []Route{textRoute(up.URL, "day")}, body)
	if err != nil {
		t.Fatal(err)
	}
	if res.StreamOutcome != StreamOutcomeTruncated {
		t.Fatalf("stream outcome = %q, want truncated", res.StreamOutcome)
	}
	if !strings.Contains(rec.Body.String(), `"message":"upstream stream ended without a terminal event"`) {
		t.Fatalf("missing client error event: %q", rec.Body.String())
	}
}

func TestNativeStreamDiagnosticSkipsSSEMetadata(t *testing.T) {
	const payload = `{"type":"error","error":{"message":"upstream unavailable"}}`
	const stream = ": keepalive\n\nevent: error\nid: 1\ndata: " + payload + "\n\n"
	resp := &http.Response{StatusCode: http.StatusOK, Body: httpBody(stream)}
	rec := httptest.NewRecorder()
	_, _, first, err := newDispatcher().streamCopyTracked(context.Background(), rec, resp, provider.SurfaceAnthropic, provider.UsageConventionAuto, time.Now(), false)
	if err != nil || string(first) != payload || rec.Body.String() != stream {
		t.Fatalf("first payload = %q, forwarded = %q, error = %v", first, rec.Body.String(), err)
	}
}

// A gateway that labels a plain error body text/event-stream still gets its own
// words into the ledger, not "(empty body)".
func TestNativeStreamDiagnosticKeepsPlainErrorBody(t *testing.T) {
	for _, body := range []string{`{"error":{"message":"quota gone"}}`, "Too many requests: quota gone"} {
		resp := &http.Response{StatusCode: http.StatusTooManyRequests, Body: httpBody(body)}
		rec := httptest.NewRecorder()
		_, _, first, err := newDispatcher().streamCopyTracked(context.Background(), rec, resp, provider.SurfaceChat, provider.UsageConventionAuto, time.Now(), false)
		if err != nil || string(first) != body || rec.Body.String() != body {
			t.Fatalf("first payload = %q, forwarded = %q, error = %v", first, rec.Body.String(), err)
		}
	}
}
