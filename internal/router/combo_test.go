package router

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/c4lyp5o/ezllm/internal/provider"
	"github.com/c4lyp5o/ezllm/internal/rules"
	"github.com/c4lyp5o/ezllm/internal/store"
)

// boolPtr builds a *bool for ComboHop.Enabled.
func boolPtr(b bool) *bool { return &b }

// dayNightCombo mirrors the real use case: one combo holding a day model and a
// night model so the caller never has to pick.
func dayNightCombo() *store.Combo {
	return &store.Combo{
		ID: 7, Name: "daily", Strategy: "failover", Enabled: true,
		Hops: []store.ComboHop{
			{AccountID: 1, ModelID: "gpt-6-luna", Weight: 1},
			{AccountID: 2, ModelID: "gpt-6-luna", Weight: 1},
		},
	}
}

func withCombo(f *fakeCatalog, c *store.Combo) *fakeCatalog {
	f.combos = map[string]*store.Combo{c.Name: c}
	return f
}

// A bare combo name must resolve — this is the path that previously 404'd with
// "combo name (M4) not implemented".
func TestResolveComboBareName(t *testing.T) {
	cat := withCombo(newFake(), dayNightCombo())
	r := New(cat)

	routes, err := r.ResolveCandidates(context.Background(), "daily", provider.SurfaceChat, "test")
	if err != nil {
		t.Fatalf("combo resolution: %v", err)
	}
	if len(routes) != 2 {
		t.Fatalf("candidates = %d, want 2", len(routes))
	}
	if routes[0].Alias != "daily" {
		t.Errorf("alias = %q, want \"daily\" (ledger groups by alias)", routes[0].Alias)
	}
	if routes[0].Account.ID != 1 || routes[1].Account.ID != 2 {
		t.Errorf("hop order = %d,%d want 1,2 (position order for failover)", routes[0].Account.ID, routes[1].Account.ID)
	}
	// Each route must carry a usable key, or Forward will fail at attempt time.
	for i, rt := range routes {
		if rt.KeyPlain == "" {
			t.Errorf("route %d has no key", i)
		}
	}
}

// Resolve (the Rewriter contract) returns the FIRST candidate, so existing
// single-route callers keep working unchanged.
func TestResolveReturnsFirstCandidate(t *testing.T) {
	cat := withCombo(newFake(), dayNightCombo())
	r := New(cat)

	rt, err := r.Resolve(context.Background(), "daily", provider.SurfaceChat, "test")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if rt.Account.ID != 1 {
		t.Errorf("first candidate account = %d, want 1", rt.Account.ID)
	}
}

// THE day/night mechanism: an ineligible hop is DROPPED, not an error. The
// remaining hop must still serve the request.
func TestIneligibleHopIsSkippedNotFatal(t *testing.T) {
	cat := withCombo(newFake(), dayNightCombo())
	r := New(cat).WithEligibility(func(_ context.Context, accountID int64, modelID string) error {
		if accountID == 1 {
			return errors.New("outside allowed hours 22:00-06:00")
		}
		return nil
	})

	routes, err := r.ResolveCandidates(context.Background(), "daily", provider.SurfaceChat, "test")
	if err != nil {
		t.Fatalf("combo must still resolve when one hop is out of window: %v", err)
	}
	if len(routes) != 1 {
		t.Fatalf("candidates = %d, want 1 (hop 1 dropped)", len(routes))
	}
	if routes[0].Account.ID != 2 {
		t.Errorf("surviving hop = account %d, want 2 (the in-window night hop)", routes[0].Account.ID)
	}
}

// When EVERY hop is ineligible the error must name a real cause — "no usable
// hops: <reason>" beats a bare "no candidates".
func TestAllHopsIneligibleExplainsWhy(t *testing.T) {
	cat := withCombo(newFake(), dayNightCombo())
	r := New(cat).WithEligibility(func(context.Context, int64, string) error {
		return errors.New("daily cap of 500k tokens spent")
	})

	_, err := r.ResolveCandidates(context.Background(), "daily", provider.SurfaceChat, "test")
	if err == nil {
		t.Fatal("expected an error when no hop is eligible")
	}
	if !strings.Contains(err.Error(), "cap of 500k tokens spent") {
		t.Errorf("error must carry the cause, got: %v", err)
	}
}

// A disabled hop is skipped; a combo with NO hops is an error.
func TestComboSkipsDisabledHops(t *testing.T) {
	c := dayNightCombo()
	c.Hops[1].Enabled = boolPtr(false)
	cat := withCombo(newFake(), c)
	r := New(cat)

	routes, err := r.ResolveCandidates(context.Background(), "daily", provider.SurfaceChat, "test")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if len(routes) != 1 || routes[0].Account.ID != 1 {
		t.Fatalf("candidates = %d (first=%d), want only hop 1", len(routes), routes[0].Account.ID)
	}
}

// An unknown bare name 404s with hints that include EXISTING combo names —
// otherwise the message can't distinguish "typo'd combo" from "no such thing".
func TestUnknownComboHintsIncludeCombos(t *testing.T) {
	cat := withCombo(newFake(), dayNightCombo())
	r := New(cat)

	_, err := r.ResolveCandidates(context.Background(), "dialy", provider.SurfaceChat, "test")
	var nf *ErrNotFound
	if !errors.As(err, &nf) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
	found := false
	for _, h := range nf.Hints {
		if h == "daily" {
			found = true
		}
	}
	if !found {
		t.Errorf("hints %v must include the real combo name", nf.Hints)
	}
}

// Direct ns/model routes keep behaving exactly as before: exactly one
// candidate, and an ineligible model is a HARD stop (ErrUnavailable → 429),
// because there is nothing to fail over to.
func TestDirectRouteSingleCandidate(t *testing.T) {
	r := New(newFake())

	routes, err := r.ResolveCandidates(context.Background(), "demo/qwen3.8-flash", provider.SurfaceChat, "test")
	if err != nil {
		t.Fatalf("direct resolve: %v", err)
	}
	if len(routes) != 1 {
		t.Fatalf("candidates = %d, want 1", len(routes))
	}
	if routes[0].Model != "qwen3.8-flash" {
		t.Errorf("model = %q", routes[0].Model)
	}
}

func TestDirectRouteIneligibleIsUnavailable(t *testing.T) {
	r := New(newFake()).WithEligibility(func(context.Context, int64, string) error {
		return errors.New("daily cap spent")
	})

	_, err := r.ResolveCandidates(context.Background(), "demo/qwen3.8-flash", provider.SurfaceChat, "test")
	var nu *ErrUnavailable
	if !errors.As(err, &nu) {
		t.Fatalf("want ErrUnavailable (maps to 429), got %v", err)
	}
	if !strings.Contains(nu.Reason, "daily cap spent") {
		t.Errorf("reason = %q, must carry the rule that fired", nu.Reason)
	}
}

// block_round_robin must be reachable through the resolver, not only through a
// direct blockOrder call: with a block of 1 it is plain per-request rotation.
func TestBlockRoundRobinIsWiredAtTheResolver(t *testing.T) {
	combo := dayNightCombo()
	combo.Name = "block-wired"
	combo.Strategy = "block_round_robin"
	combo.BlockSize = 1
	r := New(withCombo(newFake(), combo))
	ctx := context.Background()

	first := map[int64]bool{}
	for i := 0; i < 4; i++ {
		routes, err := r.ResolveCandidates(ctx, "block-wired", provider.SurfaceChat, "test")
		if err != nil {
			t.Fatalf("resolve %d: %v", i, err)
		}
		first[routes[0].Account.ID] = true
	}
	if len(first) < 2 {
		t.Errorf("block round robin always started at the same hop (saw %v) — cursor not advancing", first)
	}
}

// An unknown strategy must not silently break routing: default to position
// order (failover) rather than returning nothing.
func TestUnknownStrategyFallsBackToPositionOrder(t *testing.T) {
	c := dayNightCombo()
	c.Strategy = "something_new"
	cat := withCombo(newFake(), c)
	r := New(cat)

	routes, err := r.ResolveCandidates(context.Background(), "daily", provider.SurfaceChat, "test")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if len(routes) != 2 || routes[0].Account.ID != 1 {
		t.Errorf("want position order, got %d routes starting at %d", len(routes), routes[0].Account.ID)
	}
}

// A hop whose model is not in that account's catalog is dropped rather than
// sent upstream to burn a call on an inevitable 404.
func TestHopWithUnknownModelIsDropped(t *testing.T) {
	c := dayNightCombo()
	c.Hops[0].ModelID = "not-a-real-model"
	cat := withCombo(newFake(), c)
	r := New(cat)

	routes, err := r.ResolveCandidates(context.Background(), "daily", provider.SurfaceChat, "test")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if len(routes) != 1 || routes[0].Account.ID != 2 {
		t.Fatalf("want only the valid hop, got %d routes", len(routes))
	}
}

// A combo whose account was disabled entirely must fail with a message naming
// that account, not a generic "no candidates".
func TestComboAllHopsDisabledAccountNamesCause(t *testing.T) {
	c := dayNightCombo()
	c.Hops = []store.ComboHop{{AccountID: 3, ModelID: "gpt-6-luna"}} // account 3 disabled
	cat := withCombo(newFake(), c)
	r := New(cat)

	_, err := r.ResolveCandidates(context.Background(), "daily", provider.SurfaceChat, "test")
	if err == nil {
		t.Fatal("expected error: every hop points at a disabled account")
	}
	if !strings.Contains(err.Error(), "disabled") {
		t.Errorf("error must name the cause, got: %v", err)
	}
}

// A hop PROBED unable to serve the requested surface is DROPPED from the
// candidates instead of dialled. Without this, one incompatible member of an
// otherwise healthy combo answers the client with the upstream's own 400/403
// every time the rotation lands on it — live 2026-10-11, Claude Code got
// "Model does not support this protocol" from an opencode-go hop of the
// claude-sonnet combo, and a 403 group policy from a globex hop.
func TestComboSkipsProbedIncompatibleHop(t *testing.T) {
	cat := withCombo(newFake(), dayNightCombo())
	cat.noProto = map[string]bool{"1/gpt-6-luna/anthropic": true}
	r := New(cat)

	routes, err := r.ResolveCandidates(context.Background(), "daily", provider.SurfaceAnthropic, "test")
	if err != nil {
		t.Fatalf("combo resolution: %v", err)
	}
	if len(routes) != 1 {
		t.Fatalf("candidates = %d, want 1 (the probed-incompatible hop must drop)", len(routes))
	}
	if routes[0].Account.ID != 2 {
		t.Errorf("surviving hop = account %d, want 2", routes[0].Account.ID)
	}

	// The SAME hop stays eligible on a surface it was never probed against:
	// untested is not incompatible, and a drop here would strand a good hop.
	routes, err = r.ResolveCandidates(context.Background(), "daily", provider.SurfaceChat, "test")
	if err != nil || len(routes) != 2 {
		t.Fatalf("openai surface: candidates=%d err=%v, want both hops", len(routes), err)
	}
}

// When EVERY hop is probed incompatible the combo cannot serve that surface at
// all, so the error must name the capability cause rather than the generic
// "no usable hops" — the operator has to know which surface to stop sending.
func TestComboAllHopsIncompatibleNamesCause(t *testing.T) {
	cat := withCombo(newFake(), dayNightCombo())
	cat.noProto = map[string]bool{
		"1/gpt-6-luna/anthropic": true,
		"2/gpt-6-luna/anthropic": true,
	}
	r := New(cat)

	_, err := r.ResolveCandidates(context.Background(), "daily", provider.SurfaceAnthropic, "test")
	if err == nil {
		t.Fatal("expected error: no hop can serve the anthropic surface")
	}
	if !strings.Contains(err.Error(), "probed unable to serve the anthropic surface") {
		t.Errorf("error must name the capability cause, got: %v", err)
	}
}

// A disabled first hop must not hide a rules veto on a later one: the client
// gets 429 "try later" (ErrUnavailable), not a 502.
func TestRulesVetoWinsOverEarlierStaticSkip(t *testing.T) {
	c := dayNightCombo()
	c.Hops = []store.ComboHop{{AccountID: 3, ModelID: "gpt-6-luna"}, {AccountID: 2, ModelID: "gpt-6-luna"}} // 3 is disabled
	cat := withCombo(newFake(), c)
	r := New(cat).WithEligibility(func(_ context.Context, accountID int64, _ string) error {
		if accountID == 2 {
			return errors.New("outside allowed hours")
		}
		return nil
	})
	_, err := r.ResolveCandidates(context.Background(), "daily", provider.SurfaceChat, "test")
	var nu *ErrUnavailable
	if !errors.As(err, &nu) {
		t.Fatalf("want ErrUnavailable (429), got %v", err)
	}
}

// A rules refusal already says "X is not available right now"; wrapped in
// ErrUnavailable the 429 message printed that sentence twice (seen in the
// ledger: "deepseek/deepseek-flash is not available right now: deepseek-flash
// is not available right now: allowed 22:00-08:00").
func TestRuleRefusalSaysUnavailableOnce(t *testing.T) {
	refuse := func(_ context.Context, _ int64, model string) error {
		return &rules.Refusal{Requested: model, Reason: rules.Reason{Kind: "window", Detail: "allowed 22:00-08:00"}}
	}
	for _, requested := range []string{"demo/qwen3.8-flash", "daily"} {
		r := New(withCombo(newFake(), dayNightCombo())).WithEligibility(refuse)
		_, err := r.ResolveCandidates(context.Background(), requested, provider.SurfaceChat, "test")
		if err == nil {
			t.Fatalf("%s: expected a refusal", requested)
		}
		msg := err.Error()
		if n := strings.Count(msg, "not available right now"); n != 1 {
			t.Errorf("%s: %q says it %d times, want once", requested, msg, n)
		}
		if !strings.Contains(msg, "allowed 22:00-08:00") {
			t.Errorf("%s: %q lost the rule detail", requested, msg)
		}
		var ref *rules.Refusal
		if !errors.As(err, &ref) {
			t.Errorf("%s: the refusal must stay reachable for the 429 body", requested)
		}
	}
}
