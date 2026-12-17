package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/c4lyp5o/ezllm/internal/provider"
)

func TestUpstreamRequestID(t *testing.T) {
	for _, tc := range []struct {
		name string
		h    map[string]string
		want string
	}{
		{"anthropic wins", map[string]string{"request-id": "a", "x-request-id": "b", "cf-ray": "c"}, "a"},
		{"openai", map[string]string{"x-request-id": "b", "cf-ray": "c"}, "b"},
		{"cloudflare only", map[string]string{"cf-ray": "c"}, "cf-ray:c"},
		{"none", nil, ""},
		{"clipped", map[string]string{"x-request-id": strings.Repeat("x", 500)}, strings.Repeat("x", maxRequestID)},
	} {
		h := http.Header{}
		for k, v := range tc.h {
			h.Set(k, v)
		}
		if got := upstreamRequestID(h); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

// idStub answers each call with the next status and request id.
func idStub(t *testing.T, ids []string, statuses []int) *httptest.Server {
	t.Helper()
	n := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		i := min(n, len(ids)-1)
		n++
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("x-request-id", ids[i])
		w.WriteHeader(statuses[i])
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	t.Cleanup(s.Close)
	return s
}

// A same-hop retry and a failed-over hop both keep their ids; the served
// response's id stands alone.
func TestRequestIDsAcrossRetryAndFailover(t *testing.T) {
	first := idStub(t, []string{"req-retry", "req-hop1"}, []int{503, 429})
	second := idStub(t, []string{"req-served"}, []int{200})
	d := newDispatcher()
	d.SetRetries(1)
	req, body := reqWithBody(`{"model":"combo"}`)
	routes := []Route{textRoute(first.URL, "one"), textRoute(second.URL, "two")}
	_, res, err := d.ForwardCandidates(req.Context(), httptest.NewRecorder(), req, routes, body)
	if err != nil {
		t.Fatal(err)
	}
	if res.UpstreamRequestID != "req-served" {
		t.Errorf("served id = %q", res.UpstreamRequestID)
	}
	want := "test/one 503 req-retry; test/one 429 req-hop1"
	if res.FailedRequestIDs != want {
		t.Errorf("failed ids = %q, want %q", res.FailedRequestIDs, want)
	}
}

// When every hop fails, the committed error's id is the served one, not listed
// among the failures.
func TestRequestIDsAllHopsFailed(t *testing.T) {
	first := idStub(t, []string{"req-a"}, []int{429})
	second := idStub(t, []string{"req-b"}, []int{429})
	req, body := reqWithBody(`{"model":"combo"}`)
	routes := []Route{textRoute(first.URL, "one"), textRoute(second.URL, "two")}
	_, res, err := newDispatcher().ForwardCandidates(req.Context(), httptest.NewRecorder(), req, routes, body)
	if err != nil {
		t.Fatal(err)
	}
	if res.UpstreamRequestID != "req-b" || res.FailedRequestIDs != "test/one 429 req-a" {
		t.Errorf("served %q, failed %q", res.UpstreamRequestID, res.FailedRequestIDs)
	}
}

// The single-route path records the id too.
func TestRequestIDSingleRoute(t *testing.T) {
	s := idStub(t, []string{"req-only"}, []int{200})
	req, body := reqWithBody(`{"model":"m"}`)
	res, err := newDispatcher().Forward(req.Context(), httptest.NewRecorder(), req, testRoute(s.URL, provider.SurfaceChat), body)
	if err != nil {
		t.Fatal(err)
	}
	if res.UpstreamRequestID != "req-only" || res.FailedRequestIDs != "" {
		t.Errorf("served %q, failed %q", res.UpstreamRequestID, res.FailedRequestIDs)
	}
}
