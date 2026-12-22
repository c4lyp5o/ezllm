# SECTIONS — the app in parts

ezllm split into sections, so you can check or change one part without reading
the whole repo. Each section lists its code, where to start reading, how to
check it, its docs, and what must not break.

Pick the section that owns your change, read its "Start at" files, and run its
"Check" line while you work. Run `make test-short` (or `make test-quiet` on a
shared box) before you report anything as tested. The rules in
[AGENTS.md](AGENTS.md) apply everywhere. The reading-order tour is
[EXPLORING.md](EXPLORING.md).

A request crosses sections in this order:

```
client → 2 HTTP & auth → 3 dispatch → 4 routing → 6 compression → 5 translation
       → 7 provider / 8 bridge / 9 web provider → 3 stream back → 10 ledger
```

| # | Section | Code |
|---|---------|------|
| 1 | Boot and config | `cmd/ezllm`, `internal/config`, `internal/settings`, `internal/logx` |
| 2 | HTTP surface and auth | `internal/server` (routes, auth, metrics, healthz) |
| 3 | Dispatch, failover and streaming | `internal/server/dispatch.go`, `internal/proxy`, `internal/jsonbody` |
| 4 | Routing and rules | `internal/router`, `internal/rules`, `internal/ratelimit` |
| 5 | Wire translation | `internal/translate`, Gemini surface in `internal/server` |
| 6 | Compression | `internal/compress`, compression files in `internal/server` |
| 7 | Providers, keys and catalogs | `internal/provider`, `internal/registration`, provider admin |
| 8 | Subscription bridges | `internal/{claude,codex,copilot,agy}bridge`, `internal/bridgeutil` |
| 9 | Web providers | `internal/claudeweb`, `internal/geminiweb` |
| 10 | Ledger, usage and prices | `internal/store` ledger files, reports in `internal/server` |
| 11 | Admin configuration | combos, rules, tokens, settings, import/export |
| 12 | Alerts and notifications | bell, push channels, early warnings, update check |
| 13 | Storage and secrets | schema, migrations, crypto, backup, key commands |
| 14 | Extended services | embeddings, images, audio, video, rerank |
| 15 | Dashboard | `web/` |

Go tests are in-package, so the Check lines name packages. `internal/server`
holds sections 2, 3, 5, 6, 11, 12 and 14 and takes about two minutes. Narrow
it with `-run` when you can.

---

## 1. Boot and config

What it does: reads `config.yaml` and `EZLLM_*` variables, opens the store,
wires the resolver, proxy, bridges and background jobs, and starts the server.
Instance settings edited in the dashboard live in `internal/settings`.

- **Start at:** `cmd/ezllm/main.go` `run`, `internal/config/config.go`,
  `internal/settings/settings.go`.
- **Also:** `cmd/ezllm/keycmds.go` (`rotate-master-key`, `token create`),
  `internal/logx` (stdout logger, first-boot banner), `internal/tzloc`.
- **Check:** `go test -short ./cmd/ezllm/ ./internal/config/ ./internal/settings/ ./internal/logx/`
- **Docs:** [docs/environment.md](docs/environment.md),
  [docs/settings-runbook.md](docs/settings-runbook.md),
  [docs/design/logging-design.md](docs/design/logging-design.md).
- **Must not break:** binds loopback unless `EZLLM_ADDR` says otherwise. Logs
  go to stdout only. A retired variable fails the boot with a clear message
  rather than being silently ignored.

## 2. HTTP surface and auth

What it does: registers every route, gates each by role, serves the embedded
dashboard, `/healthz` and `/metrics`.

- **Start at:** `internal/server/server.go` `routes` (the full route table),
  `inferAuthed`, `admin`.
- **Also:** `dashboard_auth.go`, `settings_sessions.go`, `admission.go`,
  `cors.go`, `clientip.go`, `vscode_auth.go`, `bridge_auth.go`, `metrics.go`,
  `spa.go`, `version.go`, `ezclient.go` (the ez apps' handshake, model cards
  and call ids).
- **Check:** `go test -short -run 'Health|Role|Auth|Metrics|CORS' ./internal/server/`
- **Docs:** [docs/API.md](docs/API.md), [docs/metrics.md](docs/metrics.md),
  [docs/ez-apps.md](docs/ez-apps.md).
- **Must not break:** `/healthz` returns exactly `status` and `version`
  (`TestHealthIsPublic`). One role opens one surface: a new route picks exactly
  one gate (`roles_test.go` `TestInferenceNeedsTheInferRole`). Nothing renders
  before the dashboard is unlocked. Errors are OpenAI-shaped.

## 3. Dispatch, failover and streaming

What it does: reads the body once, asks the router for candidate hops, tries
them in order until one commits, streams the answer back byte-exact, and hands
the outcome to the ledger.

- **Start at:** `internal/server/dispatch.go` `finishDispatch` and
  `streamOutcomeLabel`. Then `internal/proxy/proxy.go`
  `Dispatcher.ForwardCandidates`, `attempt` (try a hop, nothing written yet)
  and `commit` (write to the client).
- **Also:** `proxy/stream.go` `streamCopyTap` (SSE copy and usage tap),
  `proxy/classify.go` (which failures move to the next hop),
  `proxy/hop_health.go`, `proxy/body.go`, `proxy/headers.go`, `proxy/request_id.go`,
  `proxy/reasoning.go`, `internal/server/shape.go`, `canon.go`,
  `readbody.go`, `internal/jsonbody`.
- **Check:** `go test -short ./internal/proxy/ ./internal/jsonbody/` and
  `go test -short -run 'Dispatch|Stream|Failover|Outcome' ./internal/server/`
- **Docs:** [docs/design/hop-health-design.md](docs/design/hop-health-design.md),
  [docs/design/single-parse-dispatch-design.md](docs/design/single-parse-dispatch-design.md).
- **Must not break:** failover happens only before the first byte reaches the
  client. A plain 4xx goes straight back to the client and is not retried
  (the exceptions are listed in EXPLORING.md §5). Streams flush as they arrive
  and are never buffered whole. Unknown request fields pass through. A caller
  hanging up is never the hop's fault, and a hang-up after the terminal event
  is a completed stream.

## 4. Routing and rules

What it does: turns a requested model (a combo name or `namespace/model`) into
ordered routes. It applies the strategy, pins, parks, per-model rules (token
caps, allowed hours) and key rotation across an account's keys.

- **Start at:** `internal/router/router.go` `Resolver.ResolveCandidates`, then
  `internal/router/keys.go` `expandKeys` and `internal/rules/engine.go`
  `Engine.Eligible`.
- **Also:** `internal/router/explain.go` (route explain dry run),
  `internal/rules/rules.go` (windows), `internal/ratelimit`.
- **Check:** `go test -short ./internal/router/ ./internal/rules/ ./internal/ratelimit/`
- **Docs:** [docs/design/rules-engine-design.md](docs/design/rules-engine-design.md).
- **Must not break:** no default account: a bare model id that is not a combo is
  a 404 with hints. A rules refusal is a 429 that names its reason once. A dry
  run (route explain) moves no cursor or key turn.

## 5. Wire translation

What it does: lets a client speak one wire (chat, Anthropic messages,
Responses, Gemini) to a model that serves another, when a probe proved the
target wire. The Gemini surface converts to chat and runs the normal path.

- **Start at:** `internal/translate/universal.go` `RequestUniversal` and
  `ResponseUniversal`, `eligibility.go` `Eligible`, `stream_codec.go`
  `NewStreamReader`.
- **Also:** the per-wire codecs `codec_chat.go`, `codec_messages.go`,
  `codec_responses.go`. The Gemini surface is `internal/server/gemini.go` and
  `gemini_convert.go` `geminiToChat`. Token counting is
  `internal/server/count_tokens.go`.
- **Check:** `go test -short ./internal/translate/` and
  `go test -short -run 'Gemini|CountTokens' ./internal/server/`
- **Docs:** [docs/translation-runbook.md](docs/translation-runbook.md),
  [docs/design/translation-design.md](docs/design/translation-design.md),
  [docs/design/universal-wire-design.md](docs/design/universal-wire-design.md),
  [docs/design/responses-wire-design.md](docs/design/responses-wire-design.md).
- **Must not break:** a conversation is never truncated to fit. A translated
  stream that ends without its terminal event is recorded as truncated. Tool
  call ids survive both directions.

## 6. Compression

What it does: optional staged engines that shrink a request before it goes
upstream, chosen by a compression profile (per key or per combo).

- **Start at:** `internal/compress/compress.go` `ApplyWithSession`, then the
  stage files (`session_dedup`, `rtk`, `headroom`, `lite`, `caveman`, `ansi`,
  `fold`, `jsonmin`, `tool_ref`, `blobs`).
- **Also:** `internal/server/compression.go`, `compression_admin.go`,
  `compression_preview.go`.
- **Check:** `go test -short ./internal/compress/` and
  `go test -short -run Compression ./internal/server/`
- **Docs:** [docs/design/compression-design.md](docs/design/compression-design.md).
- **Must not break:** off unless a profile turns it on. Applied savings are
  recorded only when the compressed body was actually sent. Compression never
  mutates the shared parsed body.

## 7. Providers, keys and catalogs

What it does: provider kinds and presets, upstream URLs, model catalog sync,
wire probes, quota oracles, and testing a new key.

- **Start at:** `internal/provider/provider.go` (`ParseKind`, `UpstreamURL`),
  `probe.go`, `quota.go`. Key testing is in `internal/registration`.
- **Also:** `internal/server/admin_accounts.go`, `admin_models.go`,
  `model_refresh.go`, `combo_autoprobe.go`. On the store side:
  `internal/store/catalog.go`, `catalog_snapshot.go`, `autofree.go`.
- **Check:** `go test -short ./internal/provider/ ./internal/registration/`
- **Docs:** [docs/design/quota-oracles-design.md](docs/design/quota-oracles-design.md),
  [docs/design/usage-convention-design.md](docs/design/usage-convention-design.md).
- **Must not break:** a key is never logged, not even a hint beyond its stored
  `key_hint`. A probe that proves a wire is the only thing that enables
  translation to it.

## 8. Subscription bridges

What it does: serves a Claude, ChatGPT, Copilot or Antigravity subscription as
an ordinary provider, by driving the vendor's CLI on loopback.

- **Start at:** `internal/bridgeutil` (`NewSlots` admission gate, `KillGroup`,
  `NewStream`), then the bridge you care about: `internal/claudebridge`,
  `internal/codexbridge`, `internal/copilotbridge` or `internal/agybridge`.
- **Also:** `internal/server/bridges.go`, `internal/provider/copilotbridge.go`,
  `scripts/bridge_update.py` (CLI auto-update).
- **Check:** `go test -short ./internal/bridgeutil/` plus the bridge's own
  package, for example `go test -short ./internal/codexbridge/`
- **Docs:** [docs/bridges/](docs/bridges), the four `docs/*-bridge-runbook.md`,
  [docs/bridge-update-runbook.md](docs/bridge-update-runbook.md),
  [docs/design/shared-bridge-transport-design.md](docs/design/shared-bridge-transport-design.md).
- **Must not break:** bridges listen on loopback only. A cancelled turn kills
  the CLI's whole process group. The CLI runs without permission to use its
  own agent tools against the host.

## 9. Web providers

What it does: serves claude.ai and gemini.google.com sessions (cookie based)
as providers.

- **Start at:** `internal/claudeweb`, `internal/geminiweb`.
- **Also:** `internal/server/claudeweb_bridge.go`, `geminiweb_bridge.go`,
  `web_bridge_format.go`; `internal/provider/claudeweb.go`, `geminiweb.go`.
- **Check:** `go test -short ./internal/claudeweb/ ./internal/geminiweb/`
- **Docs:** [docs/claude-web-runbook.md](docs/claude-web-runbook.md),
  [docs/gemini-web-runbook.md](docs/gemini-web-runbook.md).
- **Must not break:** a cookie is a secret like a key: encrypted at rest and
  never logged.

## 10. Ledger, usage and prices

What it does: records every call (tokens, cache, cost inputs, outcome) without
slowing the response, and answers the reports, price history and spend caps.

- **Start at:** `internal/store/ledger.go` `DB.RecordCall` (async batch
  writer), then `UsageReport`.
- **Also:** `store/retention.go` `RollUpLedger` (old calls into daily totals),
  `store/hophealth.go`, `store/turns.go`, `store/events.go`,
  `store/meter_recovery.go`, `store/prices.go`, `store/client_budget.go`,
  `store/ezclient.go` (a key's call and session cost);
  `internal/server/requests.go`, `reportcache.go`, `prices.go`,
  `prices_refresh.go`, `spend_cap.go`, `turns.go`; `proxy/source_usage.go`.
- **Check:** `go test -short ./internal/store/` and
  `go test -short -run 'Ledger|Usage|Price|Spend' ./internal/server/`
- **Docs:** [docs/pricing-runbook.md](docs/pricing-runbook.md),
  [docs/API.md](docs/API.md).
- **Must not break:** a ledger write never blocks the token stream. Usage is
  normalised the same way for every provider. The ledger never stores a
  prompt or body.

## 11. Admin configuration

What it does: the admin API behind the dashboard: accounts, combos, model
rules, client tokens, settings, configuration export and import.

- **Start at:** `internal/server/admin.go` and the `admin_*.go` file for your
  area (`admin_combos.go`, `admin_rules.go`, `admin_tokens.go`,
  `admin_accounts.go`). Each has a matching `internal/store/admin_*.go`.
- **Also:** `internal/server/import.go` `handleImport` (with a dry run),
  `internal/store/admin_export.go`, `internal/server/settings.go`,
  `settings_jobs.go`, `internal/store/settings.go`.
- **Check:** `go test -short -run 'Admin|Combo|Rule|Token|Import|Export|Settings' ./internal/server/`
- **Docs:** [docs/API.md](docs/API.md),
  [docs/settings-runbook.md](docs/settings-runbook.md).
- **Must not break:** an update leaves out-of-request fields as they were
  (`UpdateAccount` keeps what the PATCH omits). Import never carries secrets
  and creates new accounts turned off.

## 12. Alerts and notifications

What it does: the dashboard bell, push channels (ntfy, Discord, Telegram,
webhook), early warnings (quota, balance, cookie expiry) and the daily release
check.

- **Start at:** `internal/server/notifications.go`, `alerts.go`
  `quotaAlerts`, `push.go`.
- **Also:** `hopalert.go`, `update_check.go`, `background.go`;
  `internal/notify`; `internal/store/notifications.go`,
  `notification_channels.go`.
- **Check:** `go test -short ./internal/notify/` and
  `go test -short -run 'Alert|Notif|Push|Update' ./internal/server/`
- **Docs:** [docs/settings-runbook.md](docs/settings-runbook.md).
- **Must not break:** each warning is said once per its dedup key. A channel's
  secret is encrypted and redacted in every response.

## 13. Storage and secrets

What it does: the SQLite schema and its migrations, field encryption under the
master key, online backups and master-key rotation.

- **Start at:** `internal/store/schema.sql`, `internal/store/store.go`
  `migrate`, `internal/store/crypto.go`.
- **Also:** `internal/store/rotate.go` `RotateMasterKey`,
  `internal/store/backup.go`, `internal/backup`, `scripts/backup_sqlite.py`,
  `cmd/m2verify`.
- **Check:** `go test -short ./internal/store/ ./internal/backup/`
- **Docs:** [docs/recovery-runbook.md](docs/recovery-runbook.md),
  [docs/master-key-runbook.md](docs/master-key-runbook.md),
  [docs/upgrading.md](docs/upgrading.md).
- **Must not break:** a schema change bumps `schema_version` through a
  migration and updates docs/API.md. Every secret column is in
  `secretColumns` (`rotate.go`), or rotation leaves it unreadable.

## 14. Extended services

What it does: the non-chat endpoints (embeddings, images, audio, moderation,
rerank, video, music), their bindings to providers and the Services page's
try-it calls.

- **Start at:** the `/v1/embeddings` … `/v1/music/generations` lines in
  `internal/server/server.go` `routes` (they share the inference path), then
  `internal/server/services.go`.
- **Also:** `internal/store/services.go`, `internal/proxy/gemini_audio.go`,
  `proxy/proxy.go` `streamBinary` (binary answers).
- **Check:** `go test -short -run 'Service' ./internal/server/`
- **Docs:** [docs/design/services-design.md](docs/design/services-design.md).
- **Must not break:** binary answers pass through as they arrive.

## 15. Dashboard

What it does: the React + Vite operator dashboard, built into `web/dist/` and
embedded in the binary.

- **Start at:** `web/src/App.tsx` (routes and layout), then the page in
  `web/src/pages/`. Shared parts are in `web/src/components/` (`ui.tsx` holds
  the base styles). Helpers are in `web/src/utils/` (`words.ts` is the plain
  words glossary).
- **Pages and their browser checks** (in `web/tests/`, driven by `mockdash.mjs`):

  | Page | File | Checks |
  |------|------|--------|
  | Get started | `Start.tsx` | `verify-first-run`, `verify-start-subs` |
  | Dashboard | `Dashboard.tsx` | `verify-dashboard-qol`, `verify-ledger-health` |
  | Requests | `Requests.tsx` | `verify-analytics-qol`, `verify-analytics-order`, `verify-request-ids` |
  | Stats, Economics | `Stats.tsx`, `Economics.tsx` | `verify-stats`, `verify-ranges`, `verify-pricing-save` |
  | Providers | `Providers.tsx` | `verify-providers-qol`, `verify-quota-groups`, `verify-preset-labels`, `verify-bridges` |
  | Combos | `Combos.tsx` | `verify-combos-qol` |
  | Rules | `Rules.tsx` | `verify-rules-qol`, `verify-rules-partial` |
  | Compression | `Compression.tsx` | `verify-compression-qol` |
  | Connect | `Connect.tsx` | `verify-connect-qol`, `verify-policy-expiry` |
  | Chat | `Chat.tsx` | `verify-chat-qol`, `verify-chat-stream-errors` |
  | Services | `Services.tsx` | `verify-services-qol` |
  | Neighbourhood | `Neighbourhood.tsx` | `verify-neighbourhood`, `verify-neighbourhood-qol`, `verify-railway` |
  | Settings | `Settings.tsx` | `verify-settings`, `verify-settings-qol`, `verify-push-channels`, `verify-update` |
  | Whole app | `App.tsx` | `verify-frontend-p1`…`p3`, `verify-plain-words`, `verify-more`, `verify-theme`, `verify-review-fixes` |

- **Check:** `cd web && npm run build`, then `node tests/verify-<name>.mjs` for
  the page you touched. CI runs the full list (`.github/workflows/test.yml`).
- **Docs:** [docs/glossary.md](docs/glossary.md),
  [docs/design/neighbourhood-design.md](docs/design/neighbourhood-design.md).
- **Must not break:** commit `web/dist/` after `npm run build`, or the binary
  ships stale UI. Numbers are never abbreviated; money shows two decimals.
