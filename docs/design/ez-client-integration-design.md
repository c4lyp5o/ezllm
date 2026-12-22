# ez clients on ezllm: one handshake, a call id, cost per task

Status: decided 2026-12-22; the ezllm side is built for 2.7.0 (schema v41). The
reference for the wire is docs/API.md, "Apps that know ezllm".

ezcode and ezharness talk to ezllm as they would to any OpenAI or Anthropic
endpoint. This record designs a tight integration: when either app finds ezllm
behind its `base_url`, it configures itself from ezllm, labels every call, and
can show what a task cost. Against any other endpoint both apps work exactly as
they do today.

## Why

Measured in the prod ledger, 2026-12-17 to 2026-12-20:

| Seen | Count | Cause |
| --- | --- | --- |
| ezharness, tokenrouter 400 `reasoning_effort` | 27 | The app sent an effort the model does not take. ezllm had already learned the right values for other wordings. |
| ezcode, vercel 400 `messages.1.tool_calls` null | 14 | The app sent a field one provider refuses. |

What else the code shows:

- Both apps learn refusals by trial. ezcode strips rejected options per
  endpoint (`ezcode/src/llm.rs` `OptionalParams::strip_rejected`), so each new
  session can pay the same failed request again. ezllm already stores what it
  learned per account and model (`store/catalog.go` `LearnModelReasoning`).
- Neither app sends `X-Ezllm-Session`, so ezllm's per-session grouping
  (`server/shape.go` `sessionOf`) is empty for them, and nothing can tell
  you what one task cost.
- Context windows are guesses. ezcode reads a configured size
  (`AiConfig`, `Limits::of`). ezharness estimates at about 3.5 bytes per token
  (`ezharness/src/llm/context.rs` `estimate_tokens`). ezllm knows a combo's
  `context_size` and an account's `max_context_tokens`, but `/v1/models` lists
  only the combo's, and the dashboard had no field for the account's.
- The client sees the provider's `X-Request-Id` for the last hop only
  (`proxy/headers.go` `copyResponseHeaders`). Subscription bridges send none.
  There is no id that points from an error in the app to the ledger row.

## Rules

1. **Standard surfaces stay standard.** `/v1/chat/completions`,
   `/v1/messages`, `/v1/responses` and `/v1/models` keep their shapes. SDKs and
   other tools must see no difference.
2. **Everything extra is additive.** New paths live under `/v1/ezllm/`. New
   request headers are `X-Ezllm-*` and never reach a provider. New response
   headers are `X-Ezllm-*`, which other clients ignore.
3. **The apps degrade to plain mode.** If the handshake fails, for any reason,
   the app sends nothing ezllm-specific and behaves as it does today.
4. **A token sees only its own data.** Every new read is scoped to the calling
   client token. The dashboard keeps its own admin view.
5. **`/healthz` is untouched.** Its two-field contract stays; the handshake has
   its own path.

## ezllm side

### 1. Handshake: `GET /v1/ezllm`

Auth: `infer` role, like `/v1/models`.

```json
{"api":1,"client":"my-app","ezllm":"2.6.1","features":["models","call_id","calls","sessions","budget"]}
```

`api` is the integration contract version. It changes only on a breaking change
to anything in this record. `features` lets an app use what exists and skip the
rest. `client` is the calling token's name, so the app can show which key it is
using.

Apps call it once per `base_url` at startup, with a 2-second timeout. Any
answer but a 200 with `"api":1` means plain mode.

### 2. Model cards: `GET /v1/ezllm/models`

Only the models and combos the calling token may use (`ClientAllowsModel`).

```json
{"data":[
 {"bridge":false,"context_size":200000,"id":"up/gpt-6-luna","kind":"model",
  "price_per_mtok":{"cache_read":0.11,"cache_write":0,"in":0.6,"out":2.2},"protocols":null,
  "reasoning":{"required":false,"values":["none","low","high","max"]}},
 {"bridge":false,"context_size":128000,"id":"coder","kind":"combo","price_per_mtok":null,"protocols":null,
  "reasoning":{"required":false,"values":["none","low","high","max"]}}
]}
```

- `reasoning.values` is what ezllm learned for that account and model (the
  same rule `clampReasoning` applies). `null` means nothing learned yet, so the
  app sends what it is configured with. For a combo it is the intersection over
  enabled hops; `required` is true if any hop requires reasoning.
- `context_size`: a combo's configured value, or the provider's declared
  context window (`accounts.max_context_tokens`, which already filters
  requests that are too long). `null` when unknown. The provider edit form
  gains a **Context window (tokens)** field; ezllm does not guess it.
- `bridge`: the account is a loopback subscription bridge
  (`provider.IsLoopbackBase`). Apps use it to expect no provider request id and
  higher first-word latency.
- `price_per_mtok`: from `model_prices`; `null` when unpriced, the same honesty
  rule as the cost report.

### 3. Request headers, app to ezllm

| Header | Value | Use |
| --- | --- | --- |
| `X-Ezllm-Session` | Exists today. ezharness: its conversation id. ezcode: one id per launch per repository. | Groups a task's calls. |
| `X-Ezllm-App` | `ezharness/1.4.0`, `ezcode/0.9.2` | New ledger column `app` (schema 41). The dashboard can filter and split usage by app. |

Both join `stripAlways` in `proxy/headers.go`, so no provider sees them. The
CORS list drops the stale `X-Ezllm-Client`, which nothing sets.

### 4. Response headers, ezllm to app

`X-Ezllm-Call` is set before dispatch, so ezllm's own errors carry it too;
`X-Ezllm-Served-By` and `X-Ezllm-Attempts` are set at commit, when the hop is
known; `X-Ezllm-Budget` is set at authentication. An upstream's `X-Ezllm-*`
headers are dropped, so these always speak for this gateway.

| Header | Example | Notes |
| --- | --- | --- |
| `X-Ezllm-Call` | `c_01JFQ8M3W2Z9K7` | New. Generated at admission and stored in the new `calls.call_id` column (indexed, schema 41). Present for bridges too. |
| `X-Ezllm-Served-By` | `vercel/xiaomi/mimo-v2.6-flash` | The hop that answered, after any failover. |
| `X-Ezllm-Attempts` | `2` | Hops tried, counting the one that answered. |
| `X-Ezllm-Budget` | `usd=3.20/monthly; tokens=812000/daily` | Only when the token has a cap. What is left before this call, each with its own window, from the spend cache (up to its TTL stale, as docs/API.md already says). |

The provider's `X-Request-Id` keeps passing through unchanged.

### 5. After the call: `GET /v1/ezllm/calls/{call_id}`

Cost is not known when headers go out, least of all for a stream. The app asks
after it has read the whole response.

```json
{"bridge":false,"call_id":"c_83e0e992868c14c2ae84","compression_saved":0,"cost_usd":0.005597,
 "failed_request_ids":"","requested":"up/gpt-6-luna","rows":1,"served_by":"up/gpt-6-luna","status":200,
 "tokens":{"cache_read":15000,"cache_write":0,"in":3234,"out":912,"reasoning":0},
 "ts":"2026-12-22T00:05:19.474Z","unpriced_rows":0,"upstream_request_id":"req_7Hq2"}
```

A call of another token is `404`, the same as an unknown id, and so is a call
whose row is not written yet (the ledger flushes every 250 ms): the app asks
after reading the whole response and retries once. `tokens` and `cost_usd` add
up the answer and any failed attempt that reported usage.

### 6. Session totals: `GET /v1/ezllm/sessions/{session}`

```json
{"by_model":[{"cost_usd":0.005597,"model":"up/gpt-6-luna","rows":1}],"calls":1,"compression_saved":0,
 "cost_usd":0.005597,"failed":0,"first":"2026-12-22T00:05:19.474Z","last":"2026-12-22T00:05:19.474Z",
 "rows":1,"session":"ezh-7f3a","tokens":{"cache_read":15000,"cache_write":0,"in":3234,"out":912,"reasoning":0},
 "truncated":false,"unpriced_rows":0}
```

Scoped to the calling token, because session ids are chosen by clients
(`compress/sessionmemo.go` `ClientSession` already scopes them the same way).

### 7. Cap refusals carry a reason

The spend cap 429 (`server/spend_cap.go` `admitSpend`) and the token budget 429
gain `reason: "spend_cap_reached"` / `"token_cap_reached"`. Today an app has to
read the message text to tell a cap from a provider's rate limit. `code` keeps
its number: changing its type would break clients that read it.

### ezllm work list

- `internal/server/ezclient.go`: the four handlers, routes in `server.go`.
- Store, schema 41: `calls.call_id` (indexed), `calls.app`. docs/API.md field
  updates in the same change.
- Proxy: call id at admission; response headers at commit; the
  proxy-error path writes `X-Ezllm-Call` too.
- Dashboard: call id and app in the request detail; the provider's context
  window in its edit form. A filter by app and a session view are later work.
- Docs: docs/API.md section, and one user page, "Use ezllm with ezcode and
  ezharness".

## App side

### ezharness

- **Detect** at startup; `ezharness doctor` prints `ezllm 2.7.0 found`
  or `plain endpoint`.
- **Headers** in `src/llm.rs` `model_headers`, the one place every request is
  built, so the checker, compaction and the main loop all carry them.
- **Model card**: effort only from `reasoning.values`; context window from
  `context_size` unless the user set one. `doctor` warns when
  `checker_model` is a bridge, because the safety check would wait on CLI
  start-up.
- **Errors** show `call c_…` so you can find the row in the dashboard.
- **Cost**: `/cost` shows the session's totals; the browser UI and the
  Matrix digest show what each task cost.
- **Budget guard for unattended tasks**: when what `X-Ezllm-Budget` says is
  left falls below three times the cost of the last step (from
  `/v1/ezllm/calls/{id}`), the agent finishes the current step, saves the
  session and messages you on Matrix. It never retries a `spend_cap_reached`
  429.

### ezcode

- **Detect** at startup; the status line shows `ezllm` when found.
- **Session**: one `X-Ezllm-Session` id per launch, so the cost shown is this
  run's.
- **Headers** where requests are built in `src/llm.rs` (the chat and the
  compaction calls).
- **Model card** seeds `ProviderOptions` so the first request is already
  valid, and `Limits::of` takes `context_size` when the user set none.
- **Status bar** shows the session's cost after each AI run, and error lines
  show the call id.

## Rollout

1. ezllm 2.7.0 ships the endpoints and headers. They are additive, so current
   apps see no change.
2. ezharness and ezcode releases add detection. Against an older ezllm the
   handshake is a 404, so they run in plain mode.

## Tests that must fail without the change

- ezllm: the new request headers never reach the upstream; a call lookup by
  another token is a 404; a combo's `reasoning.values` is the intersection of
  its hops; `X-Ezllm-Call` is set on a proxy error and on a bridge call;
  `/v1/models` output is byte-identical to before.
- Apps: a fake server that answers 404 on `/v1/ezllm` gets requests with no
  `X-Ezllm-*` header; one that answers the handshake gets both headers and an
  effort from the model card.

## Decisions (2026-12-22)

1. **Context sizes** are entered by the operator, per provider, in the
   dashboard. No built-in list: a stale size is worse than none, because the
   app would summarise too late.
2. **ezcode's session** is one per launch. Per branch would add up a review's
   cost across days, but long-lived branches would add up for months.
3. **The budget guard** stops when what is left is less than three times the
   cost of the last step. A share of the cap is too late for a small cap and
   too early for a large one; the last step's cost scales with the work.

## Later, not in 2.7.0

- Compression hints: ezharness marks tool output so ezllm compresses exactly
  that.
- ezllm alerts (bridge down, cap reached) delivered into ezharness's Matrix
  chat through a webhook.
- A documented recipe of per-job combos: a fast one for the safety check, a
  strong one for reviews.
