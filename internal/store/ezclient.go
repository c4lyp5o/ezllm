package store

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/c4lyp5o/ezllm/internal/provider"
)

// The ez apps' integration reads (docs/design/ez-client-integration-design.md):
// model cards for configuration, and the cost of one call or one session for
// the client that made it.

// ModelCardRow is one catalog model with what an app needs to configure itself.
type ModelCardRow struct {
	AccountID  int64
	Namespace  string
	ModelID    string
	BaseURL    string
	MaxContext int64 // the account's declared context window; 0 = unknown
	Chat       *bool
	Anthropic  *bool
	Responses  *bool
	Reasoning  provider.ReasoningRule
}

// ListModelCards returns every model of an enabled account, the same set
// /v1/models lists, with the account's context window and the model's
// learned reasoning vocabulary.
func (d *DB) ListModelCards(ctx context.Context) ([]ModelCardRow, error) {
	rows, err := d.r.QueryContext(ctx, `
SELECT a.id, a.namespace, m.model_id, a.base_url, COALESCE(a.max_context_tokens, 0),
       m.proto_chat, m.proto_anthropic, m.proto_responses, m.reasoning_vocab, m.reasoning_required
FROM accounts a
JOIN models m ON m.account_id = a.id
WHERE a.enabled = 1
ORDER BY a.namespace, m.model_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ModelCardRow{}
	for rows.Next() {
		var c ModelCardRow
		var po, pa, pr, required sql.NullInt64
		var vocab sql.NullString
		if err := rows.Scan(&c.AccountID, &c.Namespace, &c.ModelID, &c.BaseURL, &c.MaxContext,
			&po, &pa, &pr, &vocab, &required); err != nil {
			return nil, err
		}
		c.Chat, c.Anthropic, c.Responses = nullBoolPtr(po), nullBoolPtr(pa), nullBoolPtr(pr)
		c.Reasoning = reasoningRuleFrom(vocab, required)
		out = append(out, c)
	}
	return out, rows.Err()
}

// CostRowOf is one ledger row of a client's call or session, priced the way
// the cost report prices it: the newest USD rate in effect on the row's day,
// and no cost (nil) when the model has none.
type CostRowOf struct {
	ID                int64
	TS                string
	CallID            string
	Status            int
	Account           string
	AccountID         int64
	BaseURL           string
	Model             string
	Alias             string
	TokensIn          int64
	TokensOut         int64
	CachedRead        int64
	CachedWrite       int64
	Reasoning         int64
	Saved             int64
	UpstreamRequestID string
	FailedRequestIDs  string
	USD               *float64
}

// costRowsLimit bounds one session read: a session that ran longer than this
// reports its newest rows only, and says so.
const costRowsLimit = 20000

const costRowsSelect = `
SELECT c.id, c.ts, c.call_id, c.status, c.account, COALESCE(c.account_id, 0),
       COALESCE((SELECT a.base_url FROM accounts a WHERE a.id = c.account_id), ''),
       c.model, c.alias, c.tokens_in, c.tokens_out, c.tokens_cached_read, c.tokens_cached_write,
       c.reasoning_tokens, COALESCE(c.tokens_saved, 0), c.upstream_request_id, c.failed_request_ids,
       (SELECT CASE WHEN UPPER(TRIM(p.currency)) = 'USD' THEN
                 (c.tokens_in*p.price_in + c.tokens_out*p.price_out
                + c.tokens_cached_read*p.price_cache_read + c.tokens_cached_write*p.price_cache_write)/1e6 END
          FROM model_prices p
         WHERE p.account_id = c.account_id AND p.model_id = c.model
           AND p.effective_from <= date(c.ts)
         ORDER BY p.effective_from DESC LIMIT 1)
FROM calls c`

// clientCallQuery repeats the condition of the partial index idx_calls_call_id:
// without it SQLite reads every row of the client.
const clientCallQuery = costRowsSelect + `
 WHERE c.call_id = ? AND c.call_id != '' AND c.client = ?
 ORDER BY c.id`

// ClientCallRows returns the rows of one call id, oldest first: failed
// attempts, then the row that answered the client. Another client's call
// reads as no rows.
func (d *DB) ClientCallRows(ctx context.Context, client, callID string) ([]CostRowOf, error) {
	return d.costRows(ctx, clientCallQuery, callID, client)
}

// ClientSessionRows returns the client's rows for one X-Ezllm-Session id,
// oldest first, at most costRowsLimit of the newest. truncated reports that
// older rows were left out.
func (d *DB) ClientSessionRows(ctx context.Context, client, session string) (rows []CostRowOf, truncated bool, err error) {
	rows, err = d.costRows(ctx, `SELECT * FROM (`+costRowsSelect+`
 WHERE c.session_id = ? AND c.client = ?
 ORDER BY c.id DESC LIMIT ?) ORDER BY 1`, session, client, costRowsLimit+1)
	if err != nil {
		return nil, false, err
	}
	if len(rows) > costRowsLimit {
		return rows[1:], true, nil
	}
	return rows, false, nil
}

func (d *DB) costRows(ctx context.Context, q string, args ...any) ([]CostRowOf, error) {
	rs, err := d.r.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("cost rows: %w", err)
	}
	defer rs.Close()
	out := []CostRowOf{}
	for rs.Next() {
		var r CostRowOf
		var usd sql.NullFloat64
		if err := rs.Scan(&r.ID, &r.TS, &r.CallID, &r.Status, &r.Account, &r.AccountID, &r.BaseURL,
			&r.Model, &r.Alias, &r.TokensIn, &r.TokensOut, &r.CachedRead, &r.CachedWrite,
			&r.Reasoning, &r.Saved, &r.UpstreamRequestID, &r.FailedRequestIDs, &usd); err != nil {
			return nil, err
		}
		if usd.Valid {
			v := usd.Float64
			r.USD = &v
		}
		out = append(out, r)
	}
	return out, rs.Err()
}
