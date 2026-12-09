# GitHub Copilot subscription bridge — runbook

How the Copilot bridge behaves, its limits and its costs. **To turn it on, follow
[Turn on GitHub Copilot](bridges/copilot.md).** The official Copilot CLI runs behind a
loopback listener; ezllm never speaks Copilot's private API and never mints a session
token. Design: [copilot-cli-bridge-design.md](design/copilot-cli-bridge-design.md).

## What runs

`internal/copilotbridge` serves `/healthz`, `/status`, `/v1/models` and
`/v1/chat/completions` on `127.0.0.1:8793` (loopback only, bearer-gated with the
bridge token). Requests use `copilot --headless --stdio` with a fresh session.
The warm pool is on by default and reuses only successfully
cleaned-up processes. Plain text can fall back to `copilot -p`; requests carrying
tools or images cannot take that fallback. Prompts and native image blobs travel
on stdin, not argv.

## Boot and CLI cache

Boot fails loudly if the CLI is missing or `EZLLM_COPILOT_HOME` is not a directory: a
bridge that started without a login would look healthy while every request 401s. Every
setting: [environment.md](environment.md).

The CLI unpacks a ~236 MB package into its cache on first run. The setup page points
`XDG_CACHE_HOME` at `/data/copilot-cache` so that survives restarts; without it the
bridge uses a temp dir and unpacks again every time.

The bridge speaks headless protocols 3 and 4, proven live on CLI 1.0.112 and 1.0.114.
Run [`bridge-check`](#gates-and-updates) before using any other release.

## Adding the provider

Providers → Add provider → **GitHub Copilot (bridge)**. No key to paste: the
server resolves the bridge token on the key-add call (`kind: copilot-bridge`,
base `http://127.0.0.1:8793/v1`). If the bridge is off, the add answers 409
naming the env var.

## Models

There is NO non-interactive model list, and the CLI does not say which ids a
plan includes. So the catalog is every id the CLI KNOWS, and the plan decides at
request time:

- At boot the bridge runs `copilot help config` (a local help page: no network,
  no premium request) and reads the documented `model` ids, so a CLI update is
  picked up at the next restart. `copilotModelIDs` in `cmd/ezllm/copilotbridge.go`
  is the built-in copy of that list (CLI 1.0.105) for when the read fails, and
  `TestParseHelpConfigAgainstTheRealCLI` fails if the help page changes shape.
- Ids the CLI reports on `auto` turns are learned on top (`learned_models` on
  `/status`).
- A model the login does not include answers **403 `model_not_in_plan`**: from the
  bridge before any spawn when the id is not in the catalog, and from the CLI's
  own refusal otherwise. The router treats it as "model unavailable", not as an
  unhealthy hop.
- `auto` stays FIRST: the key test probes the first candidate, and `auto` is the
  one id every plan answers (the picker shows it as "Copilot Fusion").
- The interactive `/model` picker is the only plan-aware list. Which models are
  enabled for routing is the operator's call in the dashboard.

## What this hop can and cannot do

- **Every turn runs over `copilot --headless --stdio`**, with `-p` as the fallback
  for plain chat. `/status` `channel` says which applies.
- **Client tools are native.** The model calls the caller's tools,
  the bridge returns the batch as `tool_calls` (`finish_reason: "tool_calls"`) and
  stops the turn, and the caller's next request carries the results into a fresh
  session (see the history bullet below). Consequences:
  - Only the caller's tools are visible. The CLI's shell and file tools are not,
    so nothing runs on the ezllm host, and a caller's tool named `bash` goes to the caller.
  - `tool_choice` none is a plain turn with no tools visible. Named and
    `required` choices are refused so another hop can enforce them.
  - Only `function` tools. Tool names may use ASCII letters, digits, underscores
    and hyphens, as the CLI enforces at session creation.
  - **If the channel breaks:** on a CLI whose channel is missing or at another
    protocol version, plain chat falls back to `-p` (logged as `plain chat falling
    back to -p`, and back to its scaffolding cost), and a request with tools answers
    400 `chat_tools_unsupported` before anything is billed, so the router fails over
    with no cooldown. A tool the CLI cannot register gets the same 400. `/status`
    reports the boot check and the log has `copilot bridge: channel unavailable`.
    Protocols 3 and 4 are supported. Protocol 4 (CLI 1.0.113 and newer) groups the
    `session.create` options, including the tool allowlist, so a new protocol is a
    request-shape change to re-measure, not only a number: see `channelProtocolVersion`
    and `nestSessionConfig` (`internal/copilotbridge/channel.go`) and the SDK's
    [breaking changes](https://github.com/microsoft/copilot-sdk/blob/main/docs/v2-breaking-changes.md).
- `reasoning_effort` (or `reasoning.effort`) is the session's
  `inference.reasoningEffort`, and `--reasoning-effort` on the `-p` fallback. The model
  decides which levels it takes; an unknown word is a 400. Measured on CLI 1.0.121 with
  `claude-haiku-5.5`: `low` answered with 0 reasoning tokens, `xhigh` with 190.
  Without one, the Claude models get their API default (`apiDefaultEffort`): `medium`
  on Claude Opus 5.5 and Claude Haiku 5.5, `high` on Claude Sonnet 5.5. The CLI would
  send `medium` to every model. Other models get the CLI's default.
  `parallel_tool_calls` is `inference.allowMultipleToolCalls`.
- `verbosity` (`low`, `medium` or `high`) is the session's `inference.verbosity`; any
  other value is a 400. Without one, the session asks for `medium`, the API's default:
  the CLI would send GPT and MAI models `low`. Claude and Gemini models take no
  verbosity, so nothing changes for them. In a local mock the setting reached the
  request on every CLI from 1.0.113 to 1.0.123. Live on 1.0.123, `low` to `high` took
  `gpt-6.1-terra` from 93 to 237 output tokens and `mai-code-2` from 174 to 295, and
  left `gemini-4-hydrogen` unchanged. Protocol 3 has no place for it and the `-p`
  fallback no flag, so there the CLI's default applies.
- No thinking summaries. The CLI asks for summarized thinking by default (Claude's
  `display: "summarized"`), which the bridge never returns. The session's
  `inference.reasoningSummary` is `none`, the API's default (protocol 4).
- `max_completion_tokens` (or `max_tokens`) caps the reply on Claude models. It is the
  session's `inference.capabilities.limits.max_output_tokens`, which the CLI sends
  upstream as `max_tokens` (otherwise the model's 128000). **On GPT, MAI and Gemini
  models it changes nothing:** the CLI sends them no output limit, so a reply is never
  cut to fit. Asked for the numbers 1 to 60 with a limit of 20, `gpt-6.1-terra`,
  `mai-code-2` and `gemini-4-hydrogen` each wrote all 60 (live, CLI 1.0.123). A limited
  request never falls back to `-p`, which cannot cap a reply, and a protocol 3 channel
  answers 400 `chat_parameter_unsupported` so the router takes it elsewhere.
- `response_format` `json_schema` holds the reply to the schema. It is the turn's
  `responseFormat` on `session.send` (Claude's `output_config.format`), with `strict`
  as sent. Like a limit, it needs protocol 4 and never falls back to `-p`. The SDK has
  no `json_object`, so that is refused, and so are `n>1` and logprobs. **Gemini models
  ignore the schema:** they answered in free text, strict or not (measured live on CLI
  1.0.123 with `gemini-4-hydrogen`). So a schema request for a Gemini model, or for
  `auto`, which may pick one, is refused with 400 `chat_parameter_unsupported`, and
  the router takes it elsewhere.
- **History is native on CLI 1.0.116 and newer.** Earlier turns are imported into the
  session (`session.history.importConversation`) as real user, assistant, tool-call
  and tool-result messages, and the last user message is sent as written. The caller's
  system text replaces the CLI's system message, with nothing added. A request that
  ends with tool results runs the model over the imported history, as the CLI's own
  loop does after a tool, and goes upstream as `x-initiator: agent` (see Cost to
  expect). A lone user message is native on any CLI. On an older CLI, and for a history the import cannot carry exactly (tool
  history without declared tools, an unanswered call, an empty message, a trailing
  assistant message, images before the last message), the history is flattened into
  one transcript with a short note on how to read it. A refused import falls back the
  same way, at no cost. `runtime.stage_timings` in `/status` counts `history_import`
  and `history_import_refused`. On the `-p` fallback the system text is flattened too,
  behind the CLI's own scaffolding.

## Cost to expect

Measured 2026-11-05, CLI 1.0.105: **1 premium request per turn**, so one per step
of a tool loop. On CLI 1.0.116 and newer, a request that ends with tool results is
agent-initiated, and the CLI counts it as no premium request (measured 2026-12-09,
CLI 1.0.123). On AI-credit plans the charge follows tokens and the model, so every
step still costs credits, and `copilot_nano_aiu` in `raw_usage` is that charge in
billionths of a credit.

| Turn (no cache) | Prompt tokens | AI credits |
|---|---|---|
| Plain, short, `auto` on the channel | 95 | 0.025 |
| Two tools, `gpt-6-luna` on the channel | 182 | 0.00422 |
| Plain, 189 KB, `gpt-6-luna` on the channel | 59,095 | 0.740 |
| Plain, short, `gpt-6-luna` on the `-p` fallback | 13,957 | 0.1747 |

The `-p` floor of ~13–14k tokens is the CLI's agent scaffolding (≈9.4k of it its 27
tool schemas). Later `-p` calls would read part of it from cache. Channel turns took
11–27 s end to end when measured, and each request spawns a new child. One short reply
measured a model call of about 1 s, so most of a short turn's time is outside the
model.

## Accounting

Usage comes from the CLI's own events. CLI 1.0.114 sends the session's running token
totals in `session.usage_checkpoint`. From CLI 1.0.115 the checkpoint holds only
premium requests and AI credits, and tokens come once per model call in
`assistant.usage`, which the bridge adds up (measured 2026-12-09). Either way
`prompt_tokens` is INCLUSIVE (`input` + `cache_read` + `cache_write`), the cached
slice rides `prompt_tokens_details.cached_tokens`, and the ledger derives the
cold part. Verified end-to-end: bridge reported 13,971 inclusive with 9,420
cached; the ledger row stored `tokens_in 4,551` + `tokens_cached_read 9,420`.
A turn with no usage block stores ZEROS — "unknown", never estimated. The `-p`
fallback never prints `assistant.usage`, so on a newer CLI a `-p` turn reports premium
requests and AI credits but no tokens.
`raw_usage` also carries `copilot_premium_requests` and `copilot_nano_aiu`, the turn's
AI-credit charge in billionths of a credit.

## Failure classes

| CLI words | Bridge | Router behaviour |
|---|---|---|
| not logged in / authentication | 401 `not_logged_in` | fail fast, no backoff |
| premium requests / quota / rate limit | 429 `quota_exhausted` | cool the hop |
| not in your plan / id not in the catalog | 403 `model_not_in_plan` | do not park as unhealthy |
| anything else | 502 `cli_failed` | normal failover |

## Gates and updates

`ezllm bridge-check copilot` is the check to run after every CLI update. The static check
is free:

```sh
ezllm bridge-check copilot --bin ~/.local/share/copilot-bridge/current/copilot --home ~/.copilot-sub --json
```

The live check, which the updater needs before it switches, spends three premium
requests with the session cache on (the default) and two with it off. A CLI older than
1.0.116 adds one, because it sends tool results as a user turn:

```sh
ezllm bridge-check copilot --bin ~/.local/share/copilot-bridge/current/copilot --home ~/.copilot-sub --live --json
```

Two tiers, like the other bridges:

- **Static (free, no request):** the binary resolves, `--version` reports, and the
  undocumented `--headless --stdio` channel answers at protocol **3 or 4** and accepts
  a `session.create`. That last part is the point of the check: `--headless` is
  not in `copilot --help`, so a release can move it without any version number
  moving.
- **`--live`:** **proves the login**, then drives a plain turn (with the session
  cache on, a plain turn and its continuation in the same session) and a client-tool
  batch, then the request a client sends next: the calls and their results. Its
  answer must use the results, and a CLI that refuses the imported history fails.
  Each plain turn must report input and output tokens; AI credits alone fail. The
  text is judged, never printed.

**The static tier cannot prove a login, and says so.** Measured 2026-11-06: an
empty `EZLLM_COPILOT_HOME` still passes `session.create`, because the CLI only
reads the credential when a prompt asks GitHub for something. With a stripped
environment (`env -i`, no session stores) the same call answers
`No GitHub OAuth token or Copilot HMAC key provided` — so **promotion requires
`--live`**, and a static pass is a note, not a verdict:

```
{"bridge":"copilot","ok":true,"version":"1.0.105","release":"qualified","live":true,"problems":[]}
```

**Managed updates.** The [updater](bridge-update-runbook.md) supports Copilot and is
off for it by default; set `bridges.copilot.enabled` to turn it on. The live gate honors warm-pool mode and closes its workers when finished.

**Version-sensitive:** a release that renames `session.usage_checkpoint` or
`assistant.usage`, or moves their fields, records usage as unknown (zeros). Parser
fixtures in `internal/copilotbridge/bridge_test.go` (`-p`), `channel_test.go` (the
channel, numbers written as `1.0`) and `token_usage_audit_test.go` (the per-call shape)
are the tripwire — if they pass and a live turn reports zeros, the events moved.

## Known gaps

- `--headless` is not listed in `copilot --help`; it is what the bundled SDK runs.
  A CLI update could change it, which is why every tool turn checks the protocol
  version and falls back to the refusal above.
- On a CLI older than 1.0.116, a tool loop costs one premium request per step.
  Keeping the session open between HTTP requests measured only ~20% cheaper in AI
  credits and is not built (design §10 addendum).
- The channel's settings were checked live on four models: `claude-haiku-5.5`,
  `gpt-6.1-terra`, `mai-code-2` and `gemini-4-hydrogen` (`bridge-check copilot --live`
  passes on CLI 1.0.123 with each). Other models are taken to behave like the one of
  their family. A model the login lacks is refused at session creation at no cost.
- The CLI puts its date and time (`<current_datetime>…`) before every user message it
  sends, which a direct API call would not carry.
- No quota panel reading: the CLI does not expose the plan's premium-request
  balance headlessly, so the dashboard shows the bridge's last usage, not live
  remaining quota.

## Slow responses

The loopback bridge's `/status` response includes `runtime.stage_timings`, with
`count`, `avg_ms` and `last_ms` for each observed stage. Inspect `ping` and
`session.create` for CLI readiness/session overhead, `model_wait` for the wait
after send acknowledgement, and `usage_drain`/`session.delete` for cleanup.
`queue` measures wait for an acquired concurrency slot. These are aggregate,
overlapping measurements, not additive phases or percentiles; concurrent calls
can update different last values. No request content is retained.

Streamed tool batches are flushed before accounting cleanup. Usage and stream
completion still follow cleanup, so clients that wait for `[DONE]` before
executing tools retain that wait. Do not shorten the accounting timeout based
on first-response latency alone. Measured examples and limitations are in
[copilot-latency-diagnostics.md](design/copilot-latency-diagnostics.md).

## Warm CLI processes

Process reuse is on by default. Set
`EZLLM_COPILOT_BRIDGE_WARM_POOL=off` and restart to go back to one process per
request. Accepted enabled values are `on`, `true`, `1`, or unset; disabled
values are `off`, `false`, `0`. Invalid values fail startup.

The pool starts lazily and uses the existing concurrency/queue settings. Each
process serves one request at a time. With session caching off, each request creates a fresh session
with its own system message and explicit tool allowlist. Reuse requires usage,
idle and a successful session deletion. Cancellation, timeouts, protocol errors
or uncertain cleanup discard the process; possibly billed inference is not
replayed automatically. Delayed events from completed sessions are discarded;
missing or unexpected session IDs fail the turn and retire the worker.

Idle workers expire after one minute. Workers also retire after 100 successful
turns or 15 minutes of age, checked between requests. Binary identity/size/mtime
is checked before reuse; a changed binary causes replacement. Configuration or
login changes should be followed by a restart. Shutdown drains HTTP requests
within the existing grace period, then kills and reaps warm workers.

`GET /status` exposes `runtime.pool` (`enabled`, `workers`, `idle`, `closed`) and
`runtime.stage_timings`. Watch setup timings and memory on a small host. On one host, one CLI retained approximately
270–282 MiB RSS over a three-turn proof; two warm workers can therefore retain
substantial memory. That sample does not establish a steady-state memory bound.
The existing concurrency cap and worker expiry limit exposure. First requests
are still cold, and model processing time is unaffected by process reuse.

## Completed-conversation cache

On by default: unset, `EZLLM_COPILOT_BRIDGE_CACHE` follows
the warm pool. Set it to `off` to disable it; an explicit `on` with the warm
pool off fails startup.
A matching request must supply the unchanged prior messages and assistant answer,
then one new user message, with the same explicit model, system and tools.
Cache markers may move without changing the actual conversation.
Only the new user turn is sent to the retained native conversation. No new
service or worker pool is added. Each worker retains at most one completed
session, capped at 1 MiB of normalized history and the existing expiry limits.

Tool availability does not prevent reuse, but a newly emitted tool batch is
accounted and deleted. Tool-result continuations, images, `auto`, edits and
identical stateless retries take the fresh-session path. This mode does not
cache an active tool loop. Failed cleanup or regressed usage counters
cannot trigger another inference automatically.

The loopback `/status` reports `session_cache`; watch
`runtime.stage_timings.session_cache_hit.count` along with vendor cache-read and
credit counters. Native checkpoints are cumulative, while HTTP/ledger usage
remains per request. A matching native session does not guarantee provider cache
hits. Setting the cache flag back to `off` and restarting restores fresh sessions
while retaining process pooling. Run CLI qualification in the same configured
mode; cache mode adds one small call to its live gate.

See [the cache design and measured evidence](design/copilot-completed-session-cache-design.md)
for matching, accounting, lifecycle and experiment limits.

## Image input

Copilot accepts OpenAI `image_url` parts in user messages when the URL is an
inline `data:image/png;base64,...` or `data:image/jpeg;base64,...` value. The
bridge validates base64, image header/MIME agreement and dimensions, then sends
native in-memory blob attachments through `session.send`. Base64 stays out of
the text prompt; numbered markers preserve image order and historical-message
association in the flattened transcript. No image file is written by the bridge.

| Constraint | Behavior |
|---|---|
| Model | Use an explicit model ID; image requests with `auto` are refused. |
| Formats | Inline PNG and JPEG only. Remote HTTP URLs, file paths and other formats are refused. |
| Bridge bounds | At most four images, 4 MiB decoded per image, 8 MiB decoded total, 20 million pixels per image. |
| Model bounds | The CLI's `models.list` must advertise vision and usable count, size and MIME limits; its stricter limits apply before session creation/inference. |
| `detail` | Omitted or `auto`; `low`/`high` are refused because the CLI owns image processing. |
| Message roles | User messages only, including historical user messages. |
| Channel failure | Refusal is preserved; no text-only fallback that drops the image. |

Measured on CLI 1.0.105, `gpt-6-luna` advertises **one image, up to 3 MiB**.
Two tiny live HTTP requests through the implementation, non-streaming and
streaming, both identified a two-color PNG correctly and returned positive usage.
The warmed process remained reusable. This proves that tested model/path, not
vision availability on every model in the catalog. Usage remains the CLI's
reported accounting; each request creates its own session.

Image/parameter refusals occur before inference. Check the selected model's
advertised limits when an image is refused rather than increasing the bridge's
global bounds. Antigravity's headless stream-json input remains text-only.
