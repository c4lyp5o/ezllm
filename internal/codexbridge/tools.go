package codexbridge

import (
	"context"
	"encoding/json"
	"github.com/c4lyp5o/ezllm/internal/bridgeutil"
	"time"
)

// Continuation (operator decision §4.6): a turn that stops on client tool calls
// keeps its child alive, the model's turn blocked on the pending calls. The
// follow-up request — the client's tool results, matched by tool_call_id —
// answers those calls and the same turn resumes with its state intact. A parked turn holds no concurrency slot; it is bounded by
// ToolHold and MaxParked, and a follow-up that finds nothing parked falls back
// to the stateless transcript replay.

type parkedTurn struct {
	caller     string
	hasHistory bool
	parentHash [32]byte
	c          *child
	st         *turnState
	ids        []string
	at         time.Time
	timer      *time.Timer
}

func (r *Runner) toolHold() time.Duration {
	if r.ToolHold > 0 {
		return r.ToolHold
	}
	return 10 * time.Minute
}

func (r *Runner) maxParked() int {
	if r.MaxParked > 0 {
		return r.MaxParked
	}
	return 8
}

// park registers a stopped turn under each of its pending call ids.
func (r *Runner) park(c *child, st *turnState, res Result) {
	calls := res.ToolCalls
	pt := &parkedTurn{c: c, st: st, at: time.Now(), caller: st.caller, hasHistory: st.hasHistory, parentHash: st.historyHash}
	r.pmu.Lock()
	if r.shut {
		r.pmu.Unlock()
		c.dispose() // shutting down: nothing will ever resume it
		return
	}
	if r.parked == nil {
		r.parked = map[string]*parkedTurn{}
	}
	var evict []*parkedTurn
	for len(r.uniqueParked()) >= r.maxParked() {
		oldest := r.oldestParked()
		r.unregister(oldest)
		evict = append(evict, oldest)
	}
	// A CLI may recycle native IDs in another child. Never overwrite another
	// parked conversation; aliases are client-facing only, replies use RPC IDs.
	st.mu.Lock()
	for i := range calls {
		original := calls[i].ID
		if r.idParked(original) {
			alias := "call_" + bridgeutil.RandomHex(16)
			for r.idParked(alias) {
				alias = "call_" + bridgeutil.RandomHex(16)
			}
			rpcID := st.replyTo[original]
			delete(st.replyTo, original)
			st.replyTo[alias] = rpcID
			calls[i].ID = alias
		}
		pt.ids = append(pt.ids, calls[i].ID)
	}
	if st.hasHistory {
		pt.parentHash = assistantHash(st.historyHash, res)
	}
	st.mu.Unlock()
	for _, id := range pt.ids {
		r.parked[parkKey(pt.caller, id)] = pt
	}
	pt.timer = time.AfterFunc(r.toolHold(), func() {
		r.pmu.Lock()
		live := r.parked[parkKey(pt.caller, pt.ids[0])] == pt
		if live {
			r.unregister(pt)
		}
		r.pmu.Unlock()
		if live {
			r.logf("codex-bridge: parked tool turn expired without results calls=%d", len(pt.ids))
			pt.c.dispose()
		}
	})
	r.pmu.Unlock()
	for _, e := range evict {
		r.logf("codex-bridge: parked tool turn evicted (MaxParked) calls=%d", len(e.ids))
		e.c.dispose()
	}
}

// parkKey scopes a parked turn to its authenticated caller. A caller can only
// ever find its own parked turns: another caller's call id, however obtained,
// matches nothing and falls back to the stateless transcript replay.
func parkKey(caller, id string) string { return caller + "\x00" + id }

// idParked reports whether any caller's parked turn already uses id; pmu must
// be held. Lookups are scoped per caller, but client-facing ids stay unique
// across callers so a recycled native id never shows up twice. MaxParked bounds
// the scan to a handful of turns.
func (r *Runner) idParked(id string) bool {
	for pt := range r.uniqueParked() {
		for _, used := range pt.ids {
			if used == id {
				return true
			}
		}
	}
	return false
}

// takeParked removes and returns the parked turn these results answer.
func (r *Runner) takeParked(req Request) (*parkedTurn, error) {
	r.pmu.Lock()
	defer r.pmu.Unlock()
	for id := range req.ToolResults {
		if pt, ok := r.parked[parkKey(req.CallerID, id)]; ok {
			hash := req.toolParentHash
			if !req.hasHistory {
				hash = inputHash(req.Input)
			}
			if pt.hasHistory != req.hasHistory || pt.parentHash != hash {
				return nil, nil
			}
			r.unregister(pt)
			pt.timer.Stop()
			return pt, nil
		}
	}
	return nil, nil
}

// unregister drops every id of pt; pmu must be held.
func (r *Runner) unregister(pt *parkedTurn) {
	for _, id := range pt.ids {
		if key := parkKey(pt.caller, id); r.parked[key] == pt {
			delete(r.parked, key)
		}
	}
}

func (r *Runner) uniqueParked() map[*parkedTurn]bool {
	seen := map[*parkedTurn]bool{}
	for _, pt := range r.parked {
		seen[pt] = true
	}
	return seen
}

func (r *Runner) oldestParked() *parkedTurn {
	var oldest *parkedTurn
	for pt := range r.uniqueParked() {
		if oldest == nil || pt.at.Before(oldest.at) {
			oldest = pt
		}
	}
	return oldest
}

// ParkedTurns reports how many turns wait for tool results (for /status).
func (r *Runner) ParkedTurns() int {
	r.pmu.Lock()
	defer r.pmu.Unlock()
	return len(r.uniqueParked())
}

// resume answers a parked turn's pending calls with the client's results and
// streams the rest of the turn — possibly to the next tool stop.
func (r *Runner) resume(ctx context.Context, pt *parkedTurn, req Request, sink func(Delta) error) (Result, error) {
	pt.c.bind(ctx) // the follow-up request now owns the child's lifetime
	st := pt.st
	st.mu.Lock()
	st.sink = sink
	if req.hasHistory {
		st.historyHash = req.historyHash
	}
	pending := st.replyTo
	st.replyTo = map[string]json.RawMessage{}
	st.calls = nil
	st.callsReady = false
	if st.batch != nil {
		st.batch.Stop()
		st.batch = nil
	}
	st.mu.Unlock()

	for callID, rpcID := range pending {
		text, ok := req.ToolResults[callID]
		if !ok {
			pt.c.conn.reply(rpcID, map[string]any{"success": false, "contentItems": []any{
				map[string]any{"type": "inputText", "text": "the client returned no result for this call"}}}, nil)
			continue
		}
		pt.c.conn.reply(rpcID, map[string]any{"success": true, "contentItems": toolContent(text, req.toolParts[callID])}, nil)
	}

	res, park, err := r.segment(ctx, pt.c, st)
	if err != nil {
		pt.c.dispose()
		return Result{}, err
	}
	if park {
		if !pt.c.release() {
			pt.c.dispose()
			return Result{}, r.childErr(ctx, pt.c, "turn", ctx.Err())
		}
		r.park(pt.c, st, res)
		return res, nil
	}
	if pt.c.lease != nil && ctx.Err() == nil && validTemplateUsage(pt.st.usage) {
		pt.c.lease.good.Store(true)
	}
	pt.c.dispose()
	return res, nil
}

// toolContent is one tool result as the app-server's content items: its text,
// or its parts in order when it carries pictures.
func toolContent(text string, parts []UserInput) []any {
	if len(parts) == 0 {
		return []any{map[string]any{"type": "inputText", "text": text}}
	}
	items := make([]any, 0, len(parts))
	for _, p := range parts {
		if p.Type == "image" {
			items = append(items, map[string]any{"type": "inputImage", "imageUrl": p.URL})
			continue
		}
		items = append(items, map[string]any{"type": "inputText", "text": p.Text})
	}
	return items
}

// Shutdown reaps every parked child and stops their hold timers; a turn that
// stops on tool calls afterwards is closed instead of parked. Parked children
// outlive their HTTP request by design, so an HTTP drain alone never reached
// them. Active runs end through their own request contexts.
func (r *Runner) Shutdown() {
	r.shutdownTemplates()
	r.pmu.Lock()
	r.shut = true
	var reap []*parkedTurn
	for pt := range r.uniqueParked() {
		r.unregister(pt)
		pt.timer.Stop()
		reap = append(reap, pt)
	}
	r.pmu.Unlock()
	for _, pt := range reap {
		pt.c.dispose()
	}
	r.waitTemplateCleanup()
}
