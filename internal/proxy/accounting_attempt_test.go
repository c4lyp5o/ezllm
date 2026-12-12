package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestAccountingAttemptBudgetPreservesSpend(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(503)
		io.WriteString(w, `{"error":{"message":"failed after work"},"usage":{"prompt_tokens":100,"completion_tokens":42}}`)
	}))
	defer up.Close()
	d := newDispatcher()
	d.SetRetries(5)
	d.SetAttemptBudget(1)
	req, body := reqWithBody(`{"model":"m","messages":[]}`)
	rt := textRoute(up.URL, "m")
	rt.Account.ID = 9
	rt.KeyID = 12
	_, res, err := d.ForwardCandidates(context.Background(), httptest.NewRecorder(), req, []Route{rt}, body)
	if err == nil || res.UpstreamAttempts != 1 || len(res.DiscardedUsage) != 1 {
		t.Fatalf("budget contract: err=%v attempts=%d debits=%+v", err, res.UpstreamAttempts, res.DiscardedUsage)
	}
	c := res.DiscardedUsage[0]
	if c.TokensIn != 100 || c.TokensOut != 42 || c.AccountID != 9 || c.KeyID != 12 || res.Usage != nil {
		t.Fatalf("lost or double-counted debit: %+v", res)
	}
}

// A retryable upstream that sends headers then stalls its body must not
// hold failover open: discardAttempt drains under drainGrace and closes
// the body, after which the next hop (or the final error) proceeds.
func TestDiscardAttemptStalledBodyDoesNotBlockFailover(t *testing.T) {
	old := drainGrace
	drainGrace = 200 * time.Millisecond
	t.Cleanup(func() { drainGrace = old })
	oldPeek := peekGrace
	peekGrace = 200 * time.Millisecond
	t.Cleanup(func() { peekGrace = oldPeek })

	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-release // body never completes on its own
	}))
	defer func() {
		close(release)
		up.Close()
	}()
	d := newDispatcher()
	d.SetRetries(1)
	req, body := reqWithBody(`{"model":"m","messages":[]}`)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _, _ = d.ForwardCandidates(context.Background(), httptest.NewRecorder(), req, []Route{textRoute(up.URL, "m")}, body)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		buf := make([]byte, 1<<20)
		n := runtime.Stack(buf, true)
		t.Fatalf("failover stalled on a held-open response body:\n%s", buf[:n])
	}
}

func TestAccountingDiscardDoesNotInventSpend(t *testing.T) {
	led := &attemptLedger{}
	rt := textRoute("http://unused.invalid", "m")
	resp := &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader(`{"error":{"message":"no reported usage"}}`)), Header: make(http.Header)}
	discardAttempt(context.Background(), resp, rt, Result{Status: 503}, time.Now(), led)
	if len(led.spent) != 0 {
		t.Fatalf("invented usage: %+v", led.spent)
	}
}
