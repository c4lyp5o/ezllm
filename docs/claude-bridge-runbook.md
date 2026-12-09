# Claude subscription runbook

How the Claude bridge behaves, its limits and its caps. **To turn it on, follow
[Turn on Claude](bridges/claude.md).** Design: [claude-subscription-design.md](design/claude-subscription-design.md).

## What it is

A **loopback-only Anthropic Messages surface inside the ezllm process**
(`internal/claudebridge`, bound to `127.0.0.1:8790`) that drives the **official
Claude Code CLI** against a Claude subscription login. ezllm sees it as a plain
`anthropic-compatible` account. The CLI is the only thing that talks to Anthropic —
nothing else ever holds the subscription credential. One container, no sidecar.

## Boot and CLI releases

With the bridge on, a CLI that is missing or does not run, or a process without `USER` and
`LOGNAME`, **stops ezllm from starting**: it would otherwise look healthy while every
subscription request fails. Each check of the CLI gives up after 20 seconds. A missing login does not stop it: the
start line says `login=logged-out` and requests answer 401. The bind is loopback-enforced. The account's shared secret generates itself into
`data/claude-bridge.token` (0600) on first boot.

Run a pinned **copy** of the CLI, as the setup page does, never a file under
`~/.local/share/claude/versions/`: the CLI's auto-updater deletes old versions there, and
the next container recreate then fails the boot.

`ezllm bridge-check claude` runs the boot checks against a staged CLI and exits non-zero
on any problem, stricter than boot, which reports flag drift and keeps serving. `--json` prints the verdict (`ok`, `version`, `release`, `live`,
`problems`) for the [updater](bridge-update-runbook.md). `--live` then drives real turns
through the bridge (plan quota, the shared login), only when every static check passed.
A version the updater proved is listed in `qualified.json` in the bridge directory, and
boot reports it qualified; any other version still boots and is reported `unqualified`.

## Wire it into ezllm

1. **Account** (dashboard → Providers → Add provider → **Claude Pro/Max (bridge)**).
   The preset fills in everything below, shows the bridge's CLI version, login
   and plan, and supplies the key itself — Save & validate key is the whole step.
   By hand (API):
   - kind `anthropic-compatible`
   - base URL `http://127.0.0.1:8790/v1`
   - key: `cat data/claude-bridge.token` (on the host; the file is gitignored)
   - `usage_convention`: `anthropic` (cache excluded from `input_tokens`, matching
     the native envelope the surface emits)
   - Sync the catalog, then **Test** — expect the `claude-haiku-5-5` probe to pass.
2. **Combo** — one hop, this account. Never add it to a combo your
   apps use by default, never make it an automatic fallback: the plan's real limit is a shared rolling window the router
   cannot observe.
3. **Drain cap (Rules) — required before any agent uses the combo.** On the Rules
   page, for the claude-sub account:

   | model | cap_tokens | cap_window |
   | --- | --- | --- |
   | `claude-sonnet-5-5` | 300,000 | `5h` |
   | `claude-haiku-5-5` | 300,000 | `5h` |
   | `claude-opus-5-5` | 1 | `5h` |

   Rules count cache-cold input plus output (cache reads excluded). A measured agent
   turn counts about 300–1,000 tokens early in a session and more as history grows,
   so 300,000 is roughly 300+ short turns, about half the plan's window
   (design §2.1). The 5h block is calendar-aligned (00–04, 05–09, …), not
   Anthropic's rolling window. Over cap, the hop answers 429 naming the rule. Opus
   stays out of agent combos; its cap of 1 is a backstop, since one call still
   passes per block.

## Tools

Client tools pass through to upstream unchanged and come back as `tool_use` under
their own names; nothing runs inside the bridge or the CLI. The client executes its
tools and sends `tool_result`s on the next request, as with any Messages endpoint.
`thinking` and `output_config` (effort, format) also pass through as you send them.
The CLI is told your `output_config.effort`. Without one it sends none, so the model's
API default applies, not Claude Code's own default (medium on Sonnet 5.5, where the API's
is high). Measured on CLI 2.1.332 with Haiku 5.5: effort `low` answered with no
thinking in 123 output tokens, and `max` thought first, in 368. Before, both ran at the
CLI's default (137 and 139). `temperature` and `top_p` are still dropped: subscription
routes reject them.

OpenAI chat clients work through ezllm's normal translation. Only the newest
two `cache_control` markers survive (native spends two of upstream's four), or
one when the request also sets a top-level `cache_control`.

## Parity with a direct API call

A request through the bridge runs as the same request would on the API. Claude Code
adds two short system blocks to every request, a billing line and "You are a Claude
agent, built on Anthropic's Claude Agent SDK."; the subscription needs them. Measured
on CLI 2.1.332 with Haiku 5.5, the system prompt "Be brief." and the message "Reply
with exactly: ok" cost 51 input tokens.

Claude Code fills what a request leaves out with its own settings. The bridge sends
the API's instead:

1. **Thinking.** Without `thinking` in the request, the bridge sends the API's
   default: adaptive on Claude 5 models, off on earlier ones. Claude Code turned
   thinking on for every model: Haiku 4.5 answered "ok" with 36 thinking tokens.
2. **Context management.** Your `context_management` passes through. Without one,
   the bridge sends an empty edit list. Claude Code's own edit made the API refuse
   every request with `thinking` set to `disabled`.
3. **Model ids.** The `[1m]` suffix is removed from the model id sent upstream:
   Claude 5 models have a 1M context window by default. `haiku`, `sonnet` and `opus`
   are left for the CLI to resolve. Both failed with "There's an issue with the
   selected model".
4. **Automatic caching.** A top-level `cache_control` passes through. The second call
   of a 3,750-token conversation then costs 4 input tokens, and the rest is read from
   the cache.

`ezllm bridge-check claude --live` refuses a CLI whose plain turn costs more than 100
input tokens.

What still differs from the API:

| API | through the bridge |
| --- | --- |
| every request | Claude Code's two system blocks |
| `system` as several blocks | one block, joined with blank lines, which Claude Code marks for caching |
| `cache_control` on content blocks | the newest two kept (one with a top-level `cache_control`); Claude Code uses the other two |
| `temperature`, `top_p`, `top_k` | dropped: subscription routes reject them |
| `metadata` | replaced by Claude Code's |
| `speed`, `service_tier`, `inference_geo` and other fields | dropped |
| `anthropic-beta` headers | not forwarded: Claude Code sends its own |
| an assistant message last (prefill) | 400 |
| server tools, `parallel_tool_calls` | 400 |

## Verify

For a simple first check, use the gateway's [model-list command](../README.md#2-finish-setup-in-the-dashboard)
and select a model from this account. Send a short prompt through the dashboard
or your client. Requests consume subscription quota.

The repository's optional live proof makes several calls and requires an inference
key. The script defaults to `http://127.0.0.1:20129`. Replace the model ID with one from your account:

```sh
EZLLM_URL=http://127.0.0.1:20129 EZLLM_TOKEN=YOUR_EZLLM_KEY \
  python3 tests/prove_claude_bridge.py YOUR_NAMESPACE/YOUR_MODEL
```

Run this only against a test instance you control; the optional ledger check uses
`EZLLM_ADMIN_TOKEN`.

## Plan windows on the provider card

Every CLI run reports the plan's state in a `rate_limit_event`: the 5-hour and
7-day windows as a utilization fraction plus reset times. The bridge keeps the
last reading and serves it on `GET /v1/usage` (same `x-api-key`) in the percent
shape the Providers page already draws — **rolling** = the 5-hour window,
**weekly** = the 7-day window. Press **Quota** on the claude-sub account to read it.

- **Fresh read (optional):** paste your claude.ai Cookie header into the account's
  `management_key` (it must contain `sessionKey` and `lastActiveOrg`; keep the
  `cf_clearance`/`__cf_bm` cookies — Cloudflare challenges a bare session). **Quota**
  then reads `GET claude.ai/api/organizations/{org}/usage` (`five_hour` → rolling,
  `seven_day` → weekly, `utilization` already a percent) without spending a request,
  and falls back to the bridge reading below if that read fails (expired cookie,
  challenge). `cf_clearance` expires; re-paste when the card goes back to `observed_at`.
- The reading is only as fresh as the **last call** (`observed_at` in the raw
  body); the CLI has no way to read it without making one.
- Before the first call after a restart the bridge answers 404 and the card shows
  `–` ("measured"). The first request through the account fills it in.
- These are Anthropic's own numbers for the whole subscription, including use
  from claude.ai and other devices — they will not match ezllm's ledger, and
  they are not the Rules caps (those count only ezllm traffic, in calendar blocks).

## Failure modes

- **401** — no usable login where the CLI runs it. Check `USER`/`LOGNAME` are set
  and `/claude-sub/.credentials.json` exists and is readable by the container uid.
  On macOS the login is in the Keychain instead of that file: run ezllm in the desktop
  session of the user who signed in (SSH cannot open the Keychain).
- **429 `rate_limit_error`** — the plan's window is exhausted (or overage is off and
  the window is full). Wait for the reset; the CLI's own words are in the body.
- **400 `max_output_tokens`** — the request's `max_tokens` is smaller than the
  model's thinking budget needs. Raise it (256+ is comfortable for Haiku 5.5).
- **400 `chat_tools_unsupported`** — the request carried a server tool
  (`web_search_*`, `code_execution_*`, …), an OpenAI-shaped tool on `/v1/messages`,
  or `parallel_tool_calls`. The message names the field; send client tools only.
- **Boot: "does not resolve to the official Claude Code CLI"** — the
  `/opt/claude-bridge` mount in your `compose.yml` is missing, or its `current`
  link points at nothing.

## Turn it off

Set `EZLLM_CLAUDE_BRIDGE` to `off` and restart ezllm (recreate the container with
Docker), then disable the account or delete the combo in the dashboard. No schema, no other provider, and no client
configuration is affected.
