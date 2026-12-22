# Codex subscription runbook

How the ChatGPT (Codex) bridge behaves, its limits and its caps. **To turn it on,
follow [Turn on ChatGPT (Codex)](bridges/codex.md).** Design:
[codex-subscription-design.md](design/codex-subscription-design.md).

The bridge supports text, streaming, images, reasoning effort and summaries,
structured output, plan windows, and client tools with continuation. Read the [platform requirements](#platform-requirements--read-this-first)
before you rely on tools.

## What it is

A **loopback-only OpenAI Chat Completions surface inside the ezllm process**
(`internal/codexbridge`, bound to `127.0.0.1:8791`) that drives the **official
Codex CLI** (`codex app-server`) against a ChatGPT Plus/Pro login. ezllm sees it
as a plain `openai-compatible` account. The CLI is the only thing that talks to
OpenAI — ezllm never reads or replays the ChatGPT tokens.

Codex is a coding agent. Its **own** tools (shell, file edits, browser,
sub-agents) would run on the ezllm host, next to `/data` with the master key and
every provider key, so the bridge switches them off. **Your client's tools are a
different thing and do work**: the model asks for them, the bridge hands the call
to your client as an ordinary OpenAI `tool_calls` entry, and your client runs it
on its own machine.

## Platform requirements — read this first

Client tool calling through this bridge **requires Landlock**, a Linux kernel
feature the bridge uses to stop the Codex process from writing anywhere except
its own scratch directory and login directory. Without Landlock the bridge still
runs, but **client tools are switched off** and every request that carries
`tools` is refused with a 400. This is deliberate, not a bug.

### Why

Turns run with the bridge's [parity catalog](#parity-with-a-direct-api-call): the model
gets the client's tools as plain functions and no Codex tool at all, neither `exec` nor
`apply_patch`. When the bridge cannot write that catalog it falls back to Codex's own,
which runs every model code-mode-only. A client tool is then reachable only from inside
Codex's JavaScript tool (`exec`), so the bridge has to leave that tool's runtime on. The
runtime has no file system, network or process access, but Codex also exposes its own
`apply_patch` (file-writing) tool inside it, and no setting removes it. Landlock makes
sure that tool cannot write outside the request's own folder, as a **kernel guarantee**
instead of a promise from Codex's code, which is why client tools still need Landlock.
With client tools off, `exec` is disabled and `apply_patch` is unreachable, so the
guarantee holds without Landlock.
Measurements: [design](design/codex-subscription-design.md) §2.5 and §2.12.
When Landlock is available, **every** Codex child runs inside it, text-only
requests and the `codex exec` fallback included; on the parity catalog's fallback, tool
requests also leave the code-mode runtime on.

The child can read the system folders, its login folder and the folder the CLI is
installed in. If that folder also holds your home or login folder (a CLI at
`~/bin/codex`, say), it gets the CLI's own files only. Certificates named in
`SSL_CERT_FILE` and `SSL_CERT_DIR` are readable too.

Kernels before 6.2 (Landlock ABI 1 and 2) cannot stop a confined process from emptying
a file its user may write to. Everything else on this page holds there.

### What works where

| host | Landlock | text, streaming, all models, reasoning effort, images, structured output | client tools |
| --- | --- | --- | --- |
| Linux, kernel ≥ 5.13, Landlock enabled, container allows the syscalls | yes | ✅ | ✅ |
| Linux without Landlock (old kernel, disabled LSM, or blocked by seccomp) | no | ✅ | ❌ — 400 `chat_tools_unsupported` |
| macOS, Windows (native binaries) | — | ❌ bridge refuses to start | ❌ |
| Docker on Linux, **default** seccomp profile (verified 2026-10-23, kernel 6.8) | yes | ✅ | ✅ |
| Docker Desktop (Mac/Windows) | depends on its Linux VM kernel | check `/status` | check `/status` |

### Check your host

The kernel must be 5.13 or newer, and the second line must list `landlock`, as in
`lockdown,capability,landlock,yama,apparmor`:

```sh
uname -r
cat /sys/kernel/security/lsm
```

In WSL the second command can say `No such file` while Landlock works.

Neither command proves the **container** may use it — Docker's seccomp profile
can block the Landlock syscalls even when the kernel has them. The bridge's own
answer is authoritative: it tries Landlock at boot and reports the result.

Its start line has `landlock=…`, `client_tools=…` and `parity_catalog=…`:

```sh
docker logs ezllm | grep -i "codex bridge"
```

The dashboard preset shows bridge status. The loopback bridge `GET /status`
also carries the same fields; it is reachable only from the ezllm network
namespace, and the distroless container has no shell or curl:

| field | values |
| --- | --- |
| `landlock` | `available (ABI <n>)` · `unavailable: <reason from the kernel>` |
| `client_tools` | `enabled` · `disabled (no Landlock)` · `disabled (code-mode host missing)` |
| `parity_catalog` | `true` · `false`: at boot the bridge could not write its [parity catalog](#parity-with-a-direct-api-call), so turns carry Codex's own context |

### What a client sees when tools are off

```json
{"error":{"type":"invalid_request_error","code":"chat_tools_unsupported",
 "message":"client tools are disabled on this host: Landlock is unavailable (<reason>). See docs/codex-bridge-runbook.md#platform-requirements--read-this-first"}}
```

The request is refused **before** Codex starts, so it costs no plan quota. Plain
text requests on the same account keep working. An agent that needs tools
(Claude Code, any tool-using client) cannot use this hop until the host
has Landlock — route it to another account, or fix the host.

### Fixing a host without Landlock

- **Old kernel (< 5.13):** upgrade the kernel. There is no workaround.
- **Kernel has Landlock but it is not active** (`landlock` missing from
  `/sys/kernel/security/lsm`): add it to the kernel's `lsm=` boot parameter,
  keeping the modules already listed, e.g.
  `lsm=lockdown,capability,landlock,yama,apparmor`, then reboot. Where that
  parameter lives depends on your bootloader and distro.
- **Kernel is fine but the container is blocked:** the container's seccomp
  profile must allow `landlock_create_ruleset`, `landlock_add_rule` and
  `landlock_restrict_self`. Use a profile that adds those three syscalls. Do
  not run the container with `seccomp=unconfined` to get there: it removes
  far more protection than Landlock adds.

### No override

There is no way to enable client tools without Landlock: nothing else would confine
the child, whose sandbox is always writable.

### Writable request workspace

Every Codex child runs Codex's `workspace-write` policy for its private
per-request working directory. The child
uses `approvalPolicy=never`, also pinned as `approval_policy="never"`
in CLI startup configuration: this headless bridge
has no approval UI and declines approval RPCs, so `on-request` cannot provide a
usable escalation path. Operations outside the workspace fail.

Writable mode does not enable Codex's native shell, grant access to the client's
workspace, or remove the outer Landlock domain. Client tools execute in the
calling application. Their filesystem permissions are independent of the Codex
child's sandbox: the client's tools read and write on the client's own machine.

With the parity catalog the model never hears of this workspace: the child sends no
environment or permissions block, and the bridge adds nothing to the client's
instructions, as with a direct API call. On the fallback (Codex's own catalog) the
child describes its sandbox to the model, so the bridge adds context to tool-bearing
requests: the model should attempt caller tools instead of inferring a caller-side
denial from its local sandbox. That guidance also treats environment checks,
repository inspection, plans and progress reports as intermediate steps of an
implementation request, to continue until completion, a user pause or a concrete
blocker. Actual caller tool failures and approval requirements still apply. This is
instruction steering, not a guarantee of model behavior or a grant of filesystem access.

### Model choice for long caller-tool tasks

Measured 2026-11-14 by replaying one stalled agent turn (same 78-message
history, tools and prompt) through this bridge on the ChatGPT subscription:

- `gpt-6.1-terra` ended after 4–9 requests and reported the task unfinished in
  both runs. Removing persona lines that ask for consensus did not change this;
  `xhigh` effort extended it to 41 requests, still unfinished.
- `gpt-6.1-sol` ran 70 and 110 requests and finished both runs (tests, browser
  CRUD, lint and build verified). `gpt-6-astra` finished in 57 requests.

The stopping is a model trait, not a bridge fault: the same bridge path, code
mode and caller guidance sustained long runs with sol and astra. These runs predate
the parity catalog, which sends neither code mode nor the guidance: how long a model
keeps going now depends on the client's own prompt, as with a direct API call. Terra's
subscription default effort is `low`; the bridge forwards the client's
`reasoning_effort` unchanged. For long autonomous caller-tool work, route to
`gpt-6.1-sol` (or `gpt-6-astra`); longer runs consume more subscription quota.
With the parity catalog, caller tools are plain functions and code mode is off. On the
fallback, Codex's catalog runs every model code-mode-only: the bridge declares caller
tools as one `client` namespace and lists it in
`features.code_mode.direct_only_tool_namespaces`, so the model calls them directly, and
code mode stays on for tool requests. Measured on 0.174.0, a CLI that ignored the
direct-only setting with code mode off left the model with no tools ("the read-file tool
is unavailable").

### Zero-token steps and usage attribution

Since caller tools became direct (see above), each tool call is a model step of its own.
This section describes code mode, the fallback, and the CLIs before 0.174.0.

In code mode the model calls caller tools from a JavaScript script. Each awaited
call reaches the caller as its own request; when the result comes back, the
script continues to its next call without new model work. Those requests are
successful but record no tokens, and each costs one 250 ms tool-batch window.
The dashboard labels them "no tokens" and Analytics → Requests can hide them
(`hide_empty`). Measured 2026-11-14: about 65% of `gpt-6.1-sol` requests in a
long agent task were such steps.

Usage for the model call that wrote the script arrives only after the script's
tool calls finish (measured event order: tool calls, then
`thread/tokenUsage/updated`). While the bridge waits for the caller's results,
that usage cannot be known, so it is recorded on a later request of the same
turn. Totals stay correct; per-request attribution in code mode lags by design.

Independent tool calls are already batched: in six measured runs, with and
without extra guidance, the model issued three independent calls together, so
they reached the caller as one batch. Sequential steps in agent traces are
dependent calls (for example a patch, then its test run).

Instructions participate in the template cache key. Updating this guidance
selects a new template and may cause an initial cache warm-up; unchanged
subsequent requests retain affinity. Restarting the service also clears parked
tool turns and in-memory templates, so deploy between active tasks where possible.
The caller's full history remains available for fresh replay after a restart.

## CLI releases

Pin a **copy of the whole release directory**, as the setup page does. `bin/` holds the
CLI **and** `codex-code-mode-host`, the runtime client tools need: copy only the CLI and
tools stay off (`/status` → `client_tools: disabled (code-mode host missing)`). The
bridge starts the CLI with `--disable in_app_updates`, so a running bridge never updates
itself.

`ezllm bridge-check codex` runs the boot checks against a staged CLI and exits non-zero
on any problem, stricter than boot, which reports the exec fallback or a missing code-mode host and
keeps serving. `--json` prints the verdict (`ok`, `version`, `release`, `live`,
`problems`) for the [updater](bridge-update-runbook.md). `--live` then drives real turns
through the bridge (plan quota, the shared login), only when every static check passed.
A version the updater proved is listed in `qualified.json` in the bridge directory, and
boot reports it qualified; any other version still boots and is reported `unqualified`.

## Boot checks

Boot fails loudly — the process does not start — when:

- the binary is missing (`EZLLM_CODEX_BIN`, default `/opt/codex-bridge/current/bin/codex`);
- the CLI refuses a lockdown flag, or reports a locked feature as still enabled
  (one exception, `unified_exec`, is explained in design §2.5);
- the app-server lacks a method **and** `codex exec` lacks a fallback flag;
- there is no login in `EZLLM_CODEX_HOME` (default `/codex-sub`);
- `EZLLM_CODEX_BRIDGE_ADDR` is not loopback (default `127.0.0.1:8791`);
- the host is not Linux.

Every setting: [environment.md](environment.md).

## Wire it into ezllm

1. **Account** (dashboard → Providers → Add provider → **ChatGPT Plus/Pro (bridge)**). The preset fills in everything below, shows the bridge's CLI
   version, login and tool state, and supplies the key itself — Save & validate key
   is the whole step. By hand (API):
   - kind `openai-compatible`
   - base URL `http://127.0.0.1:8791/v1`
   - key: `cat data/codex-bridge.token` (on the host; gitignored)
   - `usage_convention`: leave `auto` — it describes the Messages wire only; this
     surface speaks Chat Completions, whose `prompt_tokens` already include
     `prompt_tokens_details.cached_tokens`
   - Sync the catalog (every model the login serves, hidden ones included), then **Test**.
2. **Combo / fallback chains:** allowed. Cap the account with **Rules** before agents use
   it: the bridge itself has no cap.

## Client tools

Send ordinary OpenAI `tools`. What happens behind the bridge:

1. The client's function tools are declared to Codex as dynamic tools: plain
   functions, which the model calls by their own names, as with a direct API
   call. On the fallback they are one namespace named `client` that is a direct
   model tool; should a CLI ignore the direct-only setting, the model reaches
   them from code-mode JavaScript instead (`await tools.get_weather({city: "KL"})`),
   which runs in a V8 isolate with no file system, network or process access,
   inside the Landlock domain.
2. Each call comes back to the client as a normal `tool_calls` entry,
   `finish_reason: "tool_calls"`. The model may make several calls in one reply,
   as the API allows by default (`parallel_tool_calls: true`); calls it makes
   together arrive together in one response.
3. **Continuation:** the Codex child stays alive with the turn paused on the
   pending calls. Your next request — the usual one carrying the `tool` messages,
   matched by `tool_call_id` — answers those calls, and the **same turn
   resumes**. A turn that waits for one result before making the next call simply
   stops twice.
4. Tool results reach the model whole, as with a direct API call
   (`tool_output_token_limit` is set to 1,000,000 tokens, past every context window).
   The catalog's own limit is 10,000: Codex keeps a longer result's start and end,
   drops the middle and does not tell the model. Measured on 0.174.0 with
   `gpt-6-luna`, a 1,500-line read with the answer in its middle came back wrong 3
   times out of 3 at 10,000 and right 3 times out of 3 at 60,000. Your client sizes
   its own results.
5. A paused turn is held for **10 minutes**, at most **8** at once (the oldest is
   dropped). A follow-up that finds nothing held — expired, dropped, or the bridge
   restarted — still works: the bridge replays the conversation, calls and
   results included, as a transcript on a fresh child. Correct, but slower and
   without the paused turn's state. `/status` → `parked_tool_turns` shows how
   many are waiting. Shutting ezllm down reaps every paused turn's child.
6. A request's 300-second budget covers the wait for a free slot as well as the
   run (a full bridge answers 504 instead of queueing forever). Cancelling a
   request ends its child even when the CLI or the client has stopped reading;
   a stream write the client leaves undrained for 60 seconds ends the request.
   Pending output is capped at **1 MiB or 4,096 deltas**, plus the delivery batch
   already in progress (at most the same size). If the pending backlog exceeds
   either cap, the bridge ends the turn with `output_backpressure` and reaps its
   child independently of the stalled write. It never silently drops deltas
   from an otherwise successful answer.

Mappings and limits:

| OpenAI | Codex |
| --- | --- |
| `tools` (function) | dynamic tools; other tool types → 400 |
| `tool_choice: "auto"` | default |
| `tool_choice: "none"` | no tools declared |
| `tool_choice: "required"` / `{function: {name}}` | an instruction to call (Codex has no forced choice; best effort) |
| `parallel_tool_calls` (default `true`) | sent as `true`: several calls may come in one reply |
| `parallel_tool_calls: false` | an instruction to call one at a time (best effort) |
| legacy `functions` | 400 — send `tools` |

Usage attribution: Codex reports a sampling's tokens when the sampling ends, and
the sampling that makes a tool call ends only after the result comes back. So the
response carrying `tool_calls` can report 0 tokens and the follow-up carries the
whole turn. The sum is exact; the split between the two requests is not.

## Structured output and reasoning

| request | what the bridge does |
| --- | --- |
| `response_format: {type: "json_schema", json_schema: {strict: true, schema}}` | the schema constrains the final message (`turn/start outputSchema`; `--output-schema` on the exec fallback) |
| `response_format: {type: "json_schema", json_schema: {schema}}` without `strict: true` | an instruction that carries the schema, with its name and description. The API constrains nothing without strict either, and Codex sends every schema with strict on, which the API refuses for a schema strict mode cannot take (an optional property, say) |
| `response_format: {type: "json_object"}` | an instruction to answer with one JSON object — no schema exists to enforce |
| `reasoning_effort` (or `reasoning.effort`) | the child's `model_reasoning_effort`, and the turn's effort; `minimal`/`none` → `low`; anything the model does not offer → 400 naming what it does; without it `medium`, the API's default |
| `verbosity`: `low` · `medium` · `high` | the child's `model_verbosity`; without it `medium`, the API's default; any other value → 400 |
| `reasoning.summary`: `auto` · `concise` · `detailed` · `none` | Codex's reasoning summaries stream as `reasoning_content` (chat delta and message), before the answer. Without it the bridge asks for none: Chat Completions returns no reasoning text |
| `service_tier`: `priority` (or the legacy `fast`) | the child's `service_tier`: the catalog's `Fast` tier (1.5× speed). `auto`, `default`, `flex` and `scale` run at the plan's default |

On the fallback (Codex's own catalog), a request without effort or verbosity gets the
catalog's defaults instead: `low` verbosity, and `low` effort for some models.

Effort is set as config because Codex 0.174.0 does not apply `turn/start`'s
effort on its own. Measured with `gpt-6-luna` at `high`: effort only on the turn
gave 0 reasoning tokens and a wrong count 3 times out of 3; as config it gave
57–70 reasoning tokens and the right count 4 times out of 4.

Summaries appear only when the model reasons enough to summarize: a trivial
prompt at low effort produces none. `max_tokens`, `temperature`, `top_p` and
`stop` have no Codex equivalent and are ignored.

There is no `/v1/responses` surface: Responses clients reach this account
through ezllm's router translation, like any other Chat Completions account.

## Parity with a direct API call

A request through the bridge reaches the model as a direct API call would: the
client's messages and tools, and nothing Codex adds. Measured on 0.174.0 with
`gpt-6-luna`, the system prompt "Be brief." and the message "Reply with exactly: ok"
cost 18 input tokens, and the request the CLI sent held those two messages and
nothing else. Before, the same request cost 5,164.

How the bridge gets there:

1. **Quiet context.** Every child runs with settings that drop what Codex adds to
   a turn: the skills catalog, multi-agent instructions and tools, the environment
   block (the child's folder, shell and date), the permissions, apps and
   collaboration-mode blocks, memories and `request_user_input` (`QuietContext` in
   `internal/codexbridge/runner.go`). The CLI ignores a setting it does not know: a
   release that renames one brings its block back, which makes the plain turn of
   `bridge-check codex --live` grow, and past 100 input tokens qualification fails.
2. **Parity catalog.** Model turns run with a copy of Codex's model catalog
   (`CODEX_HOME/models_cache.json`, copied to `CODEX_HOME/codex-parity-catalog.json`)
   through `model_catalog_json`. The copy drops code mode, `apply_patch` and the
   experimental tools; turns off the compact request format, which without code
   mode's tools sent the system prompt twice (a 2,649-token prompt cost 5,297) and
   always sent `parallel_tool_calls: false`;
   and takes the API's defaults for verbosity and effort, `medium`. The bridge
   rewrites the copy whenever Codex refreshes its catalog, so new models appear.
3. **Instructions as sent.** The client's system and developer messages are the
   instructions, unchanged. Without one the model gets none.
4. **Clean cache templates.** See [Prompt-cache affinity](#prompt-cache-affinity).

`parity_catalog: false` on the start line or in `/status` means the copy could not be
written at boot: no catalog cache yet, or one this version cannot read. Turns then run
with Codex's own catalog, code mode and the guidance described under
[Writable request workspace](#writable-request-workspace). `ezllm bridge-check codex
--live` refuses a CLI whose plain turn costs more than 100 input tokens, or for which
no copy can be written.

What still differs from the API:

| API | through the bridge |
| --- | --- |
| `max_tokens`, `max_completion_tokens` | ignored: Codex has no output limit setting |
| `tool_choice: "required"` or a named function | an instruction (best effort) |
| `parallel_tool_calls: false` | an instruction (best effort) |
| `n` other than 1 | 400 |
| `temperature`, `top_p`, `stop`, `logprobs` | ignored |
| `prompt_cache_key` | ignored: the cache template's key applies |
| a request without a system message, on the cache path | an empty developer message, about 4 tokens |

## Plan windows on the provider card

Press **Quota** on the account: the bridge answers `GET /v1/usage` from
`account/rateLimits/read` — **rolling** = the 5-hour window, **weekly** = the
7-day window, both as Codex reports them. The read starts a CLI child for about
0.2 s and spends no plan quota. These are OpenAI's numbers for the whole
subscription (ChatGPT and other Codex use included), not ezllm's ledger and not
the Rules caps.

## Verify

For a first check, use the gateway's [model-list command](../README.md#2-finish-setup-in-the-dashboard),
then send a short prompt to an available model through the dashboard or your client.
Requests consume subscription quota.

The optional repository proof makes several calls and requires an inference key.
The script defaults to `http://127.0.0.1:20129`.
Replace the model ID with one from your account, and run only against a test
instance you control:

```sh
EZLLM_URL=http://127.0.0.1:20129 EZLLM_TOKEN=YOUR_EZLLM_KEY \
  python3 tests/prove_codex_bridge.py YOUR_NAMESPACE/YOUR_MODEL
```

`EZLLM_ADMIN_TOKEN` enables the optional ledger check. The separate CLI live tests
are for maintainers; see `internal/codexbridge/live_test.go` for their setup.

## Failure modes

| symptom | cause | fix |
| --- | --- | --- |
| 429 `rate_limit` naming a usage limit | the plan window is spent | wait for `resetsAt` on the card; a combo skips the hop |
| 401 `unauthorized` | the login expired or was revoked | `CODEX_HOME=~/.codex-sub codex login --device-auth` |
| 400 `model_not_found` | the model is not on this login | Sync the catalog |
| 400 `chat_tools_unsupported` | tools are off on this host: no Landlock, the code-mode host is missing, or the exec fallback is active | `/status` → `landlock`, `client_tools`, `channel`; see the platform requirements |
| a tool follow-up is slow and the model "forgets" what it was doing | the paused turn expired (10 min) or was dropped (8 held) and the bridge replayed | answer tool calls promptly; check `parked_tool_turns` |
| 503 `binary_missing` | the mount is gone | re-copy the pinned binary, recreate |
| 502 `native_closed` | the CLI died mid-answer | `docker logs ezllm`; the message carries the CLI's stderr |
| 502 `output_backpressure` (or a terminal stream error) | pending output exceeded 1 MiB or 4,096 deltas behind a slow consumer | drain the response promptly and check downstream buffering; the turn has ended and its child was reaped |
| answers arrive in one chunk, `/v1/models` 404 | the bridge is on the **exec fallback** (`/status` → `channel`) | the CLI release dropped an app-server method; pin the qualified release |

## Turn it off

Set `EZLLM_CODEX_BRIDGE` to `off` and restart ezllm (recreate the container with Docker),
or disable the account. Nothing else is touched.

## Common confusion

- **"Codex can't run commands / edit my files."** By design: Codex's own tools
  are off on every host. The bridge serves the **model**; your client is the
  agent and runs its own tools.
- **"Tool calls fail with `chat_tools_unsupported`."** The host has no
  Landlock. Check `/status` → `landlock`, then see
  [fixing a host](#fixing-a-host-without-landlock).
- **"It works on my laptop but not on the server."** Different kernels or
  different container seccomp profiles. Compare `/status` on both.
- **"The bridge won't start on macOS / Windows."** It is a Linux feature; run
  ezllm in a Linux container, or [WSL](wsl.md) on Windows.

## Conversation history

Startup automatically selects native structured history when the
CLI advertises `thread/inject_items`; `/status.native_history` reports the
selection. CLIs without it and exec
keep text-transcript replay. Incomplete tool groups in the history also use transcript
replay before inference. A native injection error fails before inference;
it does not spend a second model request to repair history.

Fresh app-server requests retain user/assistant roles, function-call and result
IDs, and text/image ordering. Explicit assistant `phase` labels are preserved;
Chat Completions messages without them use commentary when tool calls are present
and final-answer otherwise. This reconstructs the available turn boundary; it
cannot recover arbitrary interleaved phases already flattened by a client.

Native history is injected into the request thread after any template fork.
Shared cache templates remain configuration-only, and matching parked tool
results still resume their existing child without reinjection. Caller ownership
and canonical history checks include semantic phase. Cache identity does not
include caller history. Landlock and approval policy `never` remain in force.

OpenAI documents phase preservation as relevant to early stopping. This corrects
conversation representation, but the small live comparison does not establish
that it fixes every long-session persistence failure. See the
[design and measured evidence](design/codex-conversation-fidelity-design.md).

## Prompt-cache affinity

Caching is on by default; `EZLLM_CODEX_BRIDGE_CACHE=off` opts out.
Boot validates experimental `thread/fork`, `thread/resume`,
`thread/inject_items` and `thread/delete` support and enables empty-template
forks when available. Otherwise the default uses the original path and reports
the reason in `/status.cache_selection` (mode `default`). `on` requires support and fails startup if unavailable;
`off` explicitly selects the original path. Unknown values fail startup.
The cache requires app-server. The decision
happens before inference, never as a second model call to repair a failed turn.

Each independent request launches a new CLI, resumes a matching template,
and forks a separate ephemeral prediction thread with the caller's complete
history. Templates retain model, instructions, tools and scratch paths, never
caller dialogue or child answers. A template holds its instructions as its one
history item, a developer message, so a fork's model input is the instructions once,
then the caller's history. Forks share their template's prompt-cache key: measured
on 0.174.0 with `gpt-6-luna`, the third request with the same 2,650-token system
prompt read 2,432 tokens from the cache, where fresh threads, each with its own key,
read none. (Templates used to hold an empty user message instead, which reached every
fork's model input with a `<turn_aborted>` "the user interrupted the previous turn"
notice after it.) A request without a system message gets an empty developer message,
about 4 tokens, as a template needs one item. Caller tools still execute in the
calling harness. A pending native tool turn keeps its existing process until
its caller supplies results; completed turns return only their empty template.

`GET /status` reports `approval_policy=never`, the requested/effective mode and
reason under `cache_selection`, and `fork_cache` counts: `enabled`, `hits`, `idle`, `credits`
and `cleanup_failures`. A hit means template reuse; actual cache reads remain
in native usage and OpenAI `prompt_tokens_details.cached_tokens`. Input totals
already include those reads. No extra warm-up model turn is sent.

Idle templates keep no process and expire after one minute. Their private scratch
contents are removed after process exit. Idle capacity equals concurrency; total
credits are concurrency plus the parked-tool limit. Templates retire after
15 minutes or 100 requests. Supported native deletion uses transient control-only
CLI processes under the same admission cap, never a model turn. Failed deletion
holds its credit until restart, bounding additional retained parents; inspect
`cleanup_failures` before restarting. Graceful shutdown waits up to 21 seconds
for cleanup. An abrupt kill can leave empty templates in native `CODEX_HOME`
rollout/index storage, including their instructions and tool definitions.

The updater copies the setting into qualification and requires an
`auto`, `ephemeral-forks` (explicit `on`) or `off` policy proof, plus
`approval_policy=never`. Effective cache mode proves fresh-request reuse and
caller-tool continuation; unsupported auto mode reports its fallback reason. Changing the setting requires requalification. Measured results
and design: [empty-template cache](design/codex-empty-template-cache-design.md).

## Caller ownership of pending tools

Gateway authentication derives an opaque identity per client key or dashboard
session. The proxy strips externally supplied `X-Ezllm-Caller` values and stamps
its own value only for the registered loopback bridge with the matching service
credential. Tool-bearing direct bridge requests without this metadata are refused;
use the gateway inference endpoint. This header is an internal implementation
boundary, not a client setting.

A pending tool conversation must match that identity and the canonical caller
history, including the selected assistant tool-call message. Parked turns are
scoped per caller (`tools.go` `parkKey`): another caller's call ID matches nothing
and that request replays in its own fresh child, so it can neither resume nor
remove the legitimate parked turn, nor learn that it exists. Changed/truncated
history uses fresh transcript replay without loading the old conversation.
Cache-control markers and equivalent text-block formatting do not change the
history hash. Rotated client keys and distinct dashboard sessions are distinct
principals. Native IDs recycled in another child receive a new client-facing
alias rather than overwriting an existing parked conversation.

Empty cache templates still contain configuration only and can share affinity
across callers; caller identity is never sent in model instructions or input.
Native approval policy remains `never`, and caller tools still execute in the caller.
