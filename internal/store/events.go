package store

import "slices"

// CallEvent is one committed ledger row, shaped for the dashboard feed.
type CallEvent struct {
	TS      string `json:"ts"`
	Client  string `json:"client"`
	Surface string `json:"surface"`
	Alias   string `json:"alias"`
	Account string `json:"account"`
	Model   string `json:"model"`
	Status  int    `json:"status"`
	Stream  bool   `json:"stream"`
	TTFTMs  *int64 `json:"ttft_ms,omitempty"`
	TotalMs *int64 `json:"total_ms,omitempty"`
	// SlotWaitMs is a subscription bridge's wait for a CLI slot (v37).
	SlotWaitMs *int64 `json:"slot_wait_ms,omitempty"`
	// The provider's own request ids (v40).
	UpstreamRequestID string `json:"upstream_request_id,omitempty"`
	FailedRequestIDs  string `json:"failed_request_ids,omitempty"`
	// ezllm's own request id and the calling app (v41).
	CallID      string `json:"call_id,omitempty"`
	App         string `json:"app,omitempty"`
	TokensIn    int64  `json:"tokens_in"`
	TokensOut   int64  `json:"tokens_out"`
	CachedRead  int64  `json:"tokens_cached_read"`
	CachedWrite int64  `json:"tokens_cached_write"`
	Reasoning   int64  `json:"reasoning_tokens"`
	Saved       int64  `json:"tokens_saved"`
	// SavedNotional is what a REJECTED rewrite would have saved. It is the only
	// number that proves the compression pipeline ran and declined, so the feed
	// can show "held back" instead of a bare 0 that reads as "never ran".
	SavedNotional int64 `json:"compression_saved_notional"`
	ContextPre    int64 `json:"context_tokens_pre"`
	ContextSaved  int64 `json:"context_tokens_saved"`
	// StreamOutcome is how a stream ended (schema v34, docs/design/hop-health-design.md):
	// completed / truncated / failed / client_gone, or "" for a non-stream.
	StreamOutcome string `json:"stream_outcome"`
	// Compression is the ledger stamp: "" (never mentioned), "off" /
	// "unknown-profile" / "disabled" (asked, no change), or the profile name.
	Compression string `json:"compression"`
	Applied     bool   `json:"applied"`
	// Translated marks a wire-translated hop (anthropic client -> openai-only
	// hop): the row's tokens_in is the vendor's INCLUSIVE total. Rendered as a
	// chip in the feed so translated traffic is countable, not inferred.
	Translated bool   `json:"translated"`
	Err        string `json:"error,omitempty"`
}

// SubscribeLedger returns a channel of committed batches plus its cancel func.
// The publish pipeline is single-producer, so channel order == commit order.
// Buffers only bound memory: a full channel DROPS (never blocks the ledger),
// honoring invariant #5 — a slow dashboard must not touch inference latency.
func (d *DB) SubscribeLedger(buf int) (<-chan []Call, func()) {
	ch := make(chan []Call, buf)
	d.sinkMu.Lock()
	d.subs = append(d.subs, ch)
	d.sinkMu.Unlock()
	return ch, func() {
		d.sinkMu.Lock()
		defer d.sinkMu.Unlock()
		// Remove AND close under the same lock publish sends with, otherwise a
		// concurrent publish can send on a closed channel (panic).
		d.subs = slices.DeleteFunc(d.subs, func(c chan []Call) bool { return c == ch })
		close(ch)
	}
}

// ObserveLedger registers fn to see every committed ledger batch, in order,
// exactly once. Unlike SubscribeLedger it never drops a batch: fn runs on the
// ledger goroutine, so it must be fast and must not retain rows (the batch
// buffer is reused). A nil fn removes the observer. Metrics counters use it so
// a scrape counts what the ledger committed, with no work on the request path.
func (d *DB) ObserveLedger(fn func([]Call)) {
	if fn == nil {
		d.observer.Store(nil)
		return
	}
	d.observer.Store(&fn)
}

func (d *DB) observe(rows []Call) {
	if fn := d.observer.Load(); fn != nil && len(rows) > 0 {
		(*fn)(rows)
	}
}

func (d *DB) publish(rows []Call) {
	// Barrier flushes commit nothing; publishing an empty batch would show up
	// downstream as a phantom "no-op" event.
	if len(rows) == 0 {
		return
	}
	// rows is already a private snapshot owned by the ledger loop.
	batch := rows
	d.sinkMu.Lock()
	defer d.sinkMu.Unlock()
	for _, ch := range d.subs {
		select { // non-blocking: a slow consumer DROPS, never stalls the ledger
		case ch <- batch:
		default:
		}
	}
}

// EventFromCall projects a ledger row onto the wire shape.
func EventFromCall(c Call) CallEvent {
	e := CallEvent{
		TS:     c.TS.UTC().Format("2006-01-02T15:04:05.000Z07:00"),
		Client: c.Client, Surface: string(c.Surface), Alias: c.Alias,
		Account: c.Account, Model: c.Model, Status: c.Status,
		Stream:   c.Stream,
		TokensIn: c.TokensIn, TokensOut: c.TokensOut,
		CachedRead: c.TokensCachedRead, CachedWrite: c.TokensCachedWrite,
		Reasoning: c.ReasoningTokens, Saved: c.TokensSaved,
		SavedNotional: c.TokensSavedNotional,
		ContextPre:    c.ContextTokensPre, ContextSaved: c.ContextTokensSaved,
		StreamOutcome: c.StreamOutcome,
		Compression:   c.CompressionProfile, Applied: c.CompressionApplied,
		Translated: c.Translated,
		Err:        c.Err,

		UpstreamRequestID: c.UpstreamRequestID,
		FailedRequestIDs:  c.FailedRequestIDs,
		CallID:            c.CallID,
		App:               c.App,
	}
	if c.TTFTms != nil {
		v := *c.TTFTms
		e.TTFTMs = &v
	}
	if c.Totalms != nil {
		v := *c.Totalms
		e.TotalMs = &v
	}
	if c.SlotWaitms != nil {
		v := *c.SlotWaitms
		e.SlotWaitMs = &v
	}
	return e
}
