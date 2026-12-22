package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/c4lyp5o/ezllm/internal/provider"
	"github.com/c4lyp5o/ezllm/internal/store"
)

// The ez apps' integration (docs/design/ez-client-integration-design.md): an
// app that finds ezllm behind its base URL configures itself from the model
// cards, labels its calls, and reads back what a call or a session cost. Every
// path is additive: the standard surfaces do not change.

const (
	// CallIDHeader carries ezllm's own id for an inference request. It is set
	// before dispatch, so it is on every answer, including ezllm's own errors.
	CallIDHeader = "X-Ezllm-Call"
	// AppHeader is how an app names itself ("ezharness/1.4.0"); it lands in
	// the ledger's app column and never reaches a provider.
	AppHeader = "X-Ezllm-App"
	// BudgetHeader says what the calling key has left under its caps.
	BudgetHeader = "X-Ezllm-Budget"
	// ezAPIVersion is the integration contract. It changes only when a field
	// or header of this file changes incompatibly.
	ezAPIVersion = 1
	// maxAppLen bounds the ledger column; a longer name is cut.
	maxAppLen = 64
)

// ezFeatures is what this build offers an app, by name.
var ezFeatures = []string{"models", "call_id", "calls", "sessions", "budget"}

type callMetaKey struct{}

type callMeta struct {
	id  string
	app string
}

// newCallID is "c_" and 20 hex characters: 80 random bits, unique for the
// life of any ledger.
func newCallID() string {
	var b [10]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand does not fail on supported platforms; a time-based id
		// keeps the request going if it ever does.
		return "c_t" + strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return "c_" + hex.EncodeToString(b[:])
}

// isCallID reports whether id has the shape newCallID gives.
func isCallID(id string) bool {
	hexPart, ok := strings.CutPrefix(id, "c_")
	if !ok || len(hexPart) != 20 {
		return false
	}
	_, err := hex.DecodeString(hexPart)
	return err == nil
}

// appOf reads X-Ezllm-App. Only printable ASCII is kept; anything else makes
// the label empty, because the dashboard renders it and the export writes it.
func appOf(r *http.Request) string {
	v := strings.TrimSpace(r.Header.Get(AppHeader))
	if len(v) > maxAppLen {
		v = v[:maxAppLen]
	}
	for i := 0; i < len(v); i++ {
		if v[i] < 0x20 || v[i] > 0x7e {
			return ""
		}
	}
	return v
}

// startCall gives an inference request its call id: the response header now,
// and the ledger rows later through the request context.
func startCall(w http.ResponseWriter, r *http.Request) *http.Request {
	m := &callMeta{id: newCallID(), app: appOf(r)}
	w.Header().Set(CallIDHeader, m.id)
	return r.WithContext(context.WithValue(r.Context(), callMetaKey{}, m))
}

func callMetaOf(r *http.Request) *callMeta {
	m, _ := r.Context().Value(callMetaKey{}).(*callMeta)
	return m
}

// stampCall copies the request's call id and app onto a ledger row.
func stampCall(r *http.Request, c *store.Call) {
	if m := callMetaOf(r); m != nil {
		if c.CallID == "" {
			c.CallID = m.id
		}
		if c.App == "" {
			c.App = m.app
		}
	}
}

// ledgerFor records a row that belongs to request r.
func (s *Server) ledgerFor(r *http.Request, c store.Call) {
	stampCall(r, &c)
	s.ledger(c)
}

// setBudgetHeader tells the app what the key has left: "usd=3.20/monthly",
// "tokens=812000/daily", or both joined by "; ". Nothing when the key has no
// cap. The spend figure comes from the spend cache, so it can be up to
// spendCacheTTL old.
func setBudgetHeader(w http.ResponseWriter, tokens store.ClientBudget, spend store.ClientSpend) {
	var parts []string
	if spend.Limit > 0 {
		left := spend.Limit - spend.Spent
		if left < 0 {
			left = 0
		}
		parts = append(parts, fmt.Sprintf("usd=%.2f/%s", left, spend.Window))
	}
	if tokens.Limit > 0 {
		left := tokens.Limit - tokens.Used
		if left < 0 {
			left = 0
		}
		parts = append(parts, fmt.Sprintf("tokens=%d/%s", left, tokens.Window))
	}
	if len(parts) > 0 {
		w.Header().Set(BudgetHeader, strings.Join(parts, "; "))
	}
}

// handleEzInfo answers GET /v1/ezllm: the handshake an app makes once.
func (s *Server) handleEzInfo(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ezllm":    Version,
		"api":      ezAPIVersion,
		"client":   clientName(r),
		"features": ezFeatures,
	})
}

// handleEzModels answers GET /v1/ezllm/models: the models and combos the
// calling key may use, with what an app needs to configure itself.
func (s *Server) handleEzModels(w http.ResponseWriter, r *http.Request) {
	if s.db == nil {
		writeErr(w, http.StatusServiceUnavailable, "unavailable", "no store")
		return
	}
	ctx := r.Context()
	allows, err := s.db.ClientModelFilter(ctx, clientName(r))
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusOK, map[string]any{"data": []any{}})
		return
	}
	if err != nil {
		s.writeInternalErr(w, "internal error (model cards)", err)
		return
	}
	cards, err := s.db.ListModelCards(ctx)
	if err != nil {
		s.writeInternalErr(w, "internal error (model cards)", err)
		return
	}
	prices, err := s.db.CurrentPrices(ctx, time.Time{}, 0, "")
	if err != nil {
		s.writeInternalErr(w, "internal error (model cards)", err)
		return
	}
	combos, err := s.db.ListCombos(ctx)
	if err != nil {
		s.writeInternalErr(w, "internal error (model cards)", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": buildModelCards(cards, prices, combos, allows)})
}

type hopKey struct {
	account int64
	model   string
}

// buildModelCards is the pure half of handleEzModels, so its rules are
// testable without a store.
func buildModelCards(cards []store.ModelCardRow, prices []store.Price, combos []store.Combo, allows func(string) bool) []map[string]any {
	usd := map[hopKey]store.Price{}
	for _, p := range prices {
		if strings.EqualFold(strings.TrimSpace(p.Currency), "USD") {
			usd[hopKey{p.AccountID, p.ModelID}] = p
		}
	}
	byHop := map[hopKey]store.ModelCardRow{}
	out := []map[string]any{}
	for _, c := range cards {
		byHop[hopKey{c.AccountID, c.ModelID}] = c
		id := c.Namespace + "/" + c.ModelID
		if !allows(id) {
			continue
		}
		card := map[string]any{
			"id":             id,
			"kind":           "model",
			"protocols":      protocolsOf(c),
			"context_size":   positiveOrNil(c.MaxContext),
			"reasoning":      reasoningOf(c.Reasoning),
			"bridge":         provider.IsLoopbackBase(c.BaseURL),
			"price_per_mtok": nil,
		}
		if p, ok := usd[hopKey{c.AccountID, c.ModelID}]; ok {
			card["price_per_mtok"] = map[string]any{
				"in": p.PriceIn, "out": p.PriceOut,
				"cache_read": p.PriceCacheRead, "cache_write": p.PriceCacheWrite,
			}
		}
		out = append(out, card)
	}
	for _, c := range combos {
		if !c.Enabled || !allows(c.Name) {
			continue
		}
		var hops []store.ModelCardRow
		for _, h := range c.Hops {
			if h.Enabled != nil && !*h.Enabled {
				continue
			}
			if row, ok := byHop[hopKey{h.AccountID, h.ModelID}]; ok {
				hops = append(hops, row)
			}
		}
		bridge := false
		for _, h := range hops {
			bridge = bridge || provider.IsLoopbackBase(h.BaseURL)
		}
		out = append(out, map[string]any{
			"id":             c.Name,
			"kind":           "combo",
			"protocols":      nil,
			"context_size":   positiveOrNil(c.ContextSize),
			"reasoning":      comboReasoning(hops),
			"bridge":         bridge,
			"price_per_mtok": nil,
		})
	}
	return out
}

func positiveOrNil(n int64) any {
	if n > 0 {
		return n
	}
	return nil
}

// protocolsOf lists the probed wire verdicts; untested wires are left out,
// and a model with no verdict at all says null.
func protocolsOf(c store.ModelCardRow) any {
	m := map[string]bool{}
	for name, v := range map[string]*bool{"chat": c.Chat, "anthropic": c.Anthropic, "responses": c.Responses} {
		if v != nil {
			m[name] = *v
		}
	}
	if len(m) == 0 {
		return nil
	}
	return m
}

// reasoningOf is null when nothing was learned: the app then sends what it is
// configured with, and ezllm still clamps it per hop.
func reasoningOf(rule provider.ReasoningRule) any {
	if !rule.Known {
		return nil
	}
	var values any
	if len(rule.Allowed) > 0 {
		values = rule.Allowed
	}
	return map[string]any{"values": values, "required": rule.Required}
}

// comboReasoning is the effort values every enabled hop with a known list
// accepts, in the first such hop's order. A hop with no known list does not
// narrow it. An empty intersection reads as null: no single value suits every
// hop, and ezllm clamps per hop anyway. required is true if any hop needs
// reasoning.
func comboReasoning(hops []store.ModelCardRow) any {
	var values []string
	listed, required, known := false, false, false
	for _, h := range hops {
		if !h.Reasoning.Known {
			continue
		}
		known = true
		required = required || h.Reasoning.Required
		if len(h.Reasoning.Allowed) == 0 {
			continue
		}
		if !listed {
			values = append([]string(nil), h.Reasoning.Allowed...)
			listed = true
			continue
		}
		kept := values[:0]
		for _, v := range values {
			for _, a := range h.Reasoning.Allowed {
				if strings.EqualFold(v, a) {
					kept = append(kept, v)
					break
				}
			}
		}
		values = kept
	}
	if !known {
		return nil
	}
	var out any
	if len(values) > 0 {
		out = values
	}
	return map[string]any{"values": out, "required": required}
}

// handleEzCall answers GET /v1/ezllm/calls/{id}: one call of the calling key,
// with what it cost. The row is written up to the ledger's flush interval
// after the response ends, so an app that gets a 404 right away retries once.
func (s *Server) handleEzCall(w http.ResponseWriter, r *http.Request) {
	if s.db == nil {
		writeErr(w, http.StatusServiceUnavailable, "unavailable", "no store")
		return
	}
	id := r.PathValue("id")
	rows, err := s.db.ClientCallRows(r.Context(), clientName(r), id)
	if err != nil {
		s.writeInternalErr(w, "internal error (call)", err)
		return
	}
	if len(rows) == 0 {
		writeErrExtra(w, http.StatusNotFound, "invalid_request_error",
			"no call with this id for this key yet; a call is recorded shortly after its response ends",
			map[string]any{"reason": "call_not_found"})
		return
	}
	served := rows[len(rows)-1]
	tot := sumCostRows(rows)
	writeJSON(w, http.StatusOK, map[string]any{
		"call_id":             id,
		"ts":                  served.TS,
		"status":              served.Status,
		"requested":           served.Alias,
		"served_by":           servedBy(served),
		"bridge":              provider.IsLoopbackBase(served.BaseURL),
		"rows":                len(rows),
		"tokens":              tot.tokens(),
		"cost_usd":            tot.cost(),
		"unpriced_rows":       tot.unpriced,
		"compression_saved":   tot.saved,
		"upstream_request_id": served.UpstreamRequestID,
		"failed_request_ids":  served.FailedRequestIDs,
	})
}

// handleEzSession answers GET /v1/ezllm/sessions/{id}: the calling key's
// totals for one X-Ezllm-Session id.
func (s *Server) handleEzSession(w http.ResponseWriter, r *http.Request) {
	if s.db == nil {
		writeErr(w, http.StatusServiceUnavailable, "unavailable", "no store")
		return
	}
	session := r.PathValue("id")
	rows, truncated, err := s.db.ClientSessionRows(r.Context(), clientName(r), session)
	if err != nil {
		s.writeInternalErr(w, "internal error (session)", err)
		return
	}
	if len(rows) == 0 {
		writeErrExtra(w, http.StatusNotFound, "invalid_request_error",
			"no calls in this session for this key", map[string]any{"reason": "session_not_found"})
		return
	}
	// A call is its call id's rows; the last of them is the one that answered.
	// Rows from before call ids existed each count as one call.
	type call struct{ last store.CostRowOf }
	calls := map[string]*call{}
	order := 0
	type modelTotal struct {
		calls  int
		usd    float64
		priced bool
	}
	byModel := map[string]*modelTotal{}
	for _, row := range rows {
		key := row.CallID
		if key == "" {
			order++
			key = "#" + strconv.Itoa(order)
		}
		if c, ok := calls[key]; ok {
			c.last = row
		} else {
			calls[key] = &call{last: row}
		}
		name := servedByString(row)
		mt := byModel[name]
		if mt == nil {
			mt = &modelTotal{}
			byModel[name] = mt
		}
		mt.calls++
		if row.USD != nil {
			mt.usd += *row.USD
			mt.priced = true
		}
	}
	failed := 0
	for _, c := range calls {
		if c.last.Status >= 400 {
			failed++
		}
	}
	tot := sumCostRows(rows)
	models := make([]map[string]any, 0, len(byModel))
	for name, mt := range byModel {
		var usd any
		if mt.priced {
			usd = roundUSD(mt.usd)
		}
		models = append(models, map[string]any{"model": name, "rows": mt.calls, "cost_usd": usd})
	}
	sort.Slice(models, func(i, j int) bool { return models[i]["model"].(string) < models[j]["model"].(string) })
	writeJSON(w, http.StatusOK, map[string]any{
		"session":           session,
		"calls":             len(calls),
		"failed":            failed,
		"rows":              len(rows),
		"tokens":            tot.tokens(),
		"cost_usd":          tot.cost(),
		"unpriced_rows":     tot.unpriced,
		"compression_saved": tot.saved,
		"first":             rows[0].TS,
		"last":              rows[len(rows)-1].TS,
		"by_model":          models,
		"truncated":         truncated,
	})
}

type costTotals struct {
	in, out, cread, cwrite, reasoning, saved int64
	usd                                      float64
	priced                                   bool
	unpriced                                 int
}

func sumCostRows(rows []store.CostRowOf) costTotals {
	var t costTotals
	for _, r := range rows {
		t.in += r.TokensIn
		t.out += r.TokensOut
		t.cread += r.CachedRead
		t.cwrite += r.CachedWrite
		t.reasoning += r.Reasoning
		t.saved += r.Saved
		if r.USD != nil {
			t.usd += *r.USD
			t.priced = true
		} else {
			t.unpriced++
		}
	}
	return t
}

func (t costTotals) tokens() map[string]int64 {
	return map[string]int64{
		"in": t.in, "out": t.out, "cache_read": t.cread, "cache_write": t.cwrite, "reasoning": t.reasoning,
	}
}

// cost is null when no row had a USD price: "unknown", never "free".
func (t costTotals) cost() any {
	if !t.priced {
		return nil
	}
	return roundUSD(t.usd)
}

func roundUSD(v float64) float64 {
	f, _ := strconv.ParseFloat(strconv.FormatFloat(v, 'f', 6, 64), 64)
	return f
}

func servedByString(r store.CostRowOf) string {
	if r.Account == "" {
		return r.Model
	}
	return r.Account + "/" + r.Model
}

func servedBy(r store.CostRowOf) any {
	if r.Account == "" && r.Model == "" {
		return nil
	}
	return servedByString(r)
}
