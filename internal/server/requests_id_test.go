package server

import (
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/c4lyp5o/ezllm/internal/store"
)

// ?id= finds a request by ezllm's call id or by a provider's request id, the
// ids of failed attempts included, however long ago it ran.
func TestRequestsFindsOneByID(t *testing.T) {
	h := newHarness(t, func(http.ResponseWriter, *http.Request) {})
	old := time.Now().Add(-90 * 24 * time.Hour)
	const callID = "c_0123456789abcdef0123"
	for _, c := range []store.Call{
		{TS: old, Client: "my-app", Model: "m", Status: 503, TokensIn: 1, CallID: callID},
		{TS: old, Client: "my-app", Model: "m", Status: 200, TokensIn: 2, CallID: callID,
			UpstreamRequestID: "req-12", FailedRequestIDs: "a/m 503 req-7; b/m 429 req-8"},
		{TS: time.Now(), Client: "my-app", Model: "m", Status: 200, TokensIn: 4, CallID: "c_ffffffffffffffffffff",
			UpstreamRequestID: "req-123"},
	} {
		h.db.RecordCall(c)
	}
	if err := h.db.Flush(); err != nil {
		t.Fatal(err)
	}
	recent := "&from=" + url.QueryEscape(time.Now().Add(-time.Hour).UTC().Format(time.RFC3339))
	for _, tc := range []struct {
		name, query string
		count, tin  int64
	}{
		{"call id: every attempt", "?id=" + callID, 2, 3},
		{"provider id, exact", "?id=req-12", 1, 2},
		{"first failed attempt", "?id=req-7", 1, 2},
		{"last failed attempt", "?id=req-8", 1, 2},
		{"part of an id", "?id=req-", 0, 0},
		{"part of a failed attempt", "?id=503", 0, 0},
		{"unknown call id", "?id=c_00000000000000000000", 0, 0},
		{"a window still applies when given", "?id=" + callID + recent, 0, 0},
		{"other filters still apply", "?id=" + callID + "&min_tin=2", 1, 2},
		{"no id: the last 24 hours", "", 1, 4},
	} {
		code, got := doRequests(t, h, tc.query)
		if code != http.StatusOK {
			t.Errorf("%s: %d", tc.name, code)
			continue
		}
		if got.Summary.Count != tc.count || got.Summary.Tin != tc.tin || int64(len(got.Rows)) != tc.count {
			t.Errorf("%s: count=%d tin=%d rows=%d, want %d/%d", tc.name, got.Summary.Count, got.Summary.Tin, len(got.Rows), tc.count, tc.tin)
		}
	}
	if id := newCallID(); !isCallID(id) {
		t.Errorf("isCallID does not know %q, which newCallID made", id)
	}
}
