package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/c4lyp5o/ezllm/internal/provider"
)

// A NATIVE stream whose upstream sends its own error event and then a clean
// terminal still failed the client: the answer the client received is an
// error, not a completion. streamCopyTap returns no copy error for that
// shape (the upstream's own error frame needs no synthesized one, and
// response.failed / error+message_stop still carry a terminal), so commit
// must read the tap's errored verdict into StreamOutcome — hop health reads
// StreamCompleted(), and an empty outcome passes as delivered. Regression:
// native error-event streams reached the ledger/dispatch as "completed" and
// MarkHopGood fired, so a hop cutting answers with error frames never
// struck, parked, or released a sticky hold. (The translated equivalent,
// streamOutcomeFrom, already returns failed; see translated_outcome_test.go.)
func TestNativeErrorEventStreamOutcomeIsFailed(t *testing.T) {
	cases := []struct {
		name    string
		surface provider.Surface
		path    string
		body    string
		want    string
	}{
		{"chat error object then DONE", provider.SurfaceChat, "/v1/chat/completions",
			"data: {\"error\":{\"message\":\"overloaded\"}}\n\ndata: [DONE]\n\n", StreamOutcomeFailed},
		{"messages error then message_stop", provider.SurfaceAnthropic, "/v1/messages",
			"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"m\",\"content\":[],\"usage\":{\"input_tokens\":3,\"output_tokens\":0}}}\n\n" +
				"event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n" +
				"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n", StreamOutcomeFailed},
		{"responses response.failed", provider.SurfaceResponses, "/v1/responses",
			"event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp_1\",\"status\":\"failed\"}}\n\n", StreamOutcomeFailed},
		{"chat clean DONE stays completed", provider.SurfaceChat, "/v1/chat/completions",
			"data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, tc.body)
			}))
			defer up.Close()
			reqBody := `{"model":"day","stream":true,"messages":[{"role":"user","content":"hi"}]}`
			if tc.surface == provider.SurfaceResponses {
				reqBody = `{"model":"day","stream":true,"input":"hi"}`
			}
			req, body := reqWithBody(reqBody)
			req.URL.Path = tc.path
			rt := textRoute(up.URL, "day")
			rt.Surface = tc.surface
			rec := httptest.NewRecorder()
			_, res, err := newDispatcher().ForwardCandidates(context.Background(), rec, req, []Route{rt}, body)
			if err != nil {
				t.Fatal(err)
			}
			if res.StreamOutcome != tc.want {
				t.Fatalf("stream outcome = %q, want %q (StreamCompleted=%v); client saw:\n%s", res.StreamOutcome, tc.want, res.StreamCompleted(), rec.Body.String())
			}
			if tc.want == StreamOutcomeFailed && res.StreamCompleted() {
				t.Fatal("an error-event stream must not read as completed to hop health")
			}
		})
	}
}
