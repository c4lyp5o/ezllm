package geminiweb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

// A rewrite of earlier text must not stream the whole answer again.
func TestSuffixDeltaGoesOnFromTheChange(t *testing.T) {
	for _, c := range []struct{ prev, cur, want string }{
		{"Hello", "Hello world", " world"},
		{"The answer is *wor", "The answer is **world**", "*world**"},
		{"caf\u00e9 a", "caf\u00e8 a", "\u00e8 a"}, // both letters start with the same byte
		{"Hello world", "Hello", ""},
		{"same", "same", ""},
	} {
		if got := suffixDelta(c.prev, c.cur); got != c.want {
			t.Errorf("suffixDelta(%q, %q) = %q, want %q", c.prev, c.cur, got, c.want)
		}
	}
}

// Other drafts of the same answer are not more of it.
func TestOnlyTheFirstDraftIsTheAnswer(t *testing.T) {
	draft := func(id, text string) []any { return []any{id, []any{text}} }
	body := make([]any, 5)
	body[4] = []any{draft("a", "first"), draft("b", "second")}
	raw := string(mustJSON(t, body))
	var got string
	res := GenerateResult{}
	if _, err := New(cookie{psid: "x"}).consumePartArray([]any{"wrb.fr", nil, raw}, map[string]string{}, map[string]string{}, func(d Delta) { got += d.Text }, &res); err != nil {
		t.Fatal(err)
	}
	if got != "first" || res.Text != "first" {
		t.Errorf("streamed %q, result %q", got, res.Text)
	}
}

// Init answers for this page: an outage is no dead cookie, and a token kept
// from before does not vouch for cookies that stopped working.
func TestInitTellsAnOutageFromADeadCookie(t *testing.T) {
	status, page := 200, `{"SNlM0e":"tok"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		fmt.Fprint(w, page)
	}))
	defer srv.Close()
	c := New(cookie{psid: "x"}).WithBase(srv.URL)
	if err := c.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	page = "<html>sign in</html>"
	if err := c.Init(context.Background()); !errors.Is(err, ErrNoAccessToken) {
		t.Errorf("a page with no token = %v", err)
	}
	if !c.Initialized() {
		t.Error("the working session was thrown away")
	}
	status = 503
	var st ErrStatus
	if err := c.Init(context.Background()); !errors.As(err, &st) || st.Code != 503 {
		t.Errorf("an outage = %v", err)
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
