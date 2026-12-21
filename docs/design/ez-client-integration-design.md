# ez clients on ezllm: one handshake, a call id, cost per task

Status: proposed 2026-12-20 for 2.7.0, after 2.6.1 is released. Not built.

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
  `context_size`, but `/v1/models` lists it only for combos.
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
{"ezllm":"2.7.0","api":1,"client":"ezharness-laptop",
 "features":["models","call_id","calls","sessions","budget"]}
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
 {"id":"tokenrouter/glm-5","kind":"model","protocols":["chat","anthropic"],
  "context_size":200000,
  "reasoning":{"values":["none","low","high","max"],"required":false},
  "bridge":false,
  "price_per_mtok":{"in":0.6,"out":2.2,"cache_read":0.11,"cache_write":null}},
 {"id":"coder","kind":"combo","protocols":["chat"],"context_size":128000,
  "reasoning":{"values":["low","high"],"required":false},
  "bridge":false,"price_per_mtok":null}
]}
```

- `reasoning.values` is what ezllm learned for that account and model (the
  same rule `clampReasoning` applies). `null` means nothing learned yet, so the
  app sends what it is configured with. For a combo it is the intersection over
  enabled hops; `required` is true if any hop requires reasoning.
- `context_size`: a combo's configured value, or the model's. `null` when
  unknown. Schema 41 adds an operator-set `context_size` to each catalog model.
  It is edited in the dashboard; ezllm does not guess it.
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

Set at commit, before the first byte, on success and on ezllm's own errors.

| Header | Example | Notes |
| --- | --- | --- |
| `X-Ezllm-Call` | `c_01JFQ8M3W2Z9K7` | New. Generated at admission and stored in the new `calls.call_id` column (indexed, schema 41). Present for bridges too. |
| `X-Ezllm-Served-By` | `vercel/xiaomi/mimo-v2.6-flash` | The hop that answered, after any failover. |
| `X-Ezllm-Attempts` | `2` | Hops tried, counting the one that answered. |
| `X-Ezllm-Budget` | `usd=3.20; tokens=812000; window=monthly` | Only when the token has a cap. What is left before this call, from the spend cache (up to its TTL stale, as docs/API.md already says). |

The provider's `X-Request-Id` keeps passing through unchanged.

### 5. After the call: `GET /v1/ezllm/calls/{call_id}`

Cost is not known when headers go out, least of all for a stream. The app asks
after it has read the whole response.

```json
{"call_id":"c_01JFQ8M3W2Z9K7","status":200,"served_by":"vercel/xiaomi/mimo-v2.6-flash",
 "attempts":2,"bridge":false,
 "tokens":{"in":18234,"out":912,"cache_read":15000,"cache_write":0,"reasoning":310},
 "cost_usd":0.0031,"compression_saved_tokens":2104,
 "upstream_request_id":"req_abc","failed_request_ids":["req_xyz"]}
```

A call of another token is `404`, the same as an unknown id. A call still in
flight is `404` with code `call_pending`.

### 6. Session totals: `GET /v1/ezllm/sessions/{session}`

```json
{"session":"ezh-7f3a","calls":31,"failed":1,
 "tokens":{"in":402118,"out":18220,"cache_read":350000},
 "cost_usd":0.42,"unpriced_calls":0,
 "first":"2026-12-22T09:10:03Z","last":"2026-12-22T09:41:55Z",
 "by_model":[{"model":"tokenrouter/glm-5","calls":29,"cost_usd":0.40}]}
```

Scoped to the calling token, because session ids are chosen by clients
(`compress/sessionmemo.go` `ClientSession` already scopes them the same way).

### 7. Cap refusals carry a code

The spend cap 429 (`server/spend_cap.go` `admitSpend`) and the token budget 429
gain `code: "spend_cap_reached"` / `"token_cap_reached"`, and `Retry-After`
when the window's reset time is known. Today an app has to read the message
text to tell a cap from a provider's rate limit.

### ezllm work list

- `internal/server/ezclient.go`: the four handlers, routes in `server.go`.
- Store, schema 41: `calls.call_id` (indexed), `calls.app`, catalog
  `context_size`. docs/API.md field updates in the same change.
- Proxy: call id at admission; response headers at commit; the
  proxy-error path writes `X-Ezllm-Call` too.
- Dashboard: filter by app, call id in the request detail, model
  `context_size` field, session view.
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
- **Budget guard for unattended tasks**: when `X-Ezllm-Budget` falls below a
  threshold (default 10% of the cap), the agent finishes the current step,
  saves the session and messages you on Matrix. It never retries a
  `spend_cap_reached` 429.

### ezcode

- **Detect** at startup; the status line shows `ezllm` when found.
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

## Open questions

1. **Context sizes**: operator-entered only (proposed), or seeded from a
   built-in list that would need upkeep?
2. **Session id for ezcode**: one per launch (proposed), or one per reviewed
   branch so the cost of reviewing a change adds up across launches?
3. **Budget threshold**: 10% of the cap by default, or a fixed amount?

## Later, not in 2.7.0

- Compression hints: ezharness marks tool output so ezllm compresses exactly
  that.
- ezllm alerts (bridge down, cap reached) delivered into ezharness's Matrix
  chat through a webhook.
- A documented recipe of per-job combos: a fast one for the safety check, a
  strong one for reviews.
