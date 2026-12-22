package server

// ── GET /admin/requests ─────────────────────────────────────────────────────
// The token dissection explorer. The mimo token plan kept raising one
// question — "where did the tokens actually GO — is the CLIENT sending too
// much, or is the MODEL burning it on output/reasoning?" — and aggregates
// hide exactly the outliers that answer it. Filter the calls ledger by
// tokens-in / tokens-out ranges, bound the window, and read a summary over
// the WHOLE matching set (not just the returned page): count, sums, maxima.
//
// Params: min_tin / max_tin / min_tout / max_tout (non-negative ints),
// from / to (RFC3339, same [from,to) semantics as /admin/usage; default
// last 24h with the same +1min grace), limit (default 50, max 500),
// sort (ts_desc default | tin_desc | tout_desc), account / model (exact match
// on the ledger's denormalized names — the dashboard's click-through),
// session (exact match on the X-Ezllm-Session grouping key — how the Chat
// page finds the ledger row of the request it just sent), id (one request, by
// ezllm's call id or a provider's request id; without from/to it looks through
// the widest window instead of the last 24h).

import (
	"fmt"
	"net/http"
	"strconv"
	"time"
)

// tsBoundFormat matches store.UsageReport's binding so both views compare
// timestamps against the same string encoding.
const tsBoundFormat = "2006-01-02T15:04:05.000Z"

// zeroTokenStep is a successful row that recorded no tokens at all. On the
// subscription bridges these are code-mode tool steps (a script's next tool
// call, no model work) or steps whose usage arrived on a later row of the same
// turn. The explorer can count and hide them; they are never errors.
const zeroTokenStep = "(status BETWEEN 200 AND 299 AND tokens_in = 0 AND tokens_out = 0 AND tokens_cached_read = 0 AND tokens_cached_write = 0)"

var requestSorts = map[string]string{
	"ts_desc":   "ts DESC, id DESC",
	"tin_desc":  "tokens_in DESC, id DESC",
	"tout_desc": "tokens_out DESC, id DESC",
}

func (s *Server) handleRequests(w http.ResponseWriter, r *http.Request) {
	if !hasRole(r, "admin") {
		writeErr(w, http.StatusForbidden, "forbidden", "admin role required")
		return
	}
	q := r.URL.Query()

	// Token bounds: empty = unbounded, else a non-negative integer.
	bounds := map[string]*int64{}
	for _, name := range []string{"min_tin", "max_tin", "min_tout", "max_tout"} {
		raw := q.Get(name)
		if raw == "" {
			continue
		}
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || v < 0 {
			writeErr(w, http.StatusBadRequest, "invalid_request_error",
				fmt.Sprintf("%s must be a non-negative integer, got %q", name, raw))
			return
		}
		bounds[name] = &v
	}

	for _, suffix := range []string{"tin", "tout"} {
		minName, maxName := "min_"+suffix, "max_"+suffix
		minimum, maximum := bounds[minName], bounds[maxName]
		if minimum != nil && maximum != nil && *minimum > *maximum {
			writeErr(w, http.StatusBadRequest, "invalid_request_error",
				fmt.Sprintf("%s must not exceed %s", minName, maxName))
			return
		}
	}

	// Window: [from, to), defaulting to the last 24h with the same +1min
	// grace /admin/usage uses (ledger rows are stamped at request start and
	// written asynchronously — a strict `ts < now` would drop the freshest).
	// The span is capped by parseWindow so one request cannot force a
	// full-table aggregate.
	id := q.Get("id")
	span := 24 * time.Hour
	if id != "" {
		span = maxWindowSpan - time.Minute // the default end adds a minute
	}
	from, to, ok := parseWindow(w, r, span)
	if !ok {
		return
	}

	limit := 50
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 500 {
			writeErr(w, http.StatusBadRequest, "invalid_request_error", "limit must be 1-500")
			return
		}
		limit = n
	}
	sortKey := q.Get("sort")
	if sortKey == "" {
		sortKey = "ts_desc"
	}
	order, ok := requestSorts[sortKey]
	if !ok {
		writeErr(w, http.StatusBadRequest, "invalid_request_error",
			fmt.Sprintf("sort must be ts_desc, tin_desc or tout_desc, got %q", sortKey))
		return
	}

	hideEmpty := false
	switch v := q.Get("hide_empty"); v {
	case "", "0", "false":
	case "1", "true":
		hideEmpty = true
	default:
		writeErr(w, http.StatusBadRequest, "invalid_request_error",
			fmt.Sprintf("hide_empty must be 1/true or 0/false, got %q", v))
		return
	}

	// WHERE: the window always, token bounds only when set.
	where := " WHERE ts >= ? AND ts < ?"
	args := []any{from.Format(tsBoundFormat), to.Format(tsBoundFormat)}
	add := func(cond string, v *int64) {
		if v != nil {
			where += cond
			args = append(args, *v)
		}
	}
	add(" AND tokens_in >= ?", bounds["min_tin"])
	add(" AND tokens_in <= ?", bounds["max_tin"])
	add(" AND tokens_out >= ?", bounds["min_tout"])
	add(" AND tokens_out <= ?", bounds["max_tout"])
	if hideEmpty {
		where += " AND NOT " + zeroTokenStep
	}
	// Exact-match name filters, bound as parameters like everything else.
	for param, col := range map[string]string{"account": "account", "model": "model", "alias": "alias", "client": "client", "session": "session_id"} {
		if v := q.Get(param); v != "" {
			where += " AND " + col + " = ?"
			args = append(args, v)
		}
	}

	switch {
	case id == "":
	case isCallID(id):
		// The index is partial: SQLite uses it only when the query repeats its condition.
		where += " AND call_id = ? AND call_id != ''"
		args = append(args, id)
	default:
		// failed_request_ids reads "ns/model 503 req-1; ns/model 429 req-2".
		where += " AND (upstream_request_id = ? OR instr(failed_request_ids || ';', ' ' || ? || ';') > 0)"
		args = append(args, id, id)
	}

	// Summary first: over the WHOLE matching set, so the numbers answer
	// "how much lives behind this filter" regardless of the page size.
	// The four compression columns are what the Compression page's savings
	// cards read: applied = a rewrite actually shipped shorter (its tokens
	// are real); declined = a real rewrite was RECORDED but rejected (ratio
	// floor / fail-open) and only its notional travelled; held_notional sums
	// those rejected would-have-saved tokens so "declined" carries a number,
	// not a claim. applied_saved exists because SUM(tokens_saved) over ALL
	// rows also sweeps in ~21k legacy tokens_saved sitting on declined rows.
	var sum struct {
		Count, Tin, Tout, Cread, Cwrite, Reasoning, ContextPre, ContextSaved, CompressionSaved, MaxTin, MaxTout int64
		AppliedCalls, AppliedSaved, DeclinedCalls, HeldNotional, EmptySteps                                     int64
	}
	sargs := append([]any(nil), args...)
	row := s.db.Reader().QueryRowContext(r.Context(), `
SELECT COUNT(*), COALESCE(SUM(tokens_in),0), COALESCE(SUM(tokens_out),0),
       COALESCE(SUM(tokens_cached_read),0), COALESCE(SUM(tokens_cached_write),0), COALESCE(SUM(reasoning_tokens),0),
       COALESCE(SUM(context_tokens_pre),0), COALESCE(SUM(context_tokens_saved),0),
       COALESCE(SUM(tokens_saved),0),
       COALESCE(MAX(tokens_in),0), COALESCE(MAX(tokens_out),0),
       COALESCE(SUM(CASE WHEN compression_applied=1 THEN 1 ELSE 0 END),0),
       COALESCE(SUM(CASE WHEN compression_applied=1 THEN tokens_saved ELSE 0 END),0),
       COALESCE(SUM(CASE WHEN compression_applied=0 AND compression_saved_notional>0 THEN 1 ELSE 0 END),0),
       COALESCE(SUM(CASE WHEN compression_applied=0 THEN compression_saved_notional ELSE 0 END),0),
       COALESCE(SUM(CASE WHEN `+zeroTokenStep+` THEN 1 ELSE 0 END),0)
FROM calls`+where, sargs...)
	if err := row.Scan(&sum.Count, &sum.Tin, &sum.Tout, &sum.Cread, &sum.Cwrite,
		&sum.Reasoning, &sum.ContextPre, &sum.ContextSaved, &sum.CompressionSaved, &sum.MaxTin, &sum.MaxTout,
		&sum.AppliedCalls, &sum.AppliedSaved, &sum.DeclinedCalls, &sum.HeldNotional, &sum.EmptySteps); err != nil {
		s.writeInternalErr(w, "requests: parse error", err)
		return
	}

	rows, err := s.queryCalls(r.Context(), where, args, order, limit)
	if err != nil {
		s.writeInternalErr(w, "requests: error", err)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"rows": rows,
		"summary": map[string]any{
			"count": sum.Count, "tin": sum.Tin, "tout": sum.Tout,
			"cread": sum.Cread, "cwrite": sum.Cwrite, "reasoning": sum.Reasoning,
			"context_pre": sum.ContextPre, "context_saved": sum.ContextSaved,
			"compression_saved": sum.CompressionSaved, "max_tin": sum.MaxTin, "max_tout": sum.MaxTout,
			"applied_calls": sum.AppliedCalls, "applied_saved": sum.AppliedSaved,
			"declined_calls": sum.DeclinedCalls, "held_notional": sum.HeldNotional,
			"empty_steps": sum.EmptySteps,
		},
		"filter": map[string]any{
			"from": from.Format(time.RFC3339), "to": to.Format(time.RFC3339),
			"min_tin": bounds["min_tin"], "max_tin": bounds["max_tin"],
			"min_tout": bounds["min_tout"], "max_tout": bounds["max_tout"],
			"limit": limit, "sort": sortKey,
			"account": q.Get("account"), "model": q.Get("model"), "alias": q.Get("alias"), "client": q.Get("client"), "session": q.Get("session"), "id": id,
			"hide_empty": hideEmpty,
		},
	})
}
