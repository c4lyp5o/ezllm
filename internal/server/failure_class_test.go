package server

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/c4lyp5o/ezllm/internal/proxy"
)

// The hold-until-failure release rule (operator decision 2026-10-13): only a
// failure that is the HOP's fault releases the block. A 4xx is the caller's
// payload or model id and must keep the hold, or a single bad request would
// rotate away from a perfectly healthy hop.

func TestHopAttributableFailure(t *testing.T) {
	cases := []struct {
		name       string
		res        proxy.Result
		ferr       error
		clientGone bool
		want       bool
	}{
		{"delivered 200", proxy.Result{Status: 200}, nil, false, false},
		{"redirect", proxy.Result{Status: 302}, nil, false, false},
		{"bad request is the caller's fault", proxy.Result{Status: 400}, nil, false, false},
		{"not found is the caller's model id", proxy.Result{Status: 404}, nil, false, false},
		{"rate limited is the hop's budget", proxy.Result{Status: 429}, nil, false, true},
		{"server error is the hop", proxy.Result{Status: 500}, nil, false, true},
		{"bad gateway is the hop", proxy.Result{Status: 502}, nil, false, true},
		{"transport error never reached a body", proxy.Result{Status: 0}, errors.New("dial: refused"), false, true},
		{"stream completed", proxy.Result{Status: 200, StreamOutcome: proxy.StreamOutcomeCompleted}, nil, false, false},
		{"stream failed late", proxy.Result{Status: 200, StreamOutcome: proxy.StreamOutcomeFailed}, nil, false, true},
		{"stream truncated", proxy.Result{Status: 200, StreamOutcome: proxy.StreamOutcomeTruncated}, nil, false, true},
		// The caller hanging up is never the hop's fault: no release.
		{"client cancelled before commit", proxy.Result{Status: 0}, context.Canceled, true, false},
		{"client hung up mid-stream", proxy.Result{Status: 200, Committed: true}, errors.New("client write: broken pipe"), true, false},
		{"client hung up, stream cut short", proxy.Result{Status: 200, StreamOutcome: proxy.StreamOutcomeTruncated}, nil, true, false},
	}
	for _, c := range cases {
		if got := hopAttributableFailure(c.res, c.ferr, c.clientGone); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

// The capture must reach the LEDGER: a request carrying a forwarded address
// lands in calls.ip, and a request without any address info lands empty —
// the column must never be filled with a guess.
func TestRequestIPStoredInLedger(t *testing.T) {
	fake := &fakeUpstream{}
	// httptest requests come from 192.0.2.1: that is "the proxy" here.
	h := newHarness(t, fake.handler(), func(o *Options) {
		o.TrustedProxies = mustProxies(t, "192.0.2.0/24")
	})
	send := func(remote string, headers map[string]string) string {
		t.Helper()
		req := httptest.NewRequest("POST", "/v1/chat/completions",
			strings.NewReader(`{"model":"up/gpt-6-luna","messages":[{"role":"user","content":"hi"}],"max_tokens":8}`))
		req.Header.Set("Authorization", "Bearer tok-infer")
		req.Header.Set("Content-Type", "application/json")
		if remote != "" {
			req.RemoteAddr = remote
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.handler.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
		}
		if err := h.db.Flush(); err != nil {
			t.Fatal(err)
		}
		rows, err := h.db.RecentCalls(context.Background(), 1)
		if err != nil || len(rows) != 1 {
			t.Fatalf("rows=%d err=%v", len(rows), err)
		}
		return rows[0].IP
	}

	// Through the trusted proxy: the address the proxy appended, not the
	// client's own claim on the left.
	if got := send("", map[string]string{"X-Forwarded-For": "1.2.3.4, 198.51.100.7"}); got != "198.51.100.7" {
		t.Errorf("ledger ip = %q, want the address the trusted proxy appended", got)
	}
	// No header: the socket peer.
	if got := send("10.0.0.7:4242", nil); got != "10.0.0.7" {
		t.Errorf("ledger ip = %q, want the socket peer when no header exists", got)
	}
	// X-Real-IP is never believed, even from the trusted proxy.
	if got := send("", map[string]string{"X-Real-Ip": "203.0.113.44", "X-Forwarded-For": "198.51.100.9"}); got != "198.51.100.9" {
		t.Errorf("ledger ip = %q, want X-Forwarded-For, not X-Real-IP", got)
	}
	// A direct caller cannot write its own address into the ledger.
	if got := send("203.0.113.50:5555", map[string]string{"X-Real-Ip": "203.0.113.44", "X-Forwarded-For": "198.51.100.9"}); got != "203.0.113.50" {
		t.Errorf("ledger ip = %q, want the socket peer of an untrusted caller", got)
	}
}
