# Antigravity subscription via the official Antigravity CLI — design

**Status:** M1 built 2026-10-26 against CLI 1.4.7, proven live end to end on an
eligible personal account (`TestLivePreflight`, `TestLiveTurn`); the eligibility
refusal was measured live on a second, unverified account.
Operation: `agy-bridge-runbook.md`.

## 1. Goal and the hard constraint

Serve a personal Google Antigravity plan (Free / Pro / Ultra) — Gemini, and the
Claude and GPT-OSS models Google resells through it — as an ordinary ezllm
account, with the same constraint as the Claude and Codex bridges: **only the
official CLI talks to the subscription.** ezllm never reads, refreshes or
replays the OAuth token; it spawns `agy`, which does.

## 2. Measured baseline (live, 2026-10-26, CLI 1.4.7)

Host: Linux amd64. Login made with `DBUS_SESSION_BUS_ADDRESS` unset and
`HOME=~/.agy-sub`.

| probe | result |
| --- | --- |
| install | official script, SHA-512 against its manifest; 228 MB glibc ELF at `~/.local/bin/agy`; self-updates in place |
| login storage, no session bus | file `~/.agy-sub/.gemini/antigravity-cli/antigravity-oauth-token` (0600); with a bus it goes to the Secret Service keyring |
| `agy models` | 3.8 s; six models on a personal plan (Gemini 3.8 Flash high/medium/low, Claude Sonnet 4.6, Claude Opus 4.6 Thinking, GPT-OSS 120B) |
| turn on a fresh account | exit 1 in 2.5–4.4 s, one `result` event, `status: ERROR`, `Eligibility check failed …` plus a single-use accounts.google.com link — identical on every model |
| process RSS | ~207 MB per `agy -p` |
| `-p --output-format …` | exit 2: `-p` takes the prompt as its value and swallowed the next flag; `--print=` (empty value, prompt on stdin) is accepted |

Findings that shape the build:

1. **The keyring is the container blocker, and D-Bus decides it.** The same
   login lands in a file only when no session bus is present, so the runbook's
   login command unsets it and the child environment never carries it.
2. **Eligibility is per account, not per model**, and `agy models` does not
   check it. The preflight therefore proves the token, not the plan; the first
   turn proves the plan.
3. **Errors are prose.** No error codes on the wire: `mapError` matches the
   measured eligibility phrase and the documented auth, quota and model
   phrases, defaulting to 502.
4. **The error carries a sign-in continuation URL.** It is withheld from every
   client-facing message and log tail.

## 3. Decisions

1. **Surface: OpenAI Chat Completions** on `127.0.0.1:8792`, an
   `openai-compatible` account (`usage_convention: auto`). ezllm's translation
   layer gives Anthropic and Responses clients the same account.
2. **One headless process per request**:
   `agy --print= --output-format stream-json --input-format stream-json
   --disable-slash-commands --model M`, prompt as one
   `{"event":"user",…}` line on stdin (never argv: `ps`, `ARG_MAX`), stdin
   closed so the session ends after the turn. `text_delta`s of
   `agent_response` steps stream as content; the `result` envelope is
   authoritative for text and usage.
3. **Flattened transcript.** No system-prompt flag, no history replay: system
   messages become an `<instructions>` block and earlier turns a deterministic
   `<turn role=…>` transcript (byte-stable prefix for caching), as in the Codex
   bridge. A lone user message passes through unchanged.
4. **Usage mapping (corrected in v2.0.0).** Native input is cold input,
   separate from cache reads. `prompt_tokens = input_tokens + cache_read_tokens`,
   with reads also reported as `cached_tokens`. Output includes thinking, which
   remains a subset. Native total excludes reads; OpenAI total includes them.
   The original inclusive-input interpretation was contradicted by the resumed
   CLI 1.4.12 probe documented in the conversation-cache design.
5. **Text only in M1.** Client tools, tool messages and images are refused with
   400, not dropped. `agy` has no client-tool channel in headless mode, and its
   stream-json input takes text blocks only.
6. **Lockdown without a tools-off switch.** 1.4.7 cannot disable the agent's own
   tools. The bridge keeps the headless default (approval-needing tools are
   soft-denied), runs each turn in a fresh empty workspace, allowlists the child
   environment, kills any turn whose `init` reports a permission mode other than
   `request-review`/`strict`, and refuses to boot on a `settings.json` that
   loosens the policy. Tool steps are counted and logged.
7. **Model list from the login.** `/v1/models` serves what `agy models`
   printed at boot; an unknown model is refused before a spawn (a refusal that
   would otherwise cost a ~3 s CLI start).
8. **Pinned binary.** compose mounts a copy outside the self-updating path,
   read-only; the login directory is read-write. `/status` reports a release
   `unqualified` until a live proof is recorded for it.
9. **Concurrency 2 by default**, from the measured RSS.

## 4. Measured on the first eligible turns (2026-10-26, CLI 1.4.7)

| probe | result |
| --- | --- |
| `pong` on `gemini-3.8-flash-low` | 4.8–5.9 s wall; 6,750 input tokens, 1 output token — the agent harness is ~6.7k input tokens per turn, none of it cache-read |
| `pong` on `claude-sonnet-4-6` | 4.6 s wall; 4,076 native input tokens plus 3,851 separate cache reads; 15 output tokens |
| 200-word paragraph, Gemini Flash low | 9.5 s wall; 1,323 characters, 238 output tokens |
| streaming | the answer arrives as **one** chunk at the end of the turn, even at 1.3k characters: clients see a single content delta, not token-by-token text |
| two concurrent turns, one `HOME` | both succeeded (4.8 s, 6.4 s); no contention on the CLI's state files |
| agent tool steps on plain chat turns | 0 on every measured turn |
| fresh, untrusted temp workspace | turns run normally; no trust prompt in headless mode |

Consequences: the harness overhead makes a trivial turn cost ~4–7k input
tokens of plan quota, so this account suits interactive chat, not
high-frequency agent traffic; and streaming clients get time-to-first-token
equal to the whole turn.

## Shared transport update — 2026-11-11

Streaming transport now uses `internal/bridgeutil` (v1.8.0); provider protocol,
accounting and process lifecycle remain local.
Claude and Antigravity are migrated; Codex and Copilot are the remaining bridges.
**2026-11-15:** Codex and Copilot moved to `bridgeutil.Stream` in v2.0.0, so all four
bridges now share it.
See [the shared transport design](shared-bridge-transport-design.md) for scope
and per-bridge migration acceptance. Historical decisions above remain as recorded.

## Experimental caller tools — 2026-11-14

> **Superseded (after 2.2.0):** the adapter is now on by default wherever the
> CLI offers `--json-schema`, and `EZLLM_AGY_EXPERIMENTAL_TOOLS` is retired.
> The design below is otherwise unchanged.

The original M1 text-only behavior remains the default. The optional
`EZLLM_AGY_EXPERIMENTAL_TOOLS=on` adapter uses the CLI's `--json-schema` output
mode and JSON-framed caller history. `tools.go` `parseAdaptedRequest` builds
the request-local envelope schema; `toolAdapter.decode` checks completed output
before `server.go` `adaptedChat` exposes OpenAI tool calls or content.
`runner.go` `Run` writes the schema in the private workspace and suppresses
raw deltas for adapted requests. The caller executes all requested tools and
returns their results in its next full-history request.

This preserves one process per request and adds no dependency, ACP/MCP endpoint,
sidecar, process pool or session map. The cost is repeated CLI startup/history
and model-mediated tool selection. No speculative parsing or repair turns:
invalid output returns a retriable 502. The native agent's permissions stay
unchanged; observed native tool steps fail the adapted turn, except the CLI's
`finish` submission for structured output, whose result must still validate. This detects
noncompliance without claiming a tools-off guarantee the CLI does not provide.
Operational bounds and live-proof commands are in `agy-bridge-runbook.md`.

### Initial measurements

On 2026-11-14, the mounted CLI 1.4.12 with `gemini-3.8-flash-low`
passed two consecutive two-turn proofs after the envelope schema was tightened
into mutually exclusive answer/call shapes. Each proof selected a harmless
caller lookup and consumed a fresh caller-supplied result, without reported filesystem or command tools. The two round trips took 17.42 s and 13.20 s. An earlier
permissive schema produced a mixed answer/call envelope on a repeat; the
adapter rejected it rather than exposing a malformed tool call.

The final auto-choice schema also keeps `type: object` and `properties` at its
root, since the CLI derives its structured-output `finish` tool's fields from
them. `finish` is allowed as an output submission, while other observed native
tools fail the adapter turn. With that shape, two consecutive auto-choice
round trips passed in 11.10 s and 9.70 s on the same CLI/model, without reported
filesystem or command tools. This tests selection and result replay with a
synthetic caller lookup, not a real Hermes workspace write.

A Linux amd64 static build with `CGO_ENABLED=0`, `-trimpath` and
`-ldflags='-s -w'` grew from 19,202,208 to 19,243,168 bytes when adding the
Antigravity adapter: 40,960 bytes (40 KiB, 0.213%). Both builds included the
same Codex fixes and version constant. This measures binary size, not runtime
RSS. No runtime-memory delta or other model's compliance has been measured.


## Optional conversation resume — 2026-11-14

The default remains one fresh conversation per request. v2.0.0 optionally
resumes exact caller histories, including complete tool-result groups, while
still exiting the CLI after every request. Only bounded metadata and a private
workspace remain idle. The native input/cache mapping is also corrected. See
[the conversation-cache design](agy-conversation-cache-design.md) for the native
and HTTP evidence, counter semantics, lifecycle bounds and qualification.

## Tool-less agent — 2026-12-09

Measured on CLI 1.5.26. Decision 6 assumed nothing switches the agent's tools
off. A custom agent does: `--agent NAME` loads `.agents/agents/NAME.md` from the
workspace, and its `tools` list is all the native tools the model sees. The
bridge writes one per turn, `ezllm-bridge`, with an empty list and an empty
body. A `--json-schema` turn lists `finish`, because the CLI returns the
structured output through that tool; without it the CLI nags the model three
times and returns no output.

| probe | default agent | `ezllm-bridge` |
| --- | --- | --- |
| "Say ok." on `gemini-4-hydrogen-low` (live) | 9,901 input tokens | 2,528 input tokens |
| tools offered (capture) | 15, with 25,779 characters of schema | `manage_task`; `finish` on schema turns |
| system prompt (capture) | 14,261 characters | 6,675 characters |
| `read_file` on a file in the workspace's parent directory | ran unasked | refused: unknown tool |
| `search_web` | ran unasked, with an extra grounded model call | refused: unknown tool |
| `run_command` | denied; the turn ended with no reply | refused: unknown tool |
| `--json-schema` (live) | structured output | structured output |

The captures are what the CLI sent to a local stand-in for the Gemini API
(`GEMINI_API_KEY` mode, TLS intercepted on loopback); the live rows used the
subscription login. In production the workspace's parent is `/tmp`, which the
other bridges share. `manage_task` only lists or stops background tasks, and no
tool can start one.

A missing agent file fails the turn before any model call (`unknown agent`), and
the bridge kills a turn whose `init` names another agent.

The agent's body is the caller's system text, which the CLI sends inside
`<System Prompt>` tags at the top of the system instructions. With no system text
the body is empty and the CLI adds no such block. The CLI rewrites the body in
one way: every line that starts with `# ` (after trimming) becomes an XML
section, even inside a code fence, and a section with no text disappears. A tab,
a no-break space or a zero-width space after the `#` stops this, so the bridge
puts a no-break space there. The CLI trims the body; HTML comments, `{{...}}`,
`$VAR`, `@path` and CRLF arrive as written, and so did a 414k-character body. A
`---` block at the start of the body stays text and adds no tools. Live, a
system prompt with a `# Rules` heading that said to answer "pong" made
`gemini-4-hydrogen-low` answer "pong" (2,476 input tokens). Two fresh requests
with the same ~9k-token system prompt read nothing from cache (11,470 and 11,474
input tokens): on this path a prompt is cached only within a resumed
conversation.
