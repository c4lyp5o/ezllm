package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/c4lyp5o/ezllm/internal/provider"
	"github.com/c4lyp5o/ezllm/internal/store"
)

var callIDPattern = regexp.MustCompile(`^c_[0-9a-f]{20}$`)

func (h *harness) doWith(method, path, token, body string, headers map[string]string) (int, http.Header, string) {
	h.t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, rdr)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	return rec.Code, rec.Header(), rec.Body.String()
}

const ezOKChat = `{"id":"c","choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1000,"completion_tokens":500}}`

// An inference answer carries ezllm's call id, the hop that served and the
// attempt count; the app's labels never reach the provider; the ledger row
// keeps the call id and the app; and an upstream cannot speak for ezllm.
func TestEzCallHeadersAndLedger(t *testing.T) {
	var mu sync.Mutex
	var upstreamSaw http.Header
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		upstreamSaw = r.Header.Clone()
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Ezllm-Call", "c_forged")
		w.Header().Set("X-Ezllm-Budget", "usd=999/monthly")
		w.Header().Set("X-Request-Id", "req-upstream-1")
		io.WriteString(w, ezOKChat)
	})
	code, hdr, body := h.doWith("POST", "/v1/chat/completions", "tok-infer",
		`{"model":"up/gpt-6-luna","messages":[{"role":"user","content":"hi"}]}`,
		map[string]string{"X-Ezllm-App": "ezharness/1.4.0", "X-Ezllm-Session": "ezh-1"})
	if code != 200 {
		t.Fatalf("code %d %s", code, body)
	}
	ids := hdr.Values(CallIDHeader)
	if len(ids) != 1 || !callIDPattern.MatchString(ids[0]) {
		t.Fatalf("X-Ezllm-Call = %q, want one ezllm id", ids)
	}
	if got := hdr.Get("X-Ezllm-Served-By"); got != "up/gpt-6-luna" {
		t.Errorf("X-Ezllm-Served-By = %q", got)
	}
	if got := hdr.Get("X-Ezllm-Attempts"); got != "1" {
		t.Errorf("X-Ezllm-Attempts = %q", got)
	}
	if got := hdr.Values(BudgetHeader); len(got) != 0 {
		t.Errorf("an upstream's X-Ezllm-Budget reached the client: %q", got)
	}
	if hdr.Get("X-Request-Id") != "req-upstream-1" {
		t.Errorf("the provider's request id no longer passes through")
	}
	mu.Lock()
	for _, k := range []string{"X-Ezllm-App", "X-Ezllm-Session"} {
		if upstreamSaw.Get(k) != "" {
			t.Errorf("%s reached the provider", k)
		}
	}
	mu.Unlock()
	if err := h.db.Flush(); err != nil {
		t.Fatal(err)
	}
	var callID, app string
	if err := h.db.Reader().QueryRow(`SELECT call_id, app FROM calls WHERE client='my-app'`).Scan(&callID, &app); err != nil {
		t.Fatal(err)
	}
	if callID != ids[0] || app != "ezharness/1.4.0" {
		t.Fatalf("ledger row = (%q, %q), want (%q, ezharness/1.4.0)", callID, app, ids[0])
	}
}

// A request that dies in ezllm (unknown model) still gets a call id, and its
// ledger row carries it, so the app's error points at the row.
func TestEzCallIDOnEzllmError(t *testing.T) {
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) { t.Error("no upstream call expected") })
	code, hdr, _ := h.do("POST", "/v1/chat/completions", "tok-infer",
		`{"model":"up/no-such-model","messages":[{"role":"user","content":"hi"}]}`)
	if code < 400 {
		t.Fatalf("code %d, want an error", code)
	}
	id := hdr.Get(CallIDHeader)
	if !callIDPattern.MatchString(id) {
		t.Fatalf("X-Ezllm-Call = %q on an ezllm error", id)
	}
	if err := h.db.Flush(); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := h.db.Reader().QueryRow(`SELECT COUNT(*) FROM calls WHERE call_id = ?`, id).Scan(&n); err != nil || n != 1 {
		t.Fatalf("rows with the call id = %d (%v), want 1", n, err)
	}
}

// The call and session lookups answer the key that made the call, priced,
// and nobody else.
func TestEzCallAndSessionLookups(t *testing.T) {
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, ezOKChat)
	})
	ctx := context.Background()
	acct := seededAccountID(t, h)
	if err := h.db.SetPrice(ctx, store.Price{AccountID: acct, ModelID: "gpt-6-luna", EffectiveFrom: "2020-01-01", Currency: "USD", PriceIn: 1, PriceOut: 2}); err != nil {
		t.Fatal(err)
	}
	if err := h.db.UpsertClientToken(ctx, "someone-else", "tok-other", "infer"); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for range 2 {
		_, hdr, _ := h.doWith("POST", "/v1/chat/completions", "tok-infer",
			`{"model":"up/gpt-6-luna","messages":[{"role":"user","content":"hi"}]}`,
			map[string]string{"X-Ezllm-Session": "ezh-42/task"})
		ids = append(ids, hdr.Get(CallIDHeader))
	}
	if err := h.db.Flush(); err != nil {
		t.Fatal(err)
	}

	code, _, body := h.do("GET", "/v1/ezllm/calls/"+ids[0], "tok-infer", "")
	if code != 200 {
		t.Fatalf("call lookup %d %s", code, body)
	}
	var call map[string]any
	json.Unmarshal([]byte(body), &call)
	// 1000 in at $1/M + 500 out at $2/M = $0.002.
	if call["cost_usd"] != 0.002 || call["served_by"] != "up/gpt-6-luna" || call["status"] != float64(200) {
		t.Fatalf("call = %s", body)
	}
	if code, _, _ := h.do("GET", "/v1/ezllm/calls/"+ids[0], "tok-other", ""); code != 404 {
		t.Fatalf("another key read the call: %d", code)
	}

	code, _, body = h.do("GET", "/v1/ezllm/sessions/ezh-42/task", "tok-infer", "")
	if code != 200 {
		t.Fatalf("session lookup %d %s", code, body)
	}
	var sess map[string]any
	json.Unmarshal([]byte(body), &sess)
	if sess["calls"] != float64(2) || sess["cost_usd"] != 0.004 || sess["failed"] != float64(0) {
		t.Fatalf("session = %s", body)
	}
	if code, _, _ := h.do("GET", "/v1/ezllm/sessions/ezh-42/task", "tok-other", ""); code != 404 {
		t.Fatalf("another key read the session: %d", code)
	}
}

// The handshake names the build, the contract and the calling key.
func TestEzHandshake(t *testing.T) {
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {})
	code, _, body := h.do("GET", "/v1/ezllm", "tok-infer", "")
	if code != 200 {
		t.Fatalf("handshake %d %s", code, body)
	}
	var m map[string]any
	json.Unmarshal([]byte(body), &m)
	if m["ezllm"] != Version || m["api"] != float64(1) || m["client"] != "my-app" {
		t.Fatalf("handshake = %s", body)
	}
	if code, _, _ := h.do("GET", "/v1/ezllm", "", ""); code != 401 {
		t.Fatalf("handshake without a key = %d, want 401", code)
	}
}

// A key with caps sees what it has left; a key at its spend cap is refused
// with a reason an app can branch on.
func TestEzBudgetHeaderAndCapReason(t *testing.T) {
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, ezOKChat)
	})
	ctx := context.Background()
	if _, err := h.db.Writer().Exec(`UPDATE client_tokens SET cap_tokens = 100000, cap_window = 'daily', cap_usd = 5 WHERE name = 'my-app'`); err != nil {
		t.Fatal(err)
	}
	_, hdr, _ := h.do("GET", "/v1/ezllm", "tok-infer", "")
	if got := hdr.Get(BudgetHeader); got != "usd=5.00/daily; tokens=100000/daily" {
		t.Fatalf("X-Ezllm-Budget = %q", got)
	}
	_, hdr, _ = h.do("GET", "/v1/ezllm", "tok-admin", "")
	if got := hdr.Get(BudgetHeader); got != "" {
		t.Fatalf("an uncapped key got X-Ezllm-Budget %q", got)
	}

	acct := seededAccountID(t, h)
	if err := h.db.SetPrice(ctx, store.Price{AccountID: acct, ModelID: "gpt-6-luna", EffectiveFrom: "2020-01-01", Currency: "USD", PriceIn: 10000}); err != nil {
		t.Fatal(err)
	}
	h.db.RecordCall(store.Call{Client: "my-app", AccountID: acct, Account: "up", Model: "gpt-6-luna", Status: 200, TokensIn: 1000})
	if err := h.db.Flush(); err != nil {
		t.Fatal(err)
	}
	h.server.forgetSpend("my-app")
	code, _, body := h.do("POST", "/v1/chat/completions", "tok-infer", `{"model":"up/gpt-6-luna","messages":[{"role":"user","content":"hi"}]}`)
	if code != 429 || !strings.Contains(body, `"reason":"spend_cap_reached"`) {
		t.Fatalf("at the spend cap: %d %s", code, body)
	}
}

// Model cards: the key's allowlist applies, an unknown vocabulary is null, a
// combo offers only the effort values every hop with a list accepts, and a
// loopback account is a bridge.
func TestBuildModelCards(t *testing.T) {
	yes := true
	no := false
	cards := []store.ModelCardRow{
		{AccountID: 1, Namespace: "tr", ModelID: "glm", BaseURL: "https://api.example.com", MaxContext: 200000,
			Chat: &yes, Anthropic: &no,
			Reasoning: provider.ReasoningRule{Known: true, Allowed: []string{"none", "low", "high", "max"}}},
		{AccountID: 2, Namespace: "vc", ModelID: "mimo", BaseURL: "https://api.example.org",
			Reasoning: provider.ReasoningRule{Known: true, Allowed: []string{"low", "medium", "high"}, Required: true}},
		{AccountID: 3, Namespace: "claude-sub", ModelID: "sonnet", BaseURL: "http://127.0.0.1:8790/v1"},
		{AccountID: 4, Namespace: "hidden", ModelID: "x", BaseURL: "https://api.example.net"},
	}
	prices := []store.Price{
		{AccountID: 1, ModelID: "glm", Currency: "USD", PriceIn: 0.6, PriceOut: 2.2},
		{AccountID: 2, ModelID: "mimo", Currency: "EUR", PriceIn: 1},
	}
	combos := []store.Combo{
		{Name: "coder", Enabled: true, ContextSize: 128000, Hops: []store.ComboHop{
			{AccountID: 1, ModelID: "glm"}, {AccountID: 2, ModelID: "mimo"}, {AccountID: 3, ModelID: "sonnet"},
		}},
		{Name: "off", Enabled: false},
		{Name: "hidden-combo", Enabled: true, Hops: []store.ComboHop{{AccountID: 1, ModelID: "glm"}}},
		{Name: "disabled-hop", Enabled: true, Hops: []store.ComboHop{
			{AccountID: 1, ModelID: "glm"}, {AccountID: 3, ModelID: "sonnet", Enabled: &no},
		}},
	}
	allows := func(id string) bool { return !strings.HasPrefix(id, "hidden") }
	got := map[string]map[string]any{}
	for _, c := range buildModelCards(cards, prices, combos, allows) {
		got[c["id"].(string)] = c
	}
	if _, ok := got["hidden/x"]; ok {
		t.Error("a model outside the key's allowlist is listed")
	}
	if _, ok := got["hidden-combo"]; ok {
		t.Error("a combo outside the key's allowlist is listed")
	}
	if _, ok := got["off"]; ok {
		t.Error("a disabled combo is listed")
	}
	glm := got["tr/glm"]
	if glm["context_size"] != int64(200000) || glm["bridge"] != false {
		t.Errorf("tr/glm = %v", glm)
	}
	if p, _ := glm["price_per_mtok"].(map[string]any); p == nil || p["in"] != 0.6 {
		t.Errorf("tr/glm price = %v", glm["price_per_mtok"])
	}
	if got["vc/mimo"]["price_per_mtok"] != nil {
		t.Errorf("a non-USD price is offered as USD: %v", got["vc/mimo"]["price_per_mtok"])
	}
	if got["vc/mimo"]["context_size"] != nil {
		t.Errorf("an unknown context size is %v, want null", got["vc/mimo"]["context_size"])
	}
	sonnet := got["claude-sub/sonnet"]
	if sonnet["reasoning"] != nil || sonnet["bridge"] != true {
		t.Errorf("claude-sub/sonnet = %v", sonnet)
	}
	r, _ := got["coder"]["reasoning"].(map[string]any)
	if r == nil || strings.Join(r["values"].([]string), ",") != "low,high" || r["required"] != true {
		t.Errorf("coder reasoning = %v, want low,high required", got["coder"]["reasoning"])
	}
	if got["coder"]["bridge"] != true || got["coder"]["context_size"] != int64(128000) {
		t.Errorf("coder = %v", got["coder"])
	}
	if got["disabled-hop"]["bridge"] != false {
		t.Errorf("a disabled bridge hop marks the combo a bridge")
	}
}
