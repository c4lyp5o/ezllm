# ezllm API reference

Status codes: `200` ok · `201` created · `400` bad request (incl. an admin JSON body over 1 MiB,
unknown fields, or trailing data after the object) **or surface-pin refusal** ·
`401` no/invalid client token · `403` token lacks `admin`, or a cookie-authenticated write
from another origin · `404` unknown id or endpoint, or a combo or provider that is turned off · `409` conflict (refs exist; unconfirmed pin surface) ·
`413` inference body over `max_body_mib` · `422` **key test failed** (with `step`) · `429` at cap
(with `Retry-After` when a rate limit or an allowed-hours rule knows it) · `503 auth_unavailable`
when a client token cannot be checked, and `503 authorization_unavailable` when a client token's model allowlist cannot be read (inference
fails closed; a token with no row still has no policy).
Every route except `/healthz`, the dashboard's static files and the sign-in/setup endpoints
(`GET|POST /admin/setup`, `POST /admin/login`, `POST /admin/logout`) needs credentials: a client
token (`Authorization: Bearer …` or `x-api-key`) on `/v1/*`; on `/admin/*` an admin token or the
dashboard session (bearer or the `ezllm_session` cookie); on `/metrics` a token with the `metrics`
role and nothing else (not an admin token, not the dashboard session). Inference routes (every `/v1/*` route and the VS Code
alias) need a token with the `infer` role: any other valid token gets `403 forbidden`
"infer role required".

**Sign-in and setup limits.** Failed guesses and in-flight attempts share a
per-source limit of five: failures count for 15 minutes and in-flight attempts
count until they finish. A successful sign-in clears
that source's recorded failures. The in-memory source table holds at most 4,096
entries; when it is full, expired idle entries are removed, and a new source
receives 429 if no space is available. Entries reset on restart. Behind a reverse proxy
that is not on a private network, set `TRUSTED_PROXIES`, and retain an external
per-source rate limit for publicly reachable deployments.

**Cookie writes are same-origin only.** A `POST`/`PUT`/`PATCH`/`DELETE` authenticated by the
`ezllm_session` cookie is refused with `403` when the browser marks it as coming from another
origin (`Sec-Fetch-Site`, or `Origin` against `Host`) — including another port on the same
host. Bearer-token callers and non-browser clients are unaffected.

Errors are OpenAI-shaped: `{"error":{"type":"...","message":"...","code":422}}`.
`422` key-test failures add `step`, `upstream_status`, `upstream_error`, `hint` (see below).

---

## Inference

| Method | Path | Notes |
|---|---|---|
| GET | `/healthz` | no auth; **liveness + release version** — `{"status":"ok","version":"2.6.1"}` after a DB ping (503 `{"status":"down","version":"…"}` if the ping fails). Version is the only extra field; no counts/paths/uptime. |
| GET | `/metrics` | Prometheus text exposition. A token with the `metrics` role only; any other token → 403, the dashboard session → 401. Counters come from committed ledger rows, so a request does no metrics work. Names, labels and auth: [metrics.md](metrics.md). |
| GET | `/v1/models?protocol=` | `openai` (default) / `anthropic` shape; ids are `<namespace>/<model>`, plus one bare id per **enabled** combo |
| GET | `/v1/models/{model}` | One entry of that list (`/v1/models/acme/gpt-5` or a combo name), in the same shape; Anthropic's shape when the request carries `anthropic-version` or `?protocol=anthropic`. Unknown → `404 model_not_found` |
| POST | `/v1/chat/completions` | OpenAI stream + non-stream |
| POST | `/v1/messages` | Anthropic (`x-api-key` or Bearer) |
| POST | `/v1/messages/count_tokens` | Anthropic token count → `{"input_tokens":N}`. The model resolves like `/v1/messages`; up to three candidate hops on the Anthropic wire are asked in order (parked hops skipped, failures never park a hop). When none answers (bridges, translated hops, gateways without the endpoint) the gateway estimates over `system`, `messages`, `tools` and `tool_choice` (2 characters per token over the JSON; Anthropic measured about 2.35 on Sonnet 5.5, so the estimate runs about 15–20% high on purpose). `X-Ezllm-Token-Count: upstream\|estimate` says which. Same auth and model allowlist as `/v1/messages`; no ledger row, no budget. |
| POST | `/v1/responses` | OpenAI Responses |
| GET | `/v1beta/models`, `/v1beta/models/{model}` | Gemini shape: `{models:[{name:"models/<id>",…}]}` ([Gemini surface](#gemini-surface)) |
| POST | `/v1beta/models/{model}:generateContent`, `:streamGenerateContent`, `:countTokens` | Google Gemini API ([Gemini surface](#gemini-surface)) |
| POST | `/v1/embeddings`, `/v1/images/generations`, `/v1/audio/speech`, `/v1/audio/transcriptions` | Service surfaces; transcriptions is multipart |
| POST | `/v1/images/edits` | OpenAI image edit/inpaint — **multipart** (`model` form field swapped per hop) |
| POST | `/v1/moderations` | OpenAI Moderations |
| POST | `/v1/rerank` | Cohere/Voyage-style rerank (`query` + `documents`) |
| POST | `/v1/videos/generations`, `/v1/music/generations` | OpenAI-style media generation — passed through as-is; no common upstream standard, so the body is whatever the provider accepts |
| GET | `/v1/ezllm`, `/v1/ezllm/models`, `/v1/ezllm/calls/{id}`, `/v1/ezllm/sessions/{id}` | For apps that integrate with ezllm, such as ezcode and ezharness ([Apps that know ezllm](#apps-that-know-ezllm)) |

Service surfaces are never translated and have no probe column: a model's **chat** probe verdict
never makes it "unsupported" on a service endpoint (only `/admin/services/{surface}/test` proves
one).

**Surface pins (every inference POST, JSON and multipart).** A pin names one surface: a
chat-family wire (`chat`, `anthropic`, `responses`) or a service surface (`embeddings`,
`rerank`, …). With translation on (the default), a chat-family call to a model pinned to
another chat-family wire is translated to that wire; if a probe disproved the pinned wire, it
is refused with `400 wire_unsupported`. In every other case, a call on a surface other than the
pinned one is refused **before any upstream dial** with
`400 {"error":{"type":"pinned_surface","message":"...","pinned":"chat","requested_surface":"anthropic","code":400}}`.
The cases are a service endpoint and a chat-family pin (or the reverse), translation off, and a
pin that conflicts with `translation.responses_models`. Lookup errors fail closed (refuse), and
a refused combo hop refuses the whole request rather than silently skipping.

**Oversized body (every inference POST, including `/v1/audio/transcriptions`).** A request body
larger than `max_body_mib` (default 32) is refused **before any upstream dial** with
`413 {"error":{"code":413,"message":"request body exceeds 1048576 bytes","type":"invalid_request_error"}}`
(captured with `max_body_mib: 1`). The body is never truncated to the cap: earlier builds parsed
the cut-off JSON (a misleading `400`) or forwarded a cut-off multipart upload upstream.

**Client cancellation (`499`).** If the CALLER's context ends before the upstream answers — a closed
tab, a cancelled agent run, a shutdown — the hop is not charged. Cancellation is neither a success
nor a transport failure: it banks no strike and parks nothing (and clears no existing park either,
because an abandoned request learnt nothing about the hop). The request is recorded as `499` with
`client cancelled` in the ledger's error column instead of `502 upstream_error`, because the gateway
did not have a fault. A caller still reading receives
`499 {"error":{"code":499,"message":"client cancelled the request: …","type":"client_cancelled"}}`.

**Precedence over a parked fallback.** When the last hop answers a failover status, that response is
held so it can be committed if nothing else serves. A cancellation that arrives afterwards **discards
it** and returns `499`. A hop's error must never be reported as the reason a cancelled call ended.

`/v1/models` rows: namespaced ids carry the upstream's `owned_by` and, once probed, a `protocol`
map. A combo row is bare (`owned_by: "ezllm"`) and adds a non-standard `combo` key —
`{"strategy":"failover","hops":[{"account_id":1,"model":"mimo-v2.6-flash","enabled":true}],"context_size":200000}` — so a
picker can say what the name routes to; OpenAI clients that don't know the key ignore it. Combo names
can never contain `/`, so a bare id is unambiguous. Disabled combos are never listed.

### Gemini surface

Clients written for Google's Gemini API (`generateContent`) can use ezllm by pointing
their base URL at it. The model in the path is any routable id: `models/acme/gpt-5` or a
combo name. Each request is converted to Chat Completions and runs through the normal
chat path (routing, rules, compression, failover, ledger; the ledger's `surface` is
`chat`), and the answer is converted back.

- **Key:** `x-goog-api-key: <ezllm key>`, or `Authorization: Bearer`. The `?key=` query
  form is refused (`401`) unless the `gemini_query_key` setting is on, because a URL is
  written to proxy and browser logs. When it is on, the key is removed from the URL
  before anything else reads it.
- **Carried:** `contents` (text, inline images, `functionCall`, `functionResponse`),
  `systemInstruction`, `tools[].functionDeclarations` (OpenAPI types are lower-cased
  into JSON Schema; `parametersJsonSchema` passes as is), `toolConfig` (`AUTO`, `NONE`,
  `ANY`), and `generationConfig` (`temperature`, `topP`, `maxOutputTokens`,
  `stopSequences`, `seed`, penalties, `responseMimeType: application/json`,
  `responseSchema`/`responseJsonSchema`, `thinkingConfig.includeThoughts`). A
  `functionResponse` without an `id` answers the oldest open call of the same name.
- **Refused (`400`, "not supported through ezllm"):** Google's own tools (`googleSearch`,
  `codeExecution`, `urlContext`), inline data that is not an image, `fileData` that is not
  an `https` image, `candidateCount` above 1. `safetySettings` and `topK` are ignored.
- **Streaming:** `:streamGenerateContent?alt=sse` answers `text/event-stream` with one
  `data:` line per chunk; without `alt=sse` it answers one JSON array, written as it
  grows. Text is sent as it arrives; each function call is sent whole in the last chunk,
  with `finishReason` and `usageMetadata`.
- **Answers:** `candidates[0]` (`finishReason` `STOP`, `MAX_TOKENS`, `SAFETY` or `OTHER`),
  `usageMetadata` (`promptTokenCount`, `candidatesTokenCount`, `totalTokenCount`,
  `cachedContentTokenCount`, `thoughtsTokenCount`), `modelVersion`, `responseId`.
  Errors are `{"error":{"code","message","status"}}` with Google's status names
  (`RESOURCE_EXHAUSTED` for 429).
- **`:countTokens`** answers `{"totalTokens":N}` from the same estimate as
  `/v1/messages/count_tokens` (`X-Ezllm-Token-Count: estimate`).

### Copilot subscription image inputs

The Copilot bridge accepts `image_url` parts in user-message content arrays for
inline base64 PNG/JPEG images. An explicit model ID with CLI-advertised vision
support is required. Remote URLs, local files, other formats, images in other
roles, and `detail` values other than omitted/`auto` are refused. Global bridge
bounds are four images, 4 MiB decoded per image, 8 MiB total and 20 million
pixels per image; stricter model limits also apply before inference. The bridge
uses native in-memory attachments and never falls back to a text-only request.
A broken image returns `400 invalid_request`; one past these bounds returns
`400 chat_content_unsupported` and unverified/non-vision models return
`400 vision_unsupported`, and a combo tries its next provider on both.
Advertised model-limit refusals return `400 invalid_image`. All use the
existing OpenAI error envelope.
See [the Copilot runbook](copilot-bridge-runbook.md) for tested limits and
behavior. Antigravity continues to reject image input.

Antigravity turns `reasoning_effort` into the model of that level
(`gemini-4-hydrogen-high`), or the nearest one below it that the login lists.

AGY tool-adapter conversation caching is on by default wherever the CLI
supports it (`EZLLM_AGY_BRIDGE_CACHE=off` disables it). Clients continue
sending full history, including assistant call IDs and complete tool-result
groups; no native session field is added. Usage is per request, with native
cold input plus cache reads converted to inclusive OpenAI prompt totals. See
[the AGY cache design](design/agy-conversation-cache-design.md).

Copilot completed-conversation reuse is an operator opt-in documented in the
runbook. Clients keep sending full history; no session ID or new request field
is required. Usage remains per request, including cache-write and reasoning
breakdowns. Images and active tool-result continuations use fresh sessions.

### Antigravity caller tools

On by default, with no setting: whenever the installed CLI supports
`--json-schema`, the Antigravity bridge accepts OpenAI
function `tools`, assistant `tool_calls` and matching `tool` messages. It uses
the CLI's structured-output mode rather than native client-tool registration.
Tools execute in the calling harness. Every request starts a fresh process and
replays the supplied transcript, so clients must include prior calls and their
results; an orphaned, duplicate or incomplete result group returns `400
invalid_request` before inference.

`tool_choice` supports `auto`, `none`, `required`, or a named function object;
`parallel_tool_calls=false` limits output to one call. Up to 128 function tools
are accepted, with inline parameter schemas declaring `type: object`; `$ref`
schemas, the old `functions` field, images, and a simultaneous non-text
`response_format` are refused. Argument schemas are passed to the CLI for
structured-output validation; ezllm independently checks the envelope, declared
names, JSON object arguments, tool choice and call limits. The caller remains
responsible for validating and authorizing execution.

A call response uses normal OpenAI `tool_calls`, bridge-generated call IDs,
JSON-encoded function arguments and `finish_reason: tool_calls`. A final answer
uses `finish_reason: stop`. Streaming requests receive a complete validated
content or tool-call delta, the finish event, optional usage and `[DONE]`;
raw envelope text is never streamed. The envelope limit is 1 MiB and the call
limit is 16 per turn. Invalid output or a reported native agent tool step other than the CLI's
structured-output `finish` submission returns `502 invalid_tool_output` before response commitment, allowing existing
retry/failover policy to apply. On a CLI without `--json-schema`, client tools
remain `400 chat_tools_unsupported`.

This is model-mediated tool selection. It does not add ACP, MCP, a sidecar or
retained sessions; model compliance can vary. See the
[Antigravity runbook](agy-bridge-runbook.md#caller-tools).

## Accounts, keys, models and quota

| GET | `/admin/combos` | Lists combos with strategy, hops, compression profile, and advertised `context_size` (default 200000) |
| POST | `/admin/combos` | Creates a combo; optional `context_size` is positive tokens, defaults to 200000 |
| PATCH | `/admin/combos/{id}` | Partial update; omitted compression profile keeps current; explicit `compression_profile_id: null` clears it |
| GET | `/v1/models` | Enabled combo rows include `context_size`; client-advertised only, not gateway enforcement |

**Auto-free combos.** A combo with `auto_free: true` has no hand-written hop list: its hops are every model whose catalog id ends in `:free` or `-free` (OpenRouter, Command Code, Opencode Go, Vercel AI Gateway, ...), rebuilt whenever an account's catalog is replaced (adding or testing a provider, catalog refresh, boot), an account is enabled/disabled, or the combo is saved. Hops you send are replaced; a hop's `enabled`/`hold_until_failure` flags survive. Models whose protocol probe failed on every surface are left out. Catalogs refresh at boot and every `model_refresh.interval` (default `12h`). Whenever a catalog lands (refresh, a new key, a manual sync) the account's free models are probed on every surface still `NULL` — they cost no credits, though probes do count toward a free tier's request limits — and the pools are rebuilt from the new verdicts, so a free model broken everywhere leaves at once. Proven models are never re-probed. `EZLLM_COMBO_AUTOPROBE=off` disables the probing. One built-in exception to the id-marker rule: on a Cloudflare Workers AI account (`api.cloudflare.com`, `…/ai/v1`) the chat-capable (`Text Generation`) models from a built-in free-tier list join the pool even though their ids carry no marker; embedding, image, audio and classifier models never do.

| Field | Type | Meaning |
|---|---|---|
| `auto_free` | bool | Derive hops from free-marked catalog models (default `false`) |
| `auto_free_accounts` | int[] | Limit the id-marker match to these account ids; empty = every enabled account |
| `auto_free_include` | `{account_id, model_id}[]` | Models that join the pool even without a marker (e.g. Ollama Cloud's `beam`); not limited by `auto_free_accounts`, and only while still in that account's catalog |

A fresh database is seeded with an empty, enabled `ezllm-auto-free` combo (`true_round_robin`, `auto_free: true`); it fills when the first provider's catalog arrives. It is seeded once — deleting it sticks. Until it has a hop, requests to it fail with `combo "ezllm-auto-free" has no hops`.

**Combo PATCH semantics:** omitted fields keep their stored value; `compression_profile_id: null` clears the binding. `context_size` is required positive integer when supplied, defaults to 200000 on creation, and is emitted only on combo rows.

**Combo failover cooldown:** transport failures/timeouts and upstream 5xx responses cool only that account endpoint: 5 minutes after a transport failure, `cooldown_5xx` after a 5xx. Model-specific 401/403/404/429 responses remain failover-able but do not mark the endpoint dead. A 401/403 whose body names model access (`access to model denied`, `model access denied`, `does not have access to`, `no access to model`) parks only that model on that endpoint for 5 minutes, and only when another candidate exists. After expiry exactly one half-open probe is admitted; if every candidate is cooling down, no upstream request is sent. When all attempted hops returned an upstream failover response, the last permitted response is returned rather than issuing another call.

Dashboard payload. One call, so the first paint is a single round trip. Admin only: this
is where the detail lives that `/healthz` never shows.

Ledger health counters (process lifetime, all should stay 0): `dropped_rows` — rows shed because
the write queue was full; `lost_rows` — rows a failed flush discarded after its retry;
`unmetered_rows` — rows that were recorded but not counted by the usage meter, so model caps and
token budgets under-count by them. The live feed's `snapshot` event carries the same three as
`dropped`, `lost` and `unmetered`.
```jsonc
{
  "health": { "status":"ok", "version":"2.6.1", "schema_version":41, "accounts":19, "provider_keys":19,
               "models":1551, "combos":12, "ledger_rows":22309, "dropped_rows":0, "lost_rows":0,
               "unmetered_rows":0, "ledger_span":{"oldest":"…","newest":"…"}, "uptime_s":4115,
               "db_path":"/data/ezllm.sqlite", "stream_window_s":86400, "hop_stream_health":[] },
  "usage":  [ {"k":"opencode","calls":64,"tin":1200000,"tout":84000,"cread":300000,"cwrite":21000,
                "reasoning":4000,"saved":0,"errors":1} ],          // group_by=account, last 24h
  "usage_by_surface": [ {"k":"chat","calls":50,"tin":…,"tout":…,"cread":…,"cwrite":…,"reasoning":…,"saved":…,"errors":0} ],
  "accounts": [ AccountSummary … ],
  "recent_calls": [ {"ts":"…","client":"my-app","surface":"chat","account":"opencode",
                      "model":"qwen3.8-flash","status":200,"ttft_ms":180,"total_ms":940,
                      "tin":120,"tout":40,"cread":0} ]            // last 20, newest first
}
```
`AccountSummary`:
```jsonc
{
  "id":1, "name":"OpenCode Go", "namespace":"opencode", "kind":"opencode-go",
  "base_url":"https://opencode.ai/zen/go/v1", "enabled":true,
  "probe_delay_ms":400, "cap_window":"monthly", "cap_tokens":0, "max_context_tokens":0,
  "usage_convention":"auto",   // how the upstream Messages wire counts
                               // input_tokens — auto|anthropic|total
  "keys":[ {"id":9,"label":"primary","hint":"sk…5E5i","enabled":true,
             "last_test_at":"…","last_test_ok":true,"last_test_detail":"200 · 36 models · auth ok · quota=percent"} ],
  "quota": { "kind":"percent", "percent_rolling":0, "percent_weekly":7, "percent_monthly":12,
              "balance":null, "unit":null, "resets_at":"…", "read_at":"…" },   // latest snapshot, null if none;
              // "groups":[{"name","percent","resets_at"}] when the provider limits models in groups
  "models_count":36,
  "protocol_support": {"chat":36,"anthropic":12,"responses":5,"untested":0}
}
```

### `GET /admin/requests`
Token dissection explorer: filter the calls ledger by tokens-in / tokens-out, bound the
window, sort by either axis. `summary` covers the WHOLE matching set — not just the
returned page — so the totals answer "how much lives behind this filter".
```jsonc
{
  "rows": [ RecentCall … ],   // same projection as recent_calls: tin/tout/cread/
                              // reasoning/saved/compression/applied/rules_fired
                              // (rules_fired = caveman prose rules that fired; 0 otherwise),
                              // plus `translated`: true when the served hop's
                              // WIRE differed from the client's surface, so the bodies were
                              // translated (anthropic client -> chat-only hop, or any client
                              // onto a hop curated for /v1/responses). On such a row `tin` is
                              // the vendor's INCLUSIVE total — the upstream's own total is
                              // passed through, cache counted inside — and `cread` is 0. Read
                              // the marker before comparing tin across rows; see
                              // docs/translation-runbook.md "Ledger attribution".
  "summary": { "count":23, "tin":966, "tout":69, "cread":0, "cwrite":0, "reasoning":0,
               "context_pre":0, "context_saved":0, "compression_saved":409,
               "max_tin":42, "max_tout":3,
               // compression accounting (whole matching set):
               // applied_* = rows where a rewrite ACTUALLY shipped shorter
               //   (applied_saved is the real token total — the plain
               //   compression_saved also counts tokens_saved sitting
               //   on declined rows);
               // declined_* = rows a stage recorded a rewrite for but
               //   rejected (ratio floor / fail-open); held_notional sums
               //   what those rejected rewrites would have saved.
               "applied_calls":5, "applied_saved":400,
               "declined_calls":2, "held_notional":370 },
  "filter": { "from":"…","to":"…","limit":50,"sort":"ts_desc" }
}
```
Params: `min_tin` `max_tin` `min_tout` `max_tout` (non-negative integers);
`from`/`to` (RFC3339, `[from,to)` like `/admin/usage`, default last 24h with the same
+1min grace); `limit` (1-500, default 50); `sort` = `ts_desc` (default) | `tin_desc` |
`tout_desc`; `account`, `model`, `alias`, `client`, `session` (exact match on the ledger's account name,
model, combo name, client (API key) name, and `X-Ezllm-Session` grouping key — never a prefix or pattern). Anything invalid → `400`.
`id` finds one request: ezllm's call id (`c_…`, every attempt of the request) or a provider's
request id, including those of failed attempts; exact, never a part of one. Without
`from`/`to`, `id` looks back 400 days instead of 24 hours. `filter.id` echoes it.
`hide_empty` = `1`/`true` drops zero-token steps: successful (2xx) rows that recorded no
input, output, cached-read or cached-write tokens. On subscription bridges these are code-mode
tool steps or steps whose usage arrived on a later row of the same turn. `summary.empty_steps`
counts them in the matching set, and `filter.hide_empty` echoes the setting.

### `GET /admin/usage?group_by=&from=&to=`
Dashboard aggregates (`store.UsageReport`), computed server-side over the FULL filtered
set — the client never sums rows. `group_by` ∈ `account` (default) | `key` | `alias` |
`client` | `model` | `surface` | `day`; `from`/`to` are RFC3339 on `[from,to)` and default
to the last 24h (+1min grace, same as `/admin/requests`). Each row carries
`p50_ttft_ms`.

**`group_by=day` uses the effective usage timezone.** Ledger rows are stamped
UTC. Report precedence is `?tz=` → `EZLLM_USAGE_TZ` → saved `usage_timezone` →
explicit YAML `usage_timezone` → UTC. Set the instance default in Settings →
General, or enforce it through the environment. `?tz=` affects only this report;
it does not change rule eligibility or budget accounting.

Model rules with `win_tz: instance` use the instance timezone captured when the
inference request was admitted. Explicit rule timezones remain independent, so a
report can disagree with an explicitly zoned rule unless its timezone is aligned.
An unresolvable report zone returns 400; an invalid effective instance zone fails
startup rather than silently falling back.
The zone used is echoed back as `tz` in the response, because a day-grouped number is
meaningless without it. `tz` applies only to `group_by=day` and is rejected for any other
grouping rather than ignored. DST zones are handled per row, so a day boundary that moves
during the year is still correct.

**`p50_ttft_ms` convention:** the UPPER of the two middle values for an even-sized group
(`order by ttft_ms`, position `n/2 + 1`). This is the historical behaviour, kept unchanged —
it is directional dashboard guidance, not a statistical claim. The response's `totals` row
carries its OWN `p50_ttft_ms` — a single median over the whole window (medians do not add,
so it is never a sum of the group medians) — plus `applied_saved`, `context_pre` and
`context_saved` summed like every other metric (`applied_saved` is the token total the
dashboard's savings cards read; a totals row that omitted it showed 0 over non-zero groups).

**Shared for 10 s.** A usage report is computed once and shared by every caller asking for the
same grouping, zone and window for up to 10 seconds (an open-ended default window is rounded so
simultaneous polls share it; explicit `from`/`to` keep their precision). The `Age` response
header gives the report's age in seconds, so a dashboard number can be up to 10 s old.

### `POST /admin/accounts` → `201`
```jsonc
// request
{ "name":"Acme AI", "namespace":"acme", "kind":"openai-compatible",
  "base_url":"https://api.example.com/v1", "probe_delay_ms":400,
  "requires_session_header":false, "custom_headers":null, "notes":"" }
```
`kind` ∈ `opencode-go|openai-compatible|anthropic-compatible|gemini-openai`. `namespace`:
`^[a-z0-9][a-z0-9._-]{0,62}$` and must not contain `/`. Unique → `409`.
`usage_convention` (optional; default `auto`) is the operator-declared input
accounting of the upstream **Messages** wire: `auto` = unstated (never inferred from `kind` or
`base_url`; read as exclusive, in the ledger and on cross-wire conversions alike), `anthropic` =
`input_tokens` EXCLUDES cache tokens, `total` = `input_tokens` INCLUDES cache tokens. See
`docs/design/usage-convention-design.md`.
`management_key` (optional) is a second credential for providers whose balance
endpoint needs a management key (TokenRouter), a platform session token (OpenAI: the `sess-…`
bearer from platform.openai.com), a web-session cookie (Anthropic Console: a pasted Cookie header
with `sessionKey` + `lastActiveOrg`) or a web-session cookie (Command Code: the
`__Secure-commandcode_prod_.session_token` value, bare or as a full cookie string). Stored encrypted at rest; the API never
returns it, only `management_key_set: true|false` on `AccountSummary`, plus
`management_key_expires_at` (RFC3339, omitted when unknown) for a Command Code cookie pasted as a
full Cookie header containing `session_data` — the expiry at paste time; a bare token has none. An empty value on
`PATCH` keeps the stored one.
For `anthropic-compatible`, `base_url` is the host only (e.g. `https://api.anthropic.com`) —
the `/v1` version segment is appended automatically (`/v1/messages`, `/v1/models`).
`gemini-openai` is Google's OpenAI-compatible endpoint (`…/v1beta/openai`): it answers a bad
key with `400`, not `401`/`403`, and that is accepted as an auth rejection **only for this kind**
(see `AuthRejectStatuser`).
Returns the `AccountSummary`.

### `GET /admin/accounts` → `200` → `[AccountSummary, …]`

### `GET|PATCH|DELETE /admin/accounts/{id}`
`PATCH` accepts any subset of the create fields (namespace change allowed — it re-points routing).
Absent fields keep their current values — including `usage_convention`, `custom_headers`,
`cap_tokens` and `max_context_tokens`; `{}` clears the headers and `0` a number. The merged
account is checked like a new one: an invalid value is `422` naming the field and leaves the
stored value untouched.
`DELETE` → **`409`** when combos reference it, body lists the combos:
```jsonc
{"error":{"type":"conflict","message":"account referenced by 2 combos",
  "combos":[{"id":3,"name":"main"},{"id":7,"name":"fallback"}]}}
```
Add `?force=true` to delete anyway (cascades: keys, models, quota rows).

### `POST /admin/accounts/{id}/keys` → `201` | `422`
```jsonc
// request
{ "label":"primary", "api_key":"sk-…", "skip_inference":false }
// or, for a running subscription bridge (see GET /admin/bridges): the server supplies the key
{ "label":"primary", "bridge":"claude-sub" }
```
Bridge ids are `claude-sub`, `chatgpt-sub`, `antigravity-sub` and `copilot-sub` (each the key of
its provider preset) — the
last one belongs to the `copilot-bridge` kind (the Copilot CLI), whose base URL
is `http://127.0.0.1:8793/v1` and whose credential is the CLI's own login, so
there is no key to paste at all.
`bridge` is refused with `api_key` (`400`), for an unknown id (`400`), for an
account that does not point at that bridge's kind and base URL (`400`), and while the bridge is
not running (`409`, naming the variable that turns it on). A key test against a bridge base URL
that is not running fails with a `hint` naming the same fix.
Runs the **7-step test** (design: `2026-10-06_070000-ezllm-m3-keytest-design.md`).
`201` response:
```jsonc
{ "key": {"id":9,"label":"primary","hint":"sk…5E5i","enabled":true,"last_test_ok":true,
           "last_test_at":"…","last_test_detail":"…"},
  "test": { "ok":true, "steps":[ {"step":"format","ok":true,"ms":0},
                                  {"step":"catalog","ok":true,"ms":640,"detail":"36 models"},
                                  {"step":"auth","ok":true,"ms":760,"detail":"usage oracle 200"},
                                  {"step":"quota","ok":true,"ms":780,"detail":"percent weekly=7"},
                                  {"step":"inference","ok":true,"ms":1690,"detail":"deepseek-v4.1-flash"},
                                  {"step":"protocol","ok":true,"ms":4200,"detail":"chat 6/6 anthropic 4/6 responses 2/6"} ],
             "catalog":[ {"id":"qwen3.8-flash","owned_by":"opencode"} , … ],
             "quota": { "kind":"percent", … } } }
```
`422` failure (nothing persisted — not even a disabled row):
```jsonc
{"error":{"type":"key_test_failed","message":"provider rejected this key","code":422,
  "step":"auth","upstream_status":401,
  "upstream_error":{"type":"AuthError","message":"Invalid API key."},
  "hint":"opencode-go's GET /v1/models succeeds for ANY key, so a working catalog does not prove the key is valid. This key failed the usage-oracle check."}}
```
Steps: `format` → `catalog` → `auth`(oracle; **gate**) → `quota`(non-fatal) →
`inference`(unless `skip_inference`) → `protocol` (≤ `probe_max_models`, default 6, async-flagged
in response when deferred) → persist.

**Streamed steps (`Accept: application/x-ndjson`)** — both this endpoint and the retest endpoint
accept a request with `Accept: application/x-ndjson` and answer `200` with
`Content-Type: application/x-ndjson` instead: one flushed line per event, terminal line closes the
stream. Same request body; same payloads as below — only delivery changes.
```jsonc
{"type":"step","step":{"step":"catalog","ok":true,"ms":640,"detail":"36 models"}}
{"type":"step","step":{"step":"auth","ok":true,"ms":760,"detail":"usage oracle 200"}}
{"type":"step","step":{"step":"inference","ok":false,"ms":1690,"detail":"generation probe failed"}}
{"type":"error","status":422,"error":{ …exactly the 422 body below… }}   // failure terminal line
{"type":"result","key":{…},"test":{…}}                                    // success terminal line (retest: same shape, HTTP 200 semantics)
```
Because headers precede the body, the stream's HTTP status is always `200`; the failure line
carries the status the one-shot path would have used in its `status` field (and the `error.code`
inside — identical bytes, single source: `keyTestError`). Clients that do not send the header get
the historical one-shot JSON unchanged. Clients must not assume a status line for streamed
failures — branch on the terminal line's `type`.
**`format` does not inspect the key** — providers change key formats and the upstream probe
is the real validator; the step still fails here for an unregistered `kind`. The `format` step
name is kept stable — the UI maps it to a chip and the 422 body names it.
A **public `/models`** (Command Code returns 200 with no auth) proves nothing: the catalog step
records models, the auth gate still decides, and when a kind has no usage oracle registration
falls back to the real inference probe.
`429`/`5xx`/timeout/transport failure → retried with exponential backoff, using the global
`retry.retries` setting (default `3` retries after the initial attempt) per combo hop.
Retries set to 3 after the initial call per hop. When all four total attempts fail retryably, combo failover advances and grants the next hop its own budget. For `n` hops, worst-case network attempts are `4n`; use `retry.retries: 0` to disable extra tries. **`400`/`401`/`403`/`404`/`422` → no retry.** Streaming responses are never replayed after bytes reach the client.

### `GET /admin/bridges` → `200`
The subscription bridges this build knows, whether each is running in this process, and how to
turn one on. The dashboard's Add provider dialog reads it for the bridge presets. `status` is
the bridge's own boot report (its loopback `/status`), present only while it runs. The shared
secret is never in the response — a key add names `bridge` instead. `setup` (turn-it-on page) and
`runbook` (reference) are repo paths; `docs` is the base URL that opens them at the version of this
build.

`update` is the host bridge updater's latest report on the bridge's CLI, re-read once a
minute from `update-status.json` in the bridge root ([bridge update runbook](bridge-update-runbook.md)).
It is present only for a running bridge on the updater layout (its binary under `<root>/current/`)
once the updater has run:

| Field | Meaning |
|---|---|
| `checked_at` | RFC 3339 time of the updater run |
| `result` | `updated`, `blocked` (a release failed the gate), `rolled_back` (failed after promotion), `up_to_date`, `waiting` (soaking, held, or outside the window), `error` |
| `current` | the release the bridge runs now |
| `previous` | the release it ran before an `updated` or `rolled_back` |
| `candidate` | the release the report is about |
| `detail` | the updater's reason (gate problems, proof summary, what it waits for) |

`runtime` is the running bridge's live admission picture, read from the bridge on
every call (not at boot): `in_flight`, `queued`, `max_concurrent`, `max_queue`, `served` and
`rejected_queue_full` (requests refused with 429 `queue_full` since start). The Copilot bridge
adds its outcome, stage-timing and pool counters. Absent while the bridge is off.

`cli_release` in `status` is `qualified` for the version the
build was measured on or one the updater recorded in `qualified.json`, else `unqualified (…)`.
```jsonc
[{"id":"claude-sub","label":"Claude Pro/Max","kind":"anthropic-compatible",
  "base_url":"http://127.0.0.1:8790/v1","usage_convention":"anthropic","enabled":true,
  "env":"EZLLM_CLAUDE_BRIDGE","setup":"docs/bridges/claude.md","runbook":"docs/claude-bridge-runbook.md",
  "docs":"https://github.com/c4lyp5o/ezllm/blob/v2.6.1/",
  "status":{"cli_version":"2.1.306 (Claude Code)","login":"logged-in","status":"ok","subscription":"Subscription: max"}},
 {"id":"chatgpt-sub","label":"ChatGPT Plus/Pro","kind":"openai-compatible",
  "base_url":"http://127.0.0.1:8791/v1","usage_convention":"auto","enabled":false,
  "env":"EZLLM_CODEX_BRIDGE","setup":"docs/bridges/codex.md","runbook":"docs/codex-bridge-runbook.md",
  "docs":"https://github.com/c4lyp5o/ezllm/blob/v2.6.1/"},
 {"id":"antigravity-sub","label":"Google Antigravity","kind":"openai-compatible",
  "base_url":"http://127.0.0.1:8792/v1","usage_convention":"auto","enabled":false,
  "env":"EZLLM_AGY_BRIDGE","setup":"docs/bridges/antigravity.md","runbook":"docs/agy-bridge-runbook.md",
  "docs":"https://github.com/c4lyp5o/ezllm/blob/v2.6.1/"}]
```
Refusal while a bridge is off (`POST …/keys` with `"bridge":"chatgpt-sub"`):
```jsonc
{"error":{"code":409,"message":"ChatGPT Plus/Pro is not running: set EZLLM_CODEX_BRIDGE=on, mount the CLI and login, and restart (docs/bridges/codex.md)","type":"invalid_request_error"}}
```

### `POST /admin/accounts/{id}/keys/{keyId}/retest` → `200` | `404` | `422`
Same flow against an already-stored key. On failure the row is **kept** but marked
`last_test_ok=0` (it was valid before; the world may have changed) — unlike first-add.
A key belonging to another account returns `404` before any upstream probe.

### `GET /admin/accounts/{id}/keys` → `200` → keys array (hints only, never plaintext)

### `PATCH /admin/accounts/{id}/keys/{keyId}` → `200` | `404`
Set `enabled` to enable or disable a key. A key belonging to another account
returns `404` without changing it.

### `DELETE /admin/accounts/{id}/keys/{keyId}` → `204`

### `POST /admin/accounts/{id}/sync` → `200`
Full catalog + protocol probe (all models, or `{"models":[…],"surfaces":["chat"]}` to scope). Each surface must be `chat`, `anthropic` or `responses`; another name answers `400`.
```jsonc
{ "synced":36, "protocol_tested":36,
  "protocol_support":{"chat":36,"anthropic":12,"responses":5,"untested":0},
  "ms":12400 }
```
**Test-all fields** (2026-10-12): `{"probe_all":true}` sweeps the WHOLE catalog on the
requested surfaces instead of sampling `max_models` of it, and defaults
`only_untested:true` — models that already carry a verdict on every requested surface
(probed or curated) are skipped, so a second click never re-sends. Send
`{"probe_all":true,"only_untested":false}` for a forced re-test. The response gains
`probing` (models actually queued), `surfaces`, `budget_s`, and `probe_all`. One sweep
per account: a second `POST` while one runs → `409` with the stop instruction.
- `GET /admin/accounts/{id}/sync` → `{"running":false}` or
  `{running, started_at, surfaces, probing, elapsed_s}`. Progress itself is the model
  list: probes write verdicts per model as they run.
- `DELETE /admin/accounts/{id}/sync` → `204` stops the running sweep (`404` when none).
  Already-written verdicts stay.

### `GET /admin/accounts/{id}/models` → `200`
```jsonc
[ {"id":"qwen3.8-flash","display":"…","owned_by":"opencode",
   "chat":1,"anthropic":1,"responses":0,"tested_at":"…","pin":"",
   "source":"probe","note":""} ]
```
`null` = untested (the UI must render three states: ✓ / ✗ / ?). `pin` is `""` (auto) or the
pinned surface; enforced by the router (see Surface pins above). `source` = who
last wrote the verdicts (`probe` / `curated` / absent when neither has); `note` is the
operator's reason for a curation.

### `PUT /admin/accounts/{id}/model-pin` → `200`
Set or clear a model's surface pin. The model id travels **in the body** (ids can contain `/`,
so it can never be a path segment). `pin` distinguishes three states — **absent** field → `400`
(this endpoint always states intent), `""` → clear (back to auto), or one of `chat|anthropic|responses` (`openai` is accepted as another name for `chat`).
```jsonc
// request                                   // 200 response
{ "model":"qwen3.8-flash",                   { "model":"qwen3.8-flash",
  "pin":"chat",                              "pin":"chat",
  "force":false }                              "force":false }
```
Unknown model → `404`. Pinning a surface the probe never confirmed (`null`/`0`) → `409
unconfirmed_surface` unless `force:true`. A pin set with `force` on an unconfirmed surface is
honored exactly like any other — the refusal then protects you from the mistake downstream.
Catalog resyncs **preserve** pins (models that vanish upstream lose their pin with their row).

## Prices, cost and request detail

### `GET /admin/prices` → `200` → `[Price, …]`
```jsonc
{ "account_id":6, "model_id":"qwen3.8-flash", "effective_from":"2026-01-01",
  "currency":"USD", "price_in":0.2, "price_out":1.6,
  "price_cache_read":0.04, "price_cache_write":0.25, "note":"source + date",
  "source":"litellm", "fetched_at":"2026-10-18T03:00:00Z" }
```
Only USD rates are accepted (currency is normalized; an omitted currency defaults to USD).
Existing non-USD rates are counted as unpriced in cost reports, without falling back to an
older USD rate or converting the amount.

Rates are **USD per 1M tokens**, versioned per `(account, model, effective_from)`. Same
version re-set = overwrite; new date = new version. Cost joins each call to the newest
rate effective **on or before the call's date**, so a reprice never rewrites history.

### `GET /v1/prices?model=&account_id=&at=` → `200`
Read-only price lookup for inference tokens. No filters returns the current rate for
every priced `(account, model)`; `at` accepts `YYYY-MM-DD` or RFC3339 and returns the
newest rate effective on that date. Response:
```jsonc
{ "as_of":"2026-10-18T00:00:00Z", "count":2,
  "prices":[ { "account_id":6,"model_id":"qwen3.8-flash","effective_from":"2026-10-01",
               "currency":"USD","price_in":0.2,"price_out":1.6,
               "price_cache_read":0.04,"price_cache_write":0.25,
               "source":"litellm","fetched_at":"2026-10-18T03:00:00Z" } ] }
```

### `POST /admin/prices/import` → `200`
Bulk upsert of a price snapshot (max 1 MiB). Body:
```jsonc
{ "source":"litellm",
  "prices":[ { "account_id":6,"model_id":"qwen3.8-flash","effective_from":"2026-10-01",
               "price_in":0.2,"price_out":1.6,"price_cache_read":0.04,"price_cache_write":0.25 } ] }
```
Each row needs `account_id`, `model_id`, `effective_from` **and all four rates**
(`price_in`, `price_out`, `price_cache_read`, `price_cache_write`) — a missing rate
is a 400, never an implicit zero. `source` defaults to the top-level source,
`fetched_at` is stamped now when absent. Existing
`(account, model, effective_from)` is upserted, so imports are idempotent.

### `POST /admin/prices/refresh?source=litellm&effective_from=YYYY-MM-DD` → `200`
Fetches LiteLLM's public `model_prices_and_context_window.json`, matches entries by
**exact model-id suffix** (`gpt-5-nano` ↔ `openai/gpt-5-nano`), and upserts the given
`effective_from` (default: today) for every enabled account whose catalog has a match.
Rows are stamped `source="litellm"` and a note that this is a list-price snapshot, not
a bill. `matched` is the number written; unmatched models still need manual rates. A model
with any rate from another source (set by hand or imported) is skipped and counted in
`kept`, so the snapshot never replaces an operator's price.
Recommended cadence: **daily** (03:00 local); provider list prices change on the order
of weeks, and the endpoint is idempotent for the day. For a **historical backfill**,
pass an earlier `effective_from` (for example 30 days ago) — the cost report then
applies today's list price to those calls as an estimate, still marked `source=litellm`.

ezllm also runs this refresh **in-process**: ~45s after boot when enabled, then
daily at 03:00 in the effective instance usage timezone. Settings → Gateway
controls scheduled refresh live; `EZLLM_PRICE_REFRESH=off` enforces a deployment
override and locks that control. The admin endpoint still works for manual runs.

### `PUT /admin/accounts/{id}/prices` → `200` (echoes the stored row)
Model id in the body (ids can contain `/`). **All four rates are required** — a missing
one is refused rather than treated as zero, because "free" must be a stated decision.
Negative rates → `400`; model not in the account's catalog → `404` (mirrors the pin
endpoint). `effective_from` accepts a date or full timestamp (normalized to `YYYY-MM-DD`).

### `DELETE /admin/accounts/{id}/prices` → `204` | `404`
Body `{"model","effective_from"}` deletes that exact version. Unknown version → `404`.

### `GET /admin/cost?from=&to=` → `200` (default: last 7 days)
Derived spend per `(day, account, model)` — computed at query time, never stored per row:
```jsonc
{ "rows": [ { "day":"2026-10-09", "account":"alibaba-token-plan", "model":"qwen3.8-flash",
              "calls":81, "unpriced_calls":3, "tokens_in":242413, "tokens_out":40880,
              "tokens_cached_read":10353920, "tokens_cached_write":0, "usd":4.31 } ],
  "totals": { "usd":4.31, "calls":1106, "unpriced_calls":3,
              "pricing_complete":false, "note":"usd counts priced calls only" } }
```
**Unpriced calls are excluded from `usd`, never zeroed into it** — `unpriced_calls` > 0
means the total is a floor, not the full bill. The bill formula (see `NormalizeUsage`:
`tokens_in` already excludes cached, so the four columns partition input cleanly):
`usd = (in·price_in + out·price_out + cached_read·price_cache_read + cached_write·price_cache_write)/1e6`.

### Request fields: context and size
`/admin/requests` and the SSE feed emit, per call:
`saved_notional` (what a floor-rejected rewrite *would* have saved — `saved` is only real
shipped savings), `prefix_sha` (stable-core hash: system+tools+history minus the newest
turn; identical for re-sends of the same context, changes on ANY core edit — the cache-
break signal), `session_id` (from the optional `X-Ezllm-Session` client header; a pure
grouping key, never routing), `msg_count`, `tool_count`, `req_bytes` (exact body bytes
posted upstream, after compression). `ttft_ms` is the time to the first token, measured
from dispatch.

### Request field: caller address
`ip` — the caller address captured at request time: when the socket peer is a
trusted proxy (`TRUSTED_PROXIES`, default `private`), the rightmost
`X-Forwarded-For` hop that is not a trusted proxy; otherwise the socket peer;
empty when nothing was available. `X-Real-IP` is not read. Attribution for
traffic mapping, not authentication: it must never gate anything. The dashboard shows it under
the request's timestamp.

### Request field: bridge wait
`slot_wait_ms` — how long a subscription bridge held the request waiting for a
free CLI slot, in milliseconds. It is part of `total_ms`, so `total_ms -
slot_wait_ms` is the CLI's own time. `null` for every other provider and for
rows recorded before the field existed. The bridge reports it in an
internal response header that the proxy trusts only from a loopback upstream
and never passes to the client. The dashboard tail shows a non-zero value as
"queued" under the total; the requests explorer shows it in the row detail.
The live SSE feed carries it as `slot_wait_ms` when set.

### Request fields: provider request ids
`upstream_request_id` — the provider's id for the response the client got, the
one to quote to its support. It is read from `request-id`, else `x-request-id`;
if neither is there, `cf-ray`, written as `cf-ray:<value>`.
`failed_request_ids` — the ids of the responses that did not serve (same-hop
retries and failed-over hops), as `namespace/model status id` joined by `; `.
Both are `""` when the provider sent no id, for attempts that got no response,
for subscription bridges, and for rows recorded before the fields existed. An id
is cut at 128 bytes and the list at 1024. The live SSE feed carries both when set, and the ledger in `GET /admin/export` includes both.
`bridge` — `true` when the row's provider is a subscription bridge (its base URL
is on this host), so the dashboard can say why the id is empty. `false` for
other providers and for rows whose provider was deleted. Not on the live SSE
feed, where a bridge row is the one with `slot_wait_ms`.
`call_id` — ezllm's own id for the request (schema v41), the value of the
`X-Ezllm-Call` response header. Failed attempts of one request share it with the
row that answered. `app` — what the calling app sent in `X-Ezllm-App`. Both are
`""` for rows recorded before the fields existed. The live SSE feed and
`GET /admin/export` carry both when set.

### `GET /admin/turns` → `200`
Requests per agent-loop turn, per account and model, over `from`/`to` (RFC 3339, `[from, to)`,
default the last 7 days, same span cap as `/admin/usage`). Admin role.

A turn is one message from a person plus every request the model made before it answered: its
tool calls and their results. The gateway stamps each ledger row with `calls.turn_id`, a hash of
the conversation prefix through the newest human message, taken from the client's body before
compression and scoped by API surface and `X-Ezllm-Session` when supplied. A new human message
in a stateful Responses request also includes `previous_response_id` in its key. `cache_control`
markers are left out, since Anthropic clients move them to the newest message on every request.
Chat `tool` messages, Anthropic `user` messages
carrying any `tool_result` block (even with text blocks beside it, as Claude Code sends) and
Responses `function_call_output` items are not human, so they stay in the same turn. A stateful
Responses step (`previous_response_id` with tool outputs only) joins the turn of the response it
names; the gateway remembers the last 4096 native response ids per process, so a continuation of
a translated hop, or one after a restart, gets no turn id. Bodies with no conversation get no turn
id; rows written before v37 have none and are not counted. Failed requests (status 400 and up)
are not counted: a refusal or the client's retry after one is not the model working. A client
that compacts its history in the middle of a loop starts a new turn there. Turns group by
`(client, turn_id)`; a turn that failed over counts once under each model it used.

The response is `from`, `to`, `long_turn` (the request count from which a turn counts as long,
20) and `rows`, sorted by turns:

| Field | Meaning |
|---|---|
| `account`, `model` | the hop that served the requests |
| `turns`, `requests` | turns seen and the requests in them |
| `median`, `p75`, `p90`, `max` | requests per turn |
| `single_share` | share of turns answered in one request (no tool calls) |
| `long_share` | share of turns with `long_turn` requests or more |

A model that hands control back early (the 2026-11 terra finding) shows a low median and a small
`long_share` next to a model doing the same work. The Stats page shows this table.

### `GET /admin/accounts/{id}/quota` → `200`
Live `ReadQuota` → classified shape + `raw`. Provider-by-provider oracles and
the classification rules: [quota-oracles-design.md](design/quota-oracles-design.md). `{"kind":"none"}` when the provider has no endpoint
(`400`/`404`/`405` on the generic `{base}/usage` → NOT an error; OpenAI answers `400` there even
for a valid key). A TokenRouter, OpenAI, Anthropic (`api.anthropic.com`) or Command Code account without a `management_key` is `none` without a call.
OpenAI reads `GET api.openai.com/v1/dashboard/billing/credit_grants` with the session token (the
`sk-` key draws a `401` there) and reports `money`: `balance` = `total_available` (negative once the
grants are overspent), `cost_total` = `total_used`.
Anthropic reads `GET platform.claude.com/api/organizations/{org}/prepaid/credits` with the
sessionKey cookie (org id from `lastActiveOrg`, validated as a bare UUID) and reports `money`:
`balance` = prepaid credits in dollars (minor units / 10^exponent), `cost_total` = granted − balance.
Command Code reads `GET api.commandcode.ai/internal/billing/credits` with the cookie (never the
inference key) and reports `percent` shape: 5h window, weekly window, monthly grant spent. An
expired cookie answers `401`/`403` → `502`, so the last good snapshot is kept.
The Antigravity bridge reports `percent` shape with one weekly limit per group of models: the
account's `percent_weekly` is the fullest group, and `quota.groups` on the account lists each one.
`401`/`429`/`5xx` stay errors (`502`, retryable), so a transient fault never records `none`.

## Combos, API keys and export

### `GET|POST /admin/combos` · `GET|PATCH|DELETE /admin/combos/{id}`
```jsonc
{ "name":"main","strategy":"failover","sticky_idle_s":1800,"enabled":true,
  "compression_profile_id":null,
  "hops":[{"account_id":1,"model_id":"gpt-6-luna","weight":1,"enabled":true,
           "hold_until_failure":false}, …] }

A hop's `weight` is accepted for compatibility and ignored: no strategy ever
used it, so it is always stored and reported as `1` (removed 2026-10-19).

Each hop carries `hold_until_failure` (block_round_robin only, default false):
when true the hop does not rotate when its block runs out — it HOLDS the block
while it keeps succeeding and releases it on a hop-attributable failure (429,
5xx, transport error, or a translated stream that failed/truncated late). A 4xx
is the request's fault and keeps the hold. The hop's block tag renders pinned at
`▮ 1/N` while it holds.
```
`strategy` ∈ `failover|true_round_robin|sticky_last_good|least_used|block_round_robin`.
`sticky_idle_s` (sticky_last_good only) is how long a quiet combo keeps its last good hop;
`0` keeps it until that hop fails. A `PATCH` without the field keeps the stored value.
`POST` upserts by name (idempotent). `PATCH /admin/combos/{id}` updates that combo by id, so a
new `name` renames it; a name another combo has answers `409`. `hops` replace the whole ordered
list (positions = array order).
`PATCH` is a partial update — only the fields you send change, `enabled` included, so the one-field
toggle is `PATCH /admin/combos/{id}` `{"enabled":false}` (the `?enabled=true|false` query form is
also accepted; any other value answers `400`). A disabled combo refuses inference with `combo "x" is disabled` and drops out of
`/v1/models`.

`POST /admin/combos/{id}/test` probes every hop with one tiny real request. A body `{"surface":"chat|anthropic","hop":N}`
narrows it to the hop at position `N` (0-based; out of range → `400`). Each result carries its `index`.

### `POST /admin/combos/{id}/hops` → `200`
Replaces the hop list atomically (same body shape, `hops` only).

**Hop auto-probe.** Every successful combo write (`POST /admin/combos`, `PATCH`,
`POST|PUT …/hops`) starts a background protocol probe of that combo's **enabled hop
models only** — never the account catalog — on just the surfaces still `NULL`.
Curated rows, proven surfaces, disabled hops and disabled combos/accounts cost nothing.
It holds the account's sweep slot (visible on `GET /admin/accounts/{id}/sync`) and is
skipped if a sweep is already running. Probes are not ledgered. The
response shape is unchanged. `EZLLM_COMBO_AUTOPROBE=off` disables it.

### `GET|POST /admin/tokens` · `PATCH|DELETE /admin/tokens/{id}`
```jsonc
// POST  → 201 (token plaintext returned EXACTLY ONCE, never again)
{ "name":"my-app","roles":["infer"],"token":"ezllm_…" }   // token optional; generated if absent
// GET   → [{"id":4,"name":"my-app","hint":"ezllm…a91f","roles":["infer"],"enabled":true,"cap_window":"monthly","cap_tokens":0,"cap_usd":0,"allowed_models":"","expires_at":"","last_used_at":"…"}]
//         an enabled key with a cap also carries "cap_used" (tokens) and/or "spent_usd" for its current bucket
// PATCH → {"enabled":false} | {"roles":["infer","admin"]} | {"cap_tokens":100000,"cap_window":"daily"} | {"cap_usd":25} | {"allowed_models":"deepseek/*,openai/gpt-5*"} | {"expires_at":"2026-11-01"} | {"compression_profile_id":3} (null clears; an unknown id is 400)
```
`roles` is a non-empty subset of `infer|metrics|admin`, each a separate permission:
`infer` calls models on `/v1/*`, `metrics` reads `GET /metrics`, `admin` reaches `/admin/*`. No role
implies another: an admin key that should also call models or scrape needs `infer` or `metrics` too. Roles come back deduplicated in that order; an unknown
role or an empty list is `400`.
`cap_tokens` is a real per-key token budget (`0` = unlimited); `cap_window` is
`5h|daily|weekly|monthly`. Usage is `tokens_in + tokens_out` in the current
calendar bucket, metered in the ledger transaction. A spent key returns `429`
with `limit`, `used`, `window` and `reason: "token_cap_reached"` before any upstream call. A cap set after the
key already spent tokens backfills that bucket from the ledger once.
`cap_usd` caps the key's priced spend in the same
`cap_window`; `0` = none, and a negative or non-numeric value is `400`. Spend is
derived from the ledger and `model_prices` the way `GET /admin/cost` derives
it, so calls with no USD price (subscription bridges, unpriced models) count as
$0. A key at its cap gets `429 rate_limited` with `limit_usd`, `spent_usd`,
`window` and `reason: "spend_cap_reached"` before any upstream call, and the `client_budget_reached`
notification fires once per window. Spend is re-read at most every 15 seconds
per key, so a busy key can overshoot by what it spends in that time plus
requests already in flight. A `PATCH` applies a new cap on the next request.
`allowed_models` is a comma-separated list of exact ids or globs (`deepseek/*`);
empty = every model. It is checked against the requested id before a combo is
expanded, and a disallowed model answers `403 model_not_allowed`.
`expires_at` is RFC3339 or `YYYY-MM-DD`; empty = never. An expired key answers
`401 token expired`.
A request that declares `max_tokens`/`max_completion_tokens`/`max_output_tokens`
reserves that many tokens before dispatch; the reservation is released when the
handler returns, so concurrent requests cannot all pass the same remaining
budget. Reservations expire after 15 minutes if a process dies. If the ledger
queue is full, cleanup of a dropped call’s reservation is best-effort and
bounded; when its cleanup queue is also full, the reservation remains counted
until its normal expiry.

### `GET /admin/export` → `200`
Versioned non-secret configuration export, with `format_version:1`,
`kind:"configuration_export"`, and `database_backup_required:true`.
Includes accounts (credential hints only), combos, token policies (no tokens),
compression profiles, per-model rules, versioned prices, individual model
capability/pin records with account IDs, service bindings, latest quotas, and
saved non-secret instance settings.
`?include_ledger=true` adds a streamed ledger projection, without a row cap.

The response ends with `completion:{complete,ledger_requested,ledger_rows}`.
Accept an export only if HTTP succeeds, JSON parses, and `completion.complete`
is true. Missing completion metadata means an incomplete download. Initial
cursor/first-row failures return an error before attachment headers; later
source failures set `completion.complete:false` and an `error` message, even
though HTTP 200 was already committed. Client-write failures leave no success
marker. `ledger_rows` counts only rows successfully emitted by this export.

This is an inspection/manual-configuration aid, not a database restore image
or an atomic point-in-time backup. It excludes credentials, authentication
state, accounting/reconciliation internals, and some ledger columns. Full
recovery uses the SQLite database plus its active master key and deployment
configuration; see [recovery-runbook.md](recovery-runbook.md).

### `POST /admin/import` → `200`
Reads a configuration export (the body is the file from `GET /admin/export`) and applies
its accounts, compression profiles, combos, model rules and saved settings.
`?dry_run=true` answers the plan and writes nothing. Answers
`{dry_run, summary:{create,update,unchanged,skip}, items:[{section, name, action, changes?, note?}]}`,
where `section` is `settings`, `accounts`, `compression_profiles`, `combos` or
`model_rules` and `action` is `create`, `update`, `unchanged` or `skip`.

Accounts match by namespace. An existing one is updated and keeps its keys; a new one
is created with `enabled:false`, and an existing account with no enabled key is never
turned on. Combos and profiles match by name, rules by account and model; account ids in
the file are mapped through their namespaces. A hop on an account in neither instance
is dropped and named in the combo's `note`. A setting this version does not know, or
that the host sets, is skipped. Tokens, prices, catalogs, quotas and the ledger are
ignored.

A file that is not `kind:"configuration_export"`, `format_version:1` is `400`, and so is
any account, combo, rule or setting this version would refuse, before anything is
written. Over 32 MB is `413` (export without the ledger). A failure while writing is
`409`: what was written stays, and importing the same file again finishes the job.

## Quota snapshots

### `GET /admin/quota?keys=1,2` → `200`
Latest snapshot per key (or all keys when `keys` omitted) — the poller's read side.
Also `POST /admin/keys/{keyId}/quota` → `200` to force a live read + snapshot now.

---

## Model rules: caps and allowed hours

### `GET|POST /admin/model-rules` · `GET|PATCH|DELETE /admin/model-rules/{id}` → `200`
One rule per `(account_id, model_id)`: a rolling **token cap** and/or an **allowed-use window**.

- `cap_tokens` — `0` = unlimited; `cap_window` — `5h | daily | weekly | monthly` (default `monthly`).
- `max_context_tokens` — the declared context window (default `0` = unknown/unlimited). Requests whose estimated token count exceeds it are filtered before dispatch — no wasted upstream call. The estimate is 4 bytes per token; an inline picture, sound or file counts as 1,600 tokens, and an uploaded file as none. When no provider's window is large enough, the answer is `400` with `code: "context_length_exceeded"`.
- `win_start` / `win_end` — `HH:MM` local to `win_tz`; `end < start` wraps midnight; both empty =
  always allowed; an identical pair is rejected (empty window, not all-day).
- `win_days` — CSV of `0–6` (Sun=0), `""` = every day; `win_tz` — an explicit
  host-resolvable timezone or `instance` (the default for new rules).
- `enabled`, `note` optional.

`PATCH` changes only the fields you send, by id: a new `account_id` or `model_id` moves the
rule, and a pair another rule has answers `409`. The window fields move together: sending any of
`win_start`, `win_end`, `win_days` replaces the whole window, and `""` clears that part.

Enforcement: inside a combo, a hop whose rule says "not now" is **skipped silently** (the next
hop serves); a direct call returns `429` naming the rule and its window; a combo refused on
every hop returns `429`, not `502`.

## Compression profiles

### `POST /admin/model-rules/batch` → `200`
A group edit in one transaction: `{"upsert":[rule, …], "delete":[id, …]}` → `{"saved":N,"deleted":M}`.
Each upsert is a full rule row (as `POST`, an omitted `enabled` means enabled) that replaces the
rule for its `(account_id, model_id)` or creates it. Every rule saves or none does: a bad rule
answers the usual `422` naming its model, and a missing delete id is `404`, with nothing
changed. At most 2,000 rules per batch. The dashboard's Rules page sends its group edits here.

### `GET|POST /admin/compression-profiles` · `GET|PATCH|DELETE /admin/compression-profiles/{id}` → `200`
`stages` is an ordered engine pipeline over `session_dedup`, `ansi`, `fold`, `rtk`, `blobs`,
`jsonmin`, `headroom`, `tool_ref`, `lite` and `caveman`, validated against the engine registry on write (`budget` was deleted 2026-10-19 and is
rejected as an unknown engine). Stage options are engine-specific (e.g.
`{"engine":"rtk","options":{"keep_lines":6,"tool_classes":{"terminal":"log","web_extract":"preserve"}}}`
— `tool_classes` names an app's tools as `log`, `search` or `preserve`, overriding the built-in
table; any other value is a 400). Every engine applies to all three request shapes
(`/v1/chat/completions`, `/v1/messages`, `/v1/responses`).

- `exempt_last_turn` (default true) · `min_compress_ratio` (0.05) · `fail_open` (true) ·
  `auto_trigger_tokens` (0 = off) · `fresh_tool_output` (`keep` | `compress`, default `keep`) ·
  `enabled` · `notes`.
- `fresh_tool_output: compress` lets the tool-output engines trim a last message that is purely
  tool output (a `role:"tool"` message, a user message of only `tool_result` blocks, or a
  `function_call_output` item) on its first send; it is then frozen like any shipped message. A
  last message with any prose stays exempt. `keep` leaves the newest tool result whole.
- `DELETE` answers `422` while a combo or an app key uses the profile.
- Selection: per-request `x-ezllm-compression` header → the calling key's
  `compression_profile_id` (applies on direct `namespace/model` routes too) → the combo's
  `compression_profile_id` → off. Fail-open: an engine error passes the original request through untouched.

### `POST /admin/compression-preview` → `200`
Runs the real engines over a pasted sample; nothing is stored, sent upstream or ledgered. Body:
`text` (required, ≤ 256 KiB), `profile_id` (a saved profile — a paused one still previews) **or** an inline
`profile` (`stages` plus optional `exempt_last_turn`, `min_compress_ratio`, `auto_trigger_tokens`,
`fresh_tool_output`; lets an editor preview an unsaved draft; wins over `profile_id`), `kind`
(`tool_output` default | `prompt`), `tool` (the tool's name for `tool_output`, default `terminal` — it
decides whether rtk filters or preserves the text), `ignore_floors` (skip the ratio and absolute floors to see
what the engines alone can do). The sample is wrapped in a minimal conversation so it is never the exempt
final message. Stateless: no session memo. Answers `applied`, `tokens_before`/`tokens_after` (of the sample,
by the shared estimator), `saved_notional` (what a declined rewrite would have saved), `stages` (per-engine
`pre`/`post`/`saved`/`fired`/`cpu_ms`), `note` (why nothing shipped: a floor, `below auto_trigger_tokens`, …)
and `after` (the sample as it would ship; the original when not applied). Validation errors are `400`.

## Dashboard session and live feed

### First-start setup: `GET /admin/setup` · `POST /admin/setup`
There is no factory password. A fresh database (or one still holding the
pre-v26 factory password) has `dashboard_auth.first_boot = 1` and no usable
hash; the SPA shows only its set-password page until setup flips the flag.

- `GET /admin/setup` (public) → `{"first_boot":true}`.
- `POST /admin/setup` (public) `{"setup_code":"ABCD-EFGH","password":"…"}`.
  The setup code is minted at boot, printed in the first-boot banner, and
  changes on every restart; case, spaces and the hyphen are ignored.
  `200 {"token":"…"}` + the `ezllm_session` cookie (setup signs you in) ·
  `401` wrong code · `400` password under 12 characters · `409 setup_complete`
  once the password exists · `503 setup_unavailable` when no code was issued ·
  `429` after 5 failures per IP in 15 min (shared with login).
- `EZLLM_DASHBOARD_PASSWORD` / `_FILE` completes setup at boot instead.

### `POST /admin/logout` → `204`
Revokes the presented dashboard session (cookie, else bearer) server-side and
expires the `ezllm_session` cookie. No auth needed — it can only end the session
it is handed — and signing out twice is a no-op. A cookie sent from another
origin gets `403`, so another site cannot sign the operator out.

### `POST /admin/login` → `200` + session · `POST /admin/settings/password`
bcrypt dashboard password; the SPA renders and fetches nothing pre-auth.
Success: `{"token":"…"}` + the `ezllm_session` cookie · `401` wrong password
(every failure, empty included, counts toward the 5-per-15-min limit) ·
`409 setup_required` while first-boot setup is pending. Login, setup and
password change share 4 concurrent bcrypt slots process-wide; the per-IP
limit keys on the socket peer, or on `X-Forwarded-For` (walked right to left
past trusted hops) when the peer is a trusted proxy (`TRUSTED_PROXIES`); a request that
waits 2 s without one gets `429` + `Retry-After: 1`, which does not count as
a failed attempt.

### `GET /admin/notifications` · `POST /admin/notifications/read`
The dashboard bell. `GET ?limit=N` (default 50, max 200) →
`{"items":[{id, kind, severity, title, body, data, count, created_at, updated_at, read_at}], "unread": N}`,
newest update first. `POST …/read` takes `{"ids":[…]}` or `{"all":true}` → `204`.

| `kind` | `severity` | Raised when |
|---|---|---|
| `free_models_added` | info | a catalog save brings free models (first catalog: "available") |
| `free_models_removed` | info | free models leave a provider's catalog |
| `free_model_broken` | warn | a free model's probe fails on every surface (it leaves the pools) |
| `catalog_refresh_failed` | warn | the periodic refresh cannot list an account (repeats fold) |
| `client_budget_reached` | warn | a client token hits its cap (once per window) |
| `price_refresh_failed` | warn | the daily price refresh fails (repeats fold) |
| `bridge_updated` | info | the bridge updater promoted a CLI release and proved it |
| `bridge_update_blocked` | warn | a CLI release failed the update gate; the bridge keeps its release |
| `bridge_rolled_back` | error | a promoted CLI release failed its proof and was reverted |
| `stream_truncation` | warn | a hop ended >1% of its streams early over 24h, with at least 20 judged streams; one folded line per hop, checked every 15 minutes |
| `update_available` | info | the release check found a newer ezllm release; once per version, read or not, while the entry is kept |

The three bridge events are raised once per updater report, and only for reports written while
this process runs: the updater writes its outcome after the restart it causes.

### Push channels: `/admin/notification-channels`
Bell events also go to external channels. A new event is pushed to every enabled channel whose
`min_severity` it meets (`info` < `warn` < `error`); a repeat that folds into an unread row is
pushed again at most once a day. Delivery runs in the background: 10 s per attempt, three
attempts for a network failure, `429` or `5xx`, redirects never followed. Its outcome is the
channel's status — a failing channel never raises a bell event. Admin only.

| Request | Effect |
|---|---|
| `GET /admin/notification-channels` | `{"channels":[…],"kinds":{…},"max":10}`: the channels, each kind's fields (`name`, `secret`, `required`), the cap |
| `POST /admin/notification-channels` | add one → `201` with the channel |
| `PATCH /admin/notification-channels/{id}` | edit → `200`; an absent field is kept, `kind` cannot change |
| `DELETE /admin/notification-channels/{id}` | `204` |
| `POST /admin/notification-channels/test` | send one test message, one attempt → `{"ok":true}` or `{"ok":false,"error":"…"}`; takes a draft (no `id`) or a saved `id` with optional edits; only a saved channel tested as stored records the outcome |

Body fields: `kind`, `name` (1–60 characters), `enabled` (default true), `min_severity` (default
`warn`), `config` (non-secret fields) and `secrets`. In `secrets` on an edit, an absent name keeps
the stored value and `""` clears it. Validation errors are `400` and name the field, never a value.

| `kind` | `config` | `secrets` |
|---|---|---|
| `ntfy` | `server` (default `https://ntfy.sh`), `topic` (required) | `token` |
| `discord` | — | `webhook_url` (required, a `discord.com` webhook) |
| `telegram` | `chat_id` (required) | `bot_token` (required) |
| `webhook` | — | `url` (required), `bearer` |

A channel in a response carries `id`, `kind`, `name`, `enabled`, `min_severity`, `config`,
`secrets_set` (the names of the stored secrets — never a value), `target` (where it delivers, in
words: the ntfy topic URL, `Telegram chat …`, a webhook's scheme and host), `last_status`
(`""`, `ok`, `failed`), `last_error`, `last_sent_at`, `created_at`, `updated_at`. Secrets are stored
encrypted with the master key and checked by backup verification. A webhook receives
`{"kind","severity","title","body","created_at"}` with `Authorization: Bearer …` when set.

A repeat of an unread event with the same dedup key updates that row (`count`
+ 1) instead of adding one. Read rows older than 30 days are pruned; the table
keeps at most 500. Every catalog save also logs exactly which models were added
and removed, stamps `catalog_synced_at` on the account (`GET /admin/accounts`),
and, when models were added and the price refresh is on, prices them right away.

### `GET /admin/stream` → SSE
Two event types: `snapshot` (last 20 calls on connect, newest first) and `calls` (each committed
ledger batch).

### `POST /admin/route-explain` → `200`
A dry run of one routing decision: nothing is sent to a provider, no strategy cursor moves,
no rule or budget counts. Body: `model` (required), `surface` (`chat` default, `anthropic`,
`responses`), `client` (a key name, optional), `est_tokens`, `has_tools`. Answers
`{requested, kind ("combo"|"direct"), strategy, surface, usable, error, order_note?, hops:[…], key?}`.
Each hop has `namespace`, `model`, `status` (`candidate` = would be tried, `skipped` = dropped
and the combo carries on, `refused` = the request fails on it, as a pin does), `reason`, and for
candidates `wire`, `translated`, `reasoning_allowed`, `key_count`, `parked_until`. A hop is also
`skipped` when it is parked (on every key, for an account with several; until then `reason`
says how many keys are parked), when `est_tokens` exceeds the account's `max_context_tokens`, or when tools
are sent to gemini-web. Hops come in the combo's order; `order_note` says when the strategy
reorders them per request. With `client`, `key` reports `model_allowed`, `budget_spent` and
`spend_cap_reached`. `error` is what a real request would get when nothing can serve it.

### `GET|DELETE /admin/cooldowns`
`GET` → `{"cooldowns":[{"namespace","model","key_id","key_hint","until","strikes","probe_active","reason"}],"now":"…"}`:
the endpoints parked right now (cooling, or holding a recovery probe). Each key parks on its
own, so an account with several keys can list one model once per key. `DELETE` ends parks
early and answers `{"cleared":N}`: all of them, `?namespace=acme` for one account, or
`?namespace=acme&model=gpt-5` for one model, on every key. A `model` without a `namespace` is `400`, since
model ids repeat across providers. The next request tries the endpoint; a real failure
parks it again.

### `GET /admin/health` · `POST /admin/chat`
`health` counts the same rows the dashboard headline uses; `chat` executes through the **normal
inference path** (router → rules → compression → proxy → ledger) under an admin session — it is
the dashboard's own Chat page.

### `GET /admin/routable-models?protocol=` → `200`
The same handler and body as `GET /v1/models`, behind the admin gate instead of a client token:
the dashboard session lists what the gateway can route without holding a bearer key.

---

## Service defaults

The non-chat surfaces (`/v1/embeddings`, `/v1/images/generations`,
`/v1/audio/speech`, `/v1/audio/transcriptions`, and `/v1/images/edits`,
`/v1/moderations`, `/v1/rerank`, `/v1/videos/generations`, `/v1/music/generations`) get
per-endpoint default models,
backed by `service_bindings` + `service_probes`. The default applies **only when a
request omits `model`** — an explicit `model` always wins.

A successful answer whose type is `audio/*`, `video/*`, `image/*` or
`application/octet-stream` is passed to the client as it arrives, with no size cap:
speech starts playing before generation ends. If the upstream stops mid-file, the
client keeps what it received and the ledger records `stream truncated`. JSON answers
are read whole, up to 32 MiB.

### `GET /admin/services` → `200` → `{services: [ServiceCard, …]}`
Always every card in fixed order, including a first run with no providers:
`surface` (`embeddings|images_gen|audio_tts|audio_stt|images_edit|moderations|rerank|videos_gen|music_gen`), `endpoint`, `label`,
`description`, `mode` (`off|manual|auto` — `off` = no row stored), `model_target`
(stored binding, `manual` only), `resolved_target` (what a model-less request uses
right now; `""` = it will refuse), `target_exists`, `verified_models` (green probes
for THIS surface), `accounts` (enabled providers; `0` drives the "connect a
provider" state), `verdict` (`{model, ok, detail, tested_at}` for the resolved
target, or `null`), `probes` (every recorded test for THIS surface as
`{model, ok, detail, tested_at}` with a namespaced `ns/model` id, newest first,
at most 100; `[]` when none — the Services page marks verified models in its
picker and lists what `auto` may choose from).

### `POST /admin/services/{surface}/generate` → upstream answer, as-is
Admin-only "Try it" for the media services (`images_gen`, `images_edit`, `audio_tts`,
`audio_stt`, `videos_gen`, `music_gen`; any other surface → `400`). The body is the
operator's request **without `model`** — JSON, or multipart for `images_edit` / `audio_stt` —
and runs through the same pipeline as `/v1/*` (routing, failover, ledger), exactly as
`/admin/chat` does for chat. The saved service default serves it; with none, the usual
`service_not_configured` refusal. The upstream response is returned unchanged (image JSON,
audio bytes with their `Content-Type`, a transcript), and nothing is stored beyond the
ledger row.

### `PUT /admin/services/{surface}` → `200` (echoes the card) | `400` | `404`
Body `{"mode": "manual"|"auto"|"off", "model": "ns/model"}` (unknown keys rejected).
`manual` requires `model`, validated against what EXISTS — a namespaced id in the
account's live catalog (split on the FIRST slash, ids may contain slashes) or an
enabled combo name — never against transient rules/cooldown state. `auto` ignores
and clears `model`; `off` deletes the binding.

### `POST /admin/services/{surface}/test` → `200` (echoes the verdict) | `400` | `404`
Body `{"model": "ns/model", "prompt": "…"}` — `prompt` optional (max 2000 bytes). It
is sent verbatim on the endpoint's own wire field (`prompt` for images, `input` for
embeddings/tts); empty falls back to the per-surface default (embeddings `ping`,
images `a small red circle`, tts `ok`). `audio_stt` rejects a non-empty prompt with
`400` — it tests a file upload, not text, and an input the operator believes was
tested must never be silently dropped. The probe runs ONE real request through the
normal dispatch path (ResolveCandidates → ForwardCandidates) with an endpoint-appropriate
shape — embeddings `{"input":…}` · images `{"prompt":…,"n":1}` ·
tts `{"input":…,"voice":"alloy"}` · stt multipart with a 0.2 s silent WAV — and
stores the verdict in `service_probes` per `(surface, account, model)`. The call is
not ledgered (it is admin traffic; the verdict row is its record). **Image probes can cost provider quota — the UI confirms before each one and
no sweep ever runs one unattended.** `ok` means "the wire answered this service
shape", not output quality; `auto` may only pick tested-ok models.

### Model-less request behavior
- Service surface + usable binding → the default fills in and dispatches normally.
- Service surface + no usable default → `400` `service_not_configured` (typed, with
  `service` + `configure: "/services"`), ledgered like every other resolve failure.
- Chat surfaces are unchanged: `model` is still required (`400`).
- Auth is unchanged: unauthenticated calls to these routes return `401`.

---

## Apps that know ezllm

ezcode and ezharness, and any app that wants to, can find ezllm behind their base URL and use
what it knows. Every path here is extra: the inference endpoints above do not change, and an app
that never calls these sees ezllm exactly as before. To set those two up, see
[Use ezllm with ezcode and ezharness](ez-apps.md). All of them need an API key with the
`infer` role and answer only about that key. Design:
[docs/design/ez-client-integration-design.md](design/ez-client-integration-design.md).

### Headers an app sends

| Header | Value | What ezllm does |
|---|---|---|
| `X-Ezllm-Session` | the app's id for one task or conversation (at most 128 bytes) | Groups the calls in the ledger (`session_id`) and in `GET /v1/ezllm/sessions/{id}` |
| `X-Ezllm-App` | the app's name and version, such as `ezharness/1.4.0` (printable ASCII, cut at 64 bytes) | Records it in the ledger's `app` column |

Neither reaches a provider.

### Headers ezllm sends back

| Header | Example | When |
|---|---|---|
| `X-Ezllm-Call` | `c_83e0e992868c14c2ae84` | Every inference request, including ezllm's own errors. It is the ledger's `call_id` |
| `X-Ezllm-Served-By` | `up/gpt-6-luna` | When a provider answered: the hop that answered, after any failover |
| `X-Ezllm-Attempts` | `1` | With `X-Ezllm-Served-By`: upstream calls the request made, retries and failover included |
| `X-Ezllm-Budget` | `usd=20.00/monthly`, or `usd=3.20/monthly; tokens=812000/daily` | Every authenticated request of a key with a spend or token cap: what is left before this request, and the cap's window. The spend figure can be up to 15 seconds old |

The provider's own `X-Request-Id` still passes through. An `X-Ezllm-*` header from a provider is
dropped, so these always speak for this ezllm. Browsers can read all of them (CORS).

### `GET /v1/ezllm` → `200`
The handshake. An app calls it once; any other answer means "not ezllm, or too old".
```json
{"api":1,"client":"my-app","ezllm":"2.6.1","features":["models","call_id","calls","sessions","budget"]}
```
`api` changes only when something in this section changes incompatibly. `client` is the key's
name.

### `GET /v1/ezllm/models` → `200`
The models and combos the key may use (its `allowed_models`), with what an app needs to set
itself up.
```json
{"data":[
 {"bridge":false,"context_size":200000,"id":"up/gpt-6-luna","kind":"model",
  "price_per_mtok":{"cache_read":0.11,"cache_write":0,"in":0.6,"out":2.2},"protocols":null,
  "reasoning":{"required":false,"values":["none","low","high","max"]}},
 {"bridge":false,"context_size":128000,"id":"coder","kind":"combo","price_per_mtok":null,"protocols":null,
  "reasoning":{"required":false,"values":["none","low","high","max"]}}
]}
```
- `context_size` — a model's is its provider's **Context window** (the account's
  `max_context_tokens`); a combo's is its own `context_size`. `null` when not set.
- `reasoning` — the `reasoning_effort` values ezllm learned from the provider's refusals
  ([Reasoning vocabulary](#reasoning-vocabulary)). `null` when nothing is known; `values` is
  `null` when the provider named no list. A combo's values are the ones every hop with a list
  accepts, and `null` when no value suits them all; `required` is true when any hop needs
  reasoning.
- `bridge` — the model runs on a subscription bridge; a combo is `true` when any enabled hop does.
- `price_per_mtok` — the current USD price per million tokens; `null` when unpriced and for
  combos.
- `protocols` — the probed wires (`chat`, `anthropic`, `responses`) that answered `true` or
  `false`; untested wires are left out, and `null` means none was tested. `null` for combos.

### `GET /v1/ezllm/calls/{id}` → `200` | `404`
One request of this key by its `X-Ezllm-Call` id, with what it cost.
```json
{"bridge":false,"call_id":"c_83e0e992868c14c2ae84","compression_saved":0,"cost_usd":0.005597,
 "failed_request_ids":"","requested":"up/gpt-6-luna","rows":1,"served_by":"up/gpt-6-luna","status":200,
 "tokens":{"cache_read":15000,"cache_write":0,"in":3234,"out":912,"reasoning":0},
 "ts":"2026-12-22T00:05:19.474Z","unpriced_rows":0,"upstream_request_id":"req_7Hq2"}
```
`tokens` and `cost_usd` add up every ledger row of the request: the answer and any failed
attempt that reported usage (`rows` counts them). `cost_usd` is priced like
`GET /admin/cost` and is `null` when no row had a USD price; `unpriced_rows` counts those.
The row is written within a moment of the response ending. Before that, and for another
key's call, the answer is `404` with `reason: "call_not_found"`, so ask once the response has
been read and retry once after half a second.

### `GET /v1/ezllm/sessions/{id}` → `200` | `404`
This key's totals for one `X-Ezllm-Session` id. The id may contain `/`.
```json
{"by_model":[{"cost_usd":0.005597,"model":"up/gpt-6-luna","rows":1}],"calls":1,"compression_saved":0,
 "cost_usd":0.005597,"failed":0,"first":"2026-12-22T00:05:19.474Z","last":"2026-12-22T00:05:19.474Z",
 "rows":1,"session":"ezh-7f3a","tokens":{"cache_read":15000,"cache_write":0,"in":3234,"out":912,"reasoning":0},
 "truncated":false,"unpriced_rows":0}
```
`calls` counts requests (a request's failed attempts are one call with it); `failed` counts
requests whose answer was an error. A session longer than 20,000 rows reports its newest
20,000 and says `truncated: true`. Unknown, or another key's: `404` with
`reason: "session_not_found"`.

## Conventions

- Timestamps: RFC3339 UTC. `ms` fields are integers ≥ 1 (`ttft_ms` floors at 1).
- `hint` is the only surviving form of a credential: `sk…5E5i` (≤8-char secrets mask fully).
- Paging: `?limit=` (default 100, max 1000) + `?offset=` on list endpoints.
- The frontend is same-origin-served by the Go binary from `web/dist` in production; in dev it
  proxies `/admin`, `/v1`, `/healthz` to `127.0.0.1:20129`.

### Accounting source for translated traffic

Ledger token buckets and `raw_usage` come from the effective upstream wire,
using the account's usage convention before client response projection.
Client-visible usage may expose a smaller subset. Failed client conversion
still retains reported upstream usage. SSE accounting observes bounded source
frames as they are consumed; native response bytes remain unchanged.

### Meter recovery

`pending_usage_meter` records the call ID and budget reservation ID for durable
ledger rows whose counter updates failed. The normal ledger flush or the next
budget/model-meter read replays these debits transactionally, exactly once,
and only then releases their reservations. Recovery survives restarts.
Admission returns `503 budget_unavailable` while client-meter recovery fails;
model rules retain their existing refusal when their meter is unavailable.
No HTTP response field or application release version changes with this schema.

### Reasoning vocabulary

`models.reasoning_vocab` (CSV, in the provider's order) and `models.reasoning_required` record
what a model accepts for `reasoning_effort`, read from its own 4xx refusal during live traffic or a
key-test probe. The next request to that model has a top-level `reasoning_effort` clamped down to
an accepted value, or up to the cheapest accepted value when nothing at or below the ask is legal.
A stored list can name a disabling value (`off`/`none`) the model nevertheless refuses, so a
mandatory model never receives one; the field is DROPPED only when a mandatory model's stored list
names no non-disabling value at all. A model with nothing learned receives the body untouched. Facts
merge: a refusal that names only a mandate keeps the stored list, and a mandate is never lowered.
Only catalogued models are learned. No HTTP response field changes; design:
docs/design/reasoning-effort-design.md.

### Null `tool_calls` in chat requests

A Chat Completions request whose messages carry `"tool_calls": null` reaches the provider without
that member: no tool calls, the same as an absent field. Some gateways refuse the null with "expected
array, received null". Only a member of a message object, with the literal value `null`, is removed;
the other bytes are sent as the client wrote them, and a request without one is sent unchanged.
Anthropic, Responses and other request shapes are not read. No HTTP response field changes.

### Usage reported by retries and failed hops

A delivered request retains its normal ledger row. Each earlier upstream
attempt that reports usage also produces an accounting row under its own
account, provider key, model, and status. These rows share the client/session
identity, use `err: "upstream attempt discarded before delivery"`, and contain
source `raw_usage`. They do not duplicate compression savings or the delivery
row's budget reservation. Usage and cost totals include all observed attempts;
call counts can exceed the number of client requests. Attempts without reported
usage are kept in diagnostics, without estimated token charges.

The discarded-body observer reads at most 32 MiB (the normal JSON response
cap), including bounded SSE events. Usage outside an unread/oversized body or
after transport failure is not estimated. The final fallback response is
accounted once as the delivery row, rather than as an extra discarded attempt.

## Instance settings, sessions, diagnostics and backups

All routes in this section require admin authentication. Cookie writes retain
same-origin enforcement. Settings writes accept at most 32 KiB and exactly one
JSON object, with unknown envelope/setting fields rejected.

| Method and route | Input / result |
|---|---|
| `GET /admin/settings` | `revision` and `fields`; each field has `value`, `source`, `editable`, `saved`, and `apply`. Sources: `default`, `yaml`, `settings`, `environment`, `flag`. |
| `PATCH /admin/settings` | Send `revision` and nonempty `values` object. Values are typed settings; null removes a saved override. Success returns the new full view. Invalid or deployment-locked fields reject the whole update with 400; stale revision returns 409; persistence failure returns 503 with the previous policy active. |
| `GET /admin/settings/sessions` | Active sessions with opaque `id`, `created_at`, `expires_at`, `browser`, and `current`. IDs are independent of authentication tokens/digests. |
| `DELETE /admin/settings/sessions/{id}` | Revoke one dashboard session; 204, including an unknown/already-revoked ID. |
| `POST /admin/settings/sessions/revoke-all` | Revoke every dashboard session; 204. Client API tokens are unaffected. |
| `GET /admin/settings/diagnostics` | Allowlisted `version`, `uptime_seconds`, `database_bytes`, `bridges` (each `id`, `enabled` and the updater's `update` verdict: `result`, `checked_at`, `current`, `candidate` — never its free-text `detail`; a running bridge's `admission` counters `in_flight`, `queued`, `max_concurrent`, `max_queue`, `served`, `rejected_queue_full` and nothing else from its runtime), `jobs`, effective `settings`, safe deployment metadata (listen address/source, storage kind, master-key source and trusted proxy count), and configured backup status. `download=true` sets an attachment filename. No filesystem paths, credentials or request content. |
| `GET /admin/update` | The release check's last answer; never starts one. `enabled`, `current`, `latest`, `available`, `url` (the release notes page) and `checked_at`. With the check off, or before it has answered, `latest`, `url` and `checked_at` are empty and `available` is false. |
| `GET /admin/backups` | `ready`, `running`, `last_outcome`, optional `last_finished`, optional sanitized `error` for inventory failures, and `backups`. `ready` describes configuration/inventory readiness; each run separately checks writability. Completed records have `id`, `created_at`, `bytes`, and `verified`. An unconfigured instance returns an empty list and `ready=false`. |
| `POST /admin/backups` | Start a manual job; 202 with status `running`. Returns 409 if storage is unavailable, a job is already running, or shutdown has begun. Poll the GET route for completion. |

### Editable settings

| Setting | Type / validation |
|---|---|
| `usage_timezone` | Nonempty resolvable IANA zone; default UTC. |
| `translation_enabled`, `automatic_probing`, `price_refresh` | Boolean. Existing environment switches override saved values. |
| `update_check` | Boolean, default true. Daily check of GitHub's latest ezllm release. `EZLLM_UPDATE_CHECK` overrides it. |
| `catalog_interval` | Duration, at least 1 minute. Default 12h. |
| `retries` | Integer 0–9; 0 disables same-hop retry. Default 3. |
| `attempt_budget` | Integer 0–64; 0 means unlimited. Default 8. |
| `dispatch_deadline` | Duration at least 1 second, or empty for unlimited. Governs selection/retry waits, never an active stream. |
| `cooldown_429`, `cooldown_5xx` | Positive durations; defaults 60s. Upstream Retry-After retains precedence. |
| `cooldown_strikes` | Positive integer; default 3. Existing expiry times are preserved. |
| `backup_enabled` | Boolean, default false. Enabling requires configured writable storage and a separate backup encryption secret. |
| `backup_hour` | Integer 0–23, instance timezone; default 3. |
| `backup_keep` | Integer 1–365, default 7; counts completed verified backups. |
| `notify_free_models_added`, `notify_free_models_removed`, `notify_free_model_broken`, `notify_catalog_refresh_failed`, `notify_client_budget_reached`, `notify_price_refresh_failed`, `notify_backup_failed`, `notify_bridge_updated`, `notify_bridge_update_blocked`, `notify_bridge_rolled_back`, `notify_stream_truncation`, `notify_update_available` | Boolean, all default true. Apply to future dashboard bell events and so to push channels. |
| `notify_quota_warning`, `notify_balance_low`, `notify_cookie_expiring` | Boolean, all default true. The early warnings: an hourly check reads each enabled provider's quota and cookie expiry. A usage page that refuses the provider's sign-in (HTTP 401/403) is said once (`quota_read_refused`, on while either quota or balance warnings are) and not read again until the provider's settings or key change. |
| `alert_quota_percent` | Integer 1–100, default 80. A quota window at or over this warns, once per window. |
| `alert_balance_below` | Number above 0, default 2, in the provider's currency. A lower balance warns once, and again only after a read sees it back at or over this. |
| `alert_cookie_hours` | Integer 1–720, default 48. A session cookie expiring within this many hours warns, once per cookie. |
| `gemini_query_key` | Boolean, default false. Accept an ezllm key in the `?key=` query string on the Gemini surface. Keys in URLs are written to proxy and browser logs. |
| `ledger_retention_days` | Integer, default 0 (keep every call), else 32–3650. Calls older than this are rolled into `calls_daily` (one row per UTC day, account, key, client, alias, surface and model) and deleted, by the hourly job. Usage, cost and day reports read both, so their totals do not change; a rolled day counts at noon UTC. The median TTFT, `GET /admin/requests` and the ledger in `GET /admin/export` cover only the calls kept. Calls with a pending meter debit are kept until it is settled. |

Duration settings retain the limits of their existing YAML counterparts.
`apply` is `immediate` for operator values; changing a deployment override still
requires a process restart. `saved` can remain true while an environment override
masks the saved value. Settings are stored in the
`instance_settings` singleton as `revision` and `values_json`; job timestamps use
`instance_job_health`. `dashboard_session_details` maps internal digests to opaque
management IDs and bounded browser descriptions. These tables ship with schema
version 31.

Model-rule `win_tz` also accepts `instance`, the default for new rules.
Inherited rule usage reads committed ledger timestamps in the admitted timezone's
calendar range. Client-token budgets and date-only expiries use the same usage timezone.

Configuration exports retain format version 1 and add `settings`, containing
saved non-secret operator overrides. Existing export fields and streamed completion
manifests remain; exports still require a database/master-key backup for recovery.
Browser preferences, backup encryption secrets and deployment path configuration
are not included. See [settings-runbook.md](settings-runbook.md) and
[recovery-runbook.md](recovery-runbook.md).
