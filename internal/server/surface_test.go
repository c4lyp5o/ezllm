package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/c4lyp5o/ezllm/internal/ratelimit"
	"github.com/c4lyp5o/ezllm/internal/rules"
)

// failingAuth is a store that cannot answer.
type failingAuth struct{}

func (failingAuth) ClientByToken(context.Context, string) (string, []string, error) {
	return "", nil, errors.New("database is locked")
}

// A store that cannot answer is not a bad key: 401 makes a client drop a good
// key or ask its user to sign in again.
func TestAuthStoreFailureIsNotAnInvalidToken(t *testing.T) {
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {}, func(o *Options) { o.Auth = failingAuth{} })
	code, _, body := h.do("GET", "/v1/models", "tok-infer", "")
	if code != http.StatusServiceUnavailable || strings.Contains(body, "database is locked") {
		t.Fatalf("store failure = %d %s, want 503 without the internal error", code, body)
	}
}

// An endpoint ezllm does not have answers in the API's own error shape, for
// every method, and names itself. It used to be a bare 405 or the dashboard.
func TestUnknownEndpointsAnswerJSON404(t *testing.T) {
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {})
	for _, c := range [][2]string{
		{"POST", "/v1/completions"}, {"GET", "/v1/files"}, {"DELETE", "/v1/files/f1"},
		{"GET", "/v1beta/files"}, {"POST", "/v1beta/files"}, {"GET", "/api/tags"}, {"POST", "/api/chat"},
		{"PUT", "/admin/nothing"},
	} {
		code, _, body := h.do(c[0], c[1], "tok-infer", `{}`)
		if code != http.StatusNotFound || !strings.HasPrefix(body, `{"error":`) || !strings.Contains(body, c[1]) {
			t.Errorf("%s %s = %d %.120s, want a JSON 404 naming it", c[0], c[1], code, body)
		}
	}
	if code, _, body := h.do("GET", "/providers", "", ""); code != 200 || !strings.Contains(strings.ToLower(body), "<!doctype html") {
		t.Errorf("a dashboard page = %d %.60s, want the shell", code, body)
	}
}

// A browser SDK sends headers of its own (the OpenAI one a dozen
// x-stainless-*). One the preflight does not grant blocks the whole call.
func TestCORSPreflightGrantsTheHeadersAskedFor(t *testing.T) {
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {})
	req := httptest.NewRequest("OPTIONS", "/v1/chat/completions", nil)
	req.Header.Set("Origin", "https://app.example.com")
	req.Header.Set("Access-Control-Request-Method", "POST")
	req.Header.Set("Access-Control-Request-Headers", "authorization,x-ezllm-session,x-stainless-lang")
	resp := httptest.NewRecorder()
	h.handler.ServeHTTP(resp, req)
	got := strings.ToLower(resp.Header().Get("Access-Control-Allow-Headers"))
	for _, want := range []string{"authorization", "x-ezllm-session", "x-stainless-lang"} {
		if !strings.Contains(got, want) {
			t.Errorf("Allow-Headers = %q, want %s", got, want)
		}
	}
}

// An IPv6 host owns a whole /64: counting single addresses gave it endless
// guesses, and let it fill the source table and lock everyone else out.
func TestLoginLimiterCountsAnIPv6NetworkOnce(t *testing.T) {
	if a, b := loginSource("2001:db8:1:2::1"), loginSource("2001:db8:1:2:ffff::9"); a != b {
		t.Errorf("one /64 counts as two sources: %s, %s", a, b)
	}
	if a, b := loginSource("2001:db8:1:2::1"), loginSource("2001:db8:1:3::1"); a == b {
		t.Errorf("two /64s share %s", a)
	}
	defer clearLoginAttempts(loginSource("2001:db8:9:9::"))
	for i := range maxLoginAttempts {
		finish, ok := reserveLogin(fmt.Sprintf("2001:db8:9:9::%x", i+1))
		if !ok {
			t.Fatalf("attempt %d refused", i+1)
		}
		finish(true, false)
	}
	if _, ok := reserveLogin("2001:db8:9:9::ffff"); ok {
		t.Error("a new address in the same /64 got more guesses")
	}
	for _, ip := range []string{"203.0.113.7", "not-an-address"} {
		if got := loginSource(ip); got != ip {
			t.Errorf("loginSource(%s) = %s", ip, got)
		}
	}
}

// A panic after the answer started must break the connection. Ending it
// cleanly, with an error object appended, reads as a complete answer.
func TestPanicMidAnswerBreaksTheConnection(t *testing.T) {
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {})
	srv := httptest.NewServer(h.server.WrapForTest(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "data: partial\n\n")
		w.(http.Flusher).Flush()
		panic("mid-stream")
	})))
	defer srv.Close()
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err == nil {
		t.Fatalf("the answer ended cleanly: %q", body)
	}
}

// EZLLM_CORS_ORIGINS takes origins, and refuses what a browser never sends.
func TestParseCORSOrigins(t *testing.T) {
	got, err := ParseCORSOrigins(" https://App.example.com , http://localhost:3000,")
	if err != nil || strings.Join(got, " ") != "https://app.example.com http://localhost:3000" {
		t.Fatalf("got %q, %v", got, err)
	}
	if got, err := ParseCORSOrigins(""); err != nil || len(got) != 0 {
		t.Fatalf("empty = %q, %v; want any origin", got, err)
	}
	for _, bad := range []string{"app.example.com", "https://app.example.com/", "https://a.example.com https://b.example.com"} {
		if _, err := ParseCORSOrigins(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// Revoking a session ends its open live feed, not only its next request.
func TestLiveFeedEndsWithItsSession(t *testing.T) {
	defer func(d time.Duration) { streamHeartbeat = d }(streamHeartbeat)
	streamHeartbeat = 20 * time.Millisecond
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {})
	ctx := context.Background()
	setupDashboard(t, h, "live-feed-password")
	token, err := h.db.DashboardLogin(ctx, "live-feed-password")
	if err != nil {
		t.Fatal(err)
	}
	reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req := httptest.NewRequest("GET", "/admin/stream", nil).WithContext(reqCtx)
	req.AddCookie(&http.Cookie{Name: "ezllm_session", Value: token})
	done := make(chan struct{})
	go func() { h.handler.ServeHTTP(httptest.NewRecorder(), req); close(done) }()
	select {
	case <-done:
		t.Fatal("the feed ended while the session was good")
	case <-time.After(200 * time.Millisecond):
	}
	if err := h.db.RevokeAllDashboardSessions(ctx); err != nil {
		t.Fatal(err)
	}
	<-done
	if reqCtx.Err() != nil {
		t.Fatal("the feed outlived its session")
	}
}

// A request no provider can take is the caller's to fix: 400 with the words
// clients look for before they shorten a chat, and no upstream call.
func TestRequestTooLongIsA400(t *testing.T) {
	calls := 0
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) { calls++ })
	if _, err := h.db.Writer().Exec(`UPDATE accounts SET max_context_tokens=1000`); err != nil {
		t.Fatal(err)
	}
	body := `{"model":"up/gpt-6-luna","messages":[{"role":"user","content":"` + strings.Repeat("words ", 2000) + `"}]}`
	code, _, got := h.do("POST", "/v1/chat/completions", "tok-infer", body)
	if code != http.StatusBadRequest || !strings.Contains(got, `"code":"context_length_exceeded"`) || !strings.Contains(got, "prompt is too long") {
		t.Errorf("too long = %d %s, want 400 context_length_exceeded", code, got)
	}
	if calls != 0 {
		t.Errorf("%d upstream calls for a refused request", calls)
	}
}

// An upload's ledger row carries the session like every other request's, or the
// session's cost leaves it out.
func TestUploadsBelongToTheirSession(t *testing.T) {
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"text":"hi"}`)
	})
	form := "--b\r\nContent-Disposition: form-data; name=\"model\"\r\n\r\nup/gpt-6-luna\r\n--b\r\nContent-Disposition: form-data; name=\"file\"; filename=\"a.wav\"\r\n\r\naaaa\r\n--b--\r\n"
	req := httptest.NewRequest("POST", "/v1/audio/transcriptions", strings.NewReader(form))
	req.Header.Set("Authorization", "Bearer tok-infer")
	req.Header.Set("Content-Type", "multipart/form-data; boundary=b")
	req.Header.Set("X-Ezllm-Session", "s1")
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	if err := h.db.Flush(); err != nil {
		t.Fatal(err)
	}
	var session string
	if err := h.db.Reader().QueryRow(`SELECT COALESCE(session_id,'') FROM calls ORDER BY id DESC LIMIT 1`).Scan(&session); err != nil || session != "s1" {
		t.Fatalf("session = %q, %v (answer %d %s)", session, err, rec.Code, rec.Body)
	}
}

// The ledger's error text is cut between characters, never inside one.
func TestLedgerErrorIsCutOnACharacter(t *testing.T) {
	if got := truncateLedgerErr("a" + strings.Repeat("é", 400)); !utf8.ValidString(got) {
		t.Errorf("cut inside a character: %q", got[500:])
	}
}

// Something the operator turned off is not a gateway fault to retry.
func TestDisabledRouteIsA404(t *testing.T) {
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {})
	for _, q := range []string{`UPDATE accounts SET enabled=0`, `INSERT INTO combos(name,strategy,enabled) VALUES('off','failover',0)`} {
		if _, err := h.db.Writer().Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	for _, model := range []string{"up/gpt-6-luna", "off"} {
		code, _, body := h.do("POST", "/v1/chat/completions", "tok-infer", `{"model":"`+model+`","messages":[]}`)
		if code != http.StatusNotFound || !strings.Contains(body, "is disabled") {
			t.Errorf("%s = %d %s, want 404 naming it", model, code, body)
		}
	}
}

// A refusal that knows when to try again says so in Retry-After, which SDKs
// obey; next_allowed in the body is ezllm's own.
func TestRateRefusalSetsRetryAfter(t *testing.T) {
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[]}`)
	}, func(o *Options) { o.Dispatcher.SetLimiter(ratelimit.New(nil)) })
	if _, err := h.db.Writer().Exec(`UPDATE accounts SET rate_limit=1, rate_window='1h'`); err != nil {
		t.Fatal(err)
	}
	body := `{"model":"up/gpt-6-luna","messages":[]}`
	h.do("POST", "/v1/chat/completions", "tok-infer", body)
	code, hdr, got := h.do("POST", "/v1/chat/completions", "tok-infer", body)
	secs, _ := strconv.Atoi(hdr.Get("Retry-After"))
	if code != http.StatusTooManyRequests || secs < 3500 || secs > 3600 {
		t.Errorf("second request = %d, Retry-After %q: %s", code, hdr.Get("Retry-After"), got)
	}
	rec := httptest.NewRecorder()
	setRetryAfter(rec, time.Time{})
	if rec.Header().Get("Retry-After") != "" {
		t.Error("an unknown time set the header")
	}
}

func TestWindowRefusalSetsRetryAfter(t *testing.T) {
	rec := httptest.NewRecorder()
	writeResolveErr(rec, &rules.Refusal{Reason: rules.Reason{Kind: "window", Detail: "allowed 22:00-06:00", NextAllowed: time.Now().Add(90 * time.Second)}})
	if got := rec.Header().Get("Retry-After"); got != "90" {
		t.Errorf("Retry-After = %q, want 90", got)
	}
}
