# yardmaster

![yardmaster](docs/banner.png)
[![CI](https://github.com/bacnh85/yardmaster/actions/workflows/docker.yml/badge.svg)](https://github.com/bacnh85/yardmaster/actions/workflows/docker.yml)
[![Docker](https://img.shields.io/badge/docker-ghcr.io%2Fbacnh85%2Fyardmaster-115E59)](https://ghcr.io/bacnh85/yardmaster)

![Usage dashboard](docs/dashboard-usage.png)

**yardmaster** is a self-hosted LLM proxy for CLI coding agents: one API URL
and one key for all your agents, one config entry per upstream provider. Go,
single static binary, embedded dashboard.

It replaces OmniRoute / CLIProxyAPI / 9router with something minimal: no MITM,
no token compression, no OAuth monolith — just fast streaming routing, honest
stats, and isolated auth adapters.

**Why build another proxy?** Existing routers either sit as MITM appliances,
retry blindly across providers, or lock you into their own account model.
yardmaster's design goals are different:

- **Your keys, your config, one YAML file.** Nothing phones home; the dashboard
  and DB live on your machine.
- **Streaming is the product.** Coding agents are long SSE sessions — the
  proxy must be byte-faithful and add ~0 ms TTFT, or it is broken by design.
- **Subscriptions are first-class.** Z.ai GLM Coding, Claude Code, Codex,
  OpenCode Go — pool them behind one OpenAI/Anthropic-compatible endpoint with
  quota visibility, instead of juggling per-CLI logins.
- **Honest stats.** Every request logged to SQLite with TTFT, cache reuse, and
  real cost accounting — not vanity counters.

## Features

- **Streaming-first**: byte-exact SSE passthrough when wires match; flush per
  chunk; client disconnect cancels the upstream call. Bench: **TTFT overhead
  p95 ≤ 1 ms** at 200–500 concurrent streams × 300 tok/s, zero stalls
  (`yardmaster bench`).
- **Wire surface**: `POST /v1/chat/completions` (OpenAI), `POST /v1/messages`
  (Anthropic), `POST /v1/responses` (OpenAI Responses — pi/codex clients), and
  `POST /v1beta/models/{model}:generateContent` (Gemini-native — streaming via
  the `:streamGenerateContent?alt=sse` variant; auth accepts `x-goog-api-key`)
  in; OpenAI, Anthropic, Responses, or Gemini wire per upstream (same-wire
  requests are byte-exact passthrough; a Gemini upstream needs a static API
  key today — `x-goog-api-key`; the `gemini-cli` OAuth kind is a refresh-only
  default, its Code Assist endpoint is a different API shape). Full
  translation (tool calls, thinking/reasoning, usage) between all four wires.
  `POST
  /v1/messages/count_tokens` counts against the first same-wire anthropic
  upstream for an exact number (chars/4 estimate as the fallback when no
  anthropic upstream serves the model). `GET /v1/models` lists the enriched
  catalog.
- **Ordered failover**: model → provider chain; any upstream >=400 falls
  through to the next provider/key; the last real upstream error is surfaced.
  Every response carries `X-Yardmaster-Provider/Model/Key/Attempts` (cost +
  cache-read on non-streaming), so failover is observable from the client.
- **Combos**: one virtual model id pooling models across providers —
  `combo/deepseek-v4.1-flash` fans out over OpenCode Go, Command Code, the
  DeepSeek API (per-member upstream ids with the combo model optional, pin
  specific keys/accounts or leave all on auto), with priority or weighted-rr
  dispatch over the existing failover/cooldown machinery. Decision models
  pool too: a combo with `type: decision` (e.g. Jev across TypeSafe,
  OpenRouter, Command Code) advertises on `/v1/systemone/models` — see
  [docs/classifier.md](docs/classifier.md). Routing analytics (which member
  served what, failover rate, cost split) in the dashboard Combos tab, kept
  current on a 10s poll.
- **Per-provider outbound proxy**: `proxy_url: socks5://…` (also http/https)
  on any provider routes that provider's upstream dispatch through the proxy —
  oauth refresh, quota windows, and catalog fetches stay direct. Built lazily
  per provider, so config reload swaps proxies without a restart.
- **Z.ai GLM Coding Plan support** (`session`-style providers, see config):
  Anthropic wire, `cache_control` injection (cache reads ≈ 0.1x input — the
  subscription multiplier), fast mode, adaptive thinking, and a per-key
  dispatch throttle that dodges the 429/1302 request-rate limit.
- **OpenCode Go support**: `session: opencode` providers send the required
  `x-opencode-session`/`x-opencode-client` headers (stable per key; a client
  header is forwarded when present), bill the Go subscription at
  `https://opencode.ai/zen/go/v1`, and report live rolling-5h/weekly/monthly
  usage windows in the Quota tab.
- **DeepSeek API support**: all three wires from one key (chat / Anthropic at
  `…/anthropic` / Responses), models `deepseek-flash` (vision) + `deepseek-v4-pro`,
  1M context, cache-hit tokens priced at the cache rate, and the prepaid balance
  in the Quota tab.
- **Provider presets, model catalog & playground**: the dashboard's
  Providers tab ships one-click presets (OpenCode Go, DeepSeek, Z.AI,
  Command Code), pulls each provider's live model catalog (`/models` +
  models.dev enrichment: pricing, context, reasoning/tools, wire family) into
  a checklist, manages multiple API keys ("connections") per provider, and has
  a playground that fires a one-shot test request through the real dispatch
  path on any wire.

  ![Providers dashboard](docs/dashboard-providers.png)
- **Inbound keys & hardening**: per-key RPM limits answer **429 + Retry-After**
  (agents retry instead of treating the limit as a bad-key 401); per-key
  `monthly_usd` spend caps answer 429 `budget_exceeded` when month-to-date
  spend hits the cap (spend read through a 60s cache; `count_tokens` stays
  usable for context trimming); the admin keys API carries
  `monthly_usd`/`month_spent`/`month_limit_pct`; the
  admin login bans an IP for 30 min after 5 consecutive failures; provider
  cooldowns persist across restarts via SQLite.
- **Stats**: SQLite request log (async batched), per-model/provider/key
  breakdowns, TTFT p50/p95, cache hit rate, cost accounting (config-editable
  per-model prices; built-in estimates), live SSE feed, embedded dashboard
  with a dedicated Cache tab (hit rate, token reuse, est. cost saved).

## Quick start

```bash
cp config.example.yaml config.yaml   # fill in provider keys
go build -o yardmaster ./cmd/yardmaster
./yardmaster run -c config.yaml    # http://127.0.0.1:8787
./yardmaster key add my-laptop     # prints a key snippet for config.yaml
```

Dashboard: `http://127.0.0.1:8787/` (admin password from config).
Hot reload: edit `config.yaml` → `SIGHUP` or `POST /admin/api/reload`.

## Docker

```bash
cp config.example.yaml config.yaml   # fill in provider keys
docker compose up -d                 # http://127.0.0.1:8787
```

`docker-compose.yml` mounts `./config.yaml` (read-only) into the container;
state (SQLite DB + WAL) lives in the `yardmaster-data` named volume, owned by
the container's uid 1000 — no host chown needed. Backup:
`docker run --rm -v yardmaster-data:/src -v $PWD:/backup alpine tar czf /backup/yardmaster-data.tgz -C /src .`
Pin a release instead of `latest` with `image: ghcr.io/bacnh85/yardmaster:0.1.0`.
CLI subcommands run without the server:

```bash
docker compose run --rm --entrypoint yardmaster yardmaster key add my-laptop
docker compose run --rm --entrypoint yardmaster yardmaster version
```

Images are published to GHCR (`ghcr.io/bacnh85/yardmaster`) by GitHub Actions
on every push to `main` and every `v*` tag, for `linux/amd64` + `linux/arm64`.

## SSO (Pocket ID / OIDC)

The admin dashboard supports OpenID Connect (OIDC) SSO alongside (or instead of)
`admin_password`. Agent API keys (`/v1/*`) are unaffected.

1. **Create an OIDC Client in Pocket ID** (or any standard OIDC provider):
   - **Callback URL**: `https://<your-yardmaster-host>/admin/auth/callback`
     (or `http://localhost:8787/admin/auth/callback` locally).
   - **PKCE**: enabled (Yardmaster always sends S256 PKCE). You can configure a
     **Public Client** (no `client_secret`) or a confidential client.
   - **Allowed User Groups** (Pocket ID): optionally restrict who can sign in.

2. **Configure in `config.yaml` or the Settings tab**:
   ```yaml
   sso:
     enabled: true
     provider_name: "Pocket ID"
     issuer_url: "https://id.example.com"
     client_id: "your-client-id"
     # client_secret: "..." # optional for public PKCE clients, or set YARDMASTER_SSO_CLIENT_SECRET
     # allowed_emails: ["you@example.com"]
     # allowed_groups: ["admins"]
     # auto_redirect: false
     # disable_password_login: false
   ```
   If neither `allowed_emails` nor `allowed_groups` is set, any user
   authenticated by the IdP is granted admin access. `allowed_emails` requires
   `email_verified: true` from the provider. When both `allowed_emails` and
   `allowed_groups` are set, matching either email or group grants access.

3. **Reverse proxy & break-glass recovery**:
   - Behind a reverse proxy terminating TLS, either set `redirect_url`
     explicitly (recommended) or enable `trust_proxy: true` so Yardmaster
     honors `X-Forwarded-Proto` and `X-Forwarded-Host`.
   - Test SSO in a private window before enabling `disable_password_login`. To
     regain local password access later, set `disable_password_login: false`
     and a non-empty `admin_password` in `config.yaml`, then send `SIGHUP` (or
     restart).

## Provider config

```yaml
providers:
  - name: zai
    base_url: https://api.z.ai/api/anthropic
    wire: anthropic
    auth: { type: static, keys: ["..."] }
    models: [glm-5.3, glm-5.3-flash]
    dispatch_interval_ms: 1000   # per-key spacing (Z.ai 429/1302)
    adaptive_thinking: true      # thinking adaptive + output_config.effort
    inject_cache_control: true   # ephemeral markers on system/tools/last msg
    extra_headers: { anthropic-beta: "fast-mode-2026-02-01" }
    body_overrides: { speed: fast }
    zcode_signing: true          # ZCode desktop parity (Client-Signing V4, fail-open)

  # start-plan (free trial tokens) — combo zai-start (p1) → zai (p2) spends the
  # expiring bucket first; 401/402/403 on the dead jwt auto-fallback to the
  # coding plan. Login via the dashboard preset's "log in with Z.ai" button.
  - name: zai-start
    base_url: https://zcode.z.ai/api/v1/zcode-plan/anthropic
    wire: anthropic
    auth: { type: static, keys: ["<plan-jwt>"] }
    start_plan: true
    models: [glm-5.3-flash, glm-5.3]

routes:
  - match: "glm-*"
    chain: [zai]
  - match: "deepseek-v4-flash"
    chain: [opencode-go, deepseek]   # subscription first, platform fallback
  - match: "deepseek*"
    chain: [deepseek, openrouter]
    strategy: weighted-rr            # spread across mirrors (default: priority)
    weights: [3, 1]                  # index-aligned with chain

# per-provider key handling:
#   rotation: round_robin  — rotate the starting key/account each request
#   (default first = config order)
# cooldowns are automatic: 429 cools provider+key for Retry-After (default
# 30s); 3×5xx in 60s cools 30s. See docs/routing.md for the full model.

keys:
  - { key: "ar-...", name: pi-laptop, allow: ["*"], rpm: 0, monthly_usd: 20 }
```

## Routing

Routes match models (exact or `prefix*`) to an ordered provider chain — first
match wins, failover walks the chain on retryable errors. A global default
(`routing.strategy` / `routing.rotation`) is inherited by every route and
provider; per-route `strategy:`/`weights:` and per-provider `rotation:`
override it. Cooldowns after 429/5xx are automatic and survive restarts
(persisted to SQLite). Providers with `skip_when_exhausted: true` are routed
around while their billing windows report exhausted — skipped like cooling
targets without burning an upstream attempt, except when *every* target in the
chain is exhausted: stale quota data never hard-blocks availability, so the
first skipped target is attempted anyway (fail-open).

**Session affinity** (opt-in) pins a coding-agent session to the
provider+connection that served its first request so upstream prompt caches
hit:

```yaml
routing:
  affinity:
    enabled: true
    ttl_s: 3600          # binding lifetime; 0 = default (3600)
    header: x-session-id # session header; "" = default
```

The session id comes from the first non-empty of: the configured header, the
opencode session header, anthropic `metadata.user_id` (Claude Code), or the
openai `user` body field. Pinned sessions ride the same key (rotation keeps
working for everyone else); a failed pinned connection re-binds to whoever
serves instead. Pins are held in memory per process and keyed by connection
**label** — run one instance (or an LB that sticks sessions to one instance)
or the feature has no effect, and reordering a provider's keys reinterprets
positional "Key N" pins (one cold cache, then stable; set explicit
`key_labels` to keep identity stable across reorders). The pin tracks the
session, not each model the session uses: an agent alternating models
(e.g. a main model + a background one) flip-flops between chains and gains
little from affinity. Disabled (default) changes nothing — and it compounds with
`inject_cache_control`, which pays `cache_write` to make those reads cheap
only when the session actually lands on the same connection. See
[docs/routing.md](docs/routing.md) for the research behind these choices.

## OpenAI: API key vs ChatGPT subscription

Two separate first-class providers, matching the way the credentials actually
work. They keep distinct prefixes so one route chain can be subscription-first
with an API-key fallback:

| provider | preset / prefix | auth | upstream |
|---|---|---|---|
| **OpenAI API** | `openai` / `oa` | platform API key (`sk-…`) | `https://api.openai.com/v1/responses` |
| **OpenAI Codex** | `openai-codex` / `ocx` | ChatGPT Plus/Pro sign-in | `https://chatgpt.com/backend-api/codex/responses` |

**OpenAI API key** — Dashboard → Providers → *OpenAI API (OA)* → `+ add`, paste
the key from platform.openai.com. Billed per token; the preset curates
chat/Responses models so embeddings/audio ids are never exposed by accident.

**OpenAI Codex (ChatGPT subscription)** — Dashboard → Providers → *OpenAI Codex
(OCX)* → `+ add`, type an account label, then **Sign in with ChatGPT**:

1. the dashboard asks the server for a device code and shows
   `https://auth.openai.com/codex/device` plus a short user code;
2. you approve it in any browser (phone, another machine — nothing needs to
   reach this host);
3. the server polls, exchanges the authorization code, and writes the account
   into `openai-codex` with its tokens in the `oauth_tokens` table. The browser
   never receives a token.

Repeat with a second label to pool multiple ChatGPT accounts (rotation,
cooldown, failover, disable and remove all work per account). The CLI import
path still works as a manual fallback:

```bash
yardmaster oauth import codex    # ~/.codex/auth.json → kind: codex
```

Subscription-first with an API-key fallback, in one route:

```yaml
routes:
  - match: "gpt-*"
    chain: [openai-codex, openai]   # ChatGPT plan first, then pay-as-you-go
```

Codex traffic is priced at **0** in request accounting (the plan already paid
for those tokens); catalog prices stay on the model rows for reference. Native
Responses clients keep their `include`, `reasoning`, `prompt_cache_key` and
encrypted reasoning items verbatim; translated chat/Anthropic requests pick up
Codex's `include: ["reasoning.encrypted_content"]`, `reasoning: {effort,
summary: "auto"}` and a stable `prompt_cache_key` so consecutive turns hit the
same upstream prompt cache.

## OAuth subscription upstreams

Providers backed by a **CLI subscription login** instead of an API key. Codex
and Z.ai start-plan sign in from the dashboard (above); every kind can also be
seeded by importing the CLI's local credentials and pasting the printed YAML
into a provider's `auth:` block:

```bash
yardmaster oauth import claude-code   # ~/.claude/.credentials.json → kind: claude-code
yardmaster oauth import codex         # ~/.codex/auth.json             → kind: codex
yardmaster oauth import opencode      # opencode auth store            → kind: opencode
yardmaster oauth import qwen --refresh-token ...   # token from the qwen CLI login
yardmaster oauth import copilot --token ...        # GitHub access token (read:user)
```

```yaml
providers:
  - name: claude-sub
    base_url: https://api.anthropic.com        # OAuth bearer on the anthropic wire
    wire: anthropic
    auth:
      type: oauth
      oauth_accounts:
        - name: claude-main
          kind: claude-code
          refresh_token: ...
    models: [claude-sonnet-5, claude-opus-5]

  - name: codex-sub
    base_url: https://chatgpt.com/backend-api/codex   # responses wire + account-id header
    wire: responses                                   # translated to openai/anthropic clients
    auth:
      type: oauth
      oauth_accounts:
        - name: codex-main
          kind: codex
          refresh_token: ...
          account_id: ...
    models: [gpt-5.5]

routes:
  - match: "claude-*"
    chain: [claude-sub, zen-claude, cmdcode-claude]   # subscription first, API-key fallback
```

How it works:

- **Pool**: tokens refresh single-flight per account, pre-refreshed before
  expiry, and rotated refresh tokens persist to SQLite (`oauth_tokens`, chmod
  600 DB). Config `access_token`/`expires_at` are only seeds.
- **Cooldown & rotation**: upstream 429/403 quota errors cool an account down
  (exponential, max 10 min); the failover loop skips cooled accounts and tries
  the next account/provider. 401 forces a re-refresh.
- **Adapters are config, not code**: `kind` picks baked-in endpoints/client-ids
  for `claude-code`, `codex` and `qwen`; any other account sets `token_endpoint`
  + `client_id` directly (opencode's endpoints aren't publicly documented yet).
- **codex** refreshes with OpenAI's form-encoded grant; rotated tokens persist
  like every other kind. Dashboard accounts can be enabled/disabled and removed
  individually — removal also deletes the `oauth_tokens` row and prunes the live
  pool entry, so a deleted account cannot keep dispatching until a restart.
- **qwen**: standard OAuth refresh (form-encoded grant) against Qwen Code's
  token endpoint; rotated refresh tokens persist like the other kinds. The
  token response's `resource_url` is ignored — point the provider `base_url`
  where you actually call (e.g. DashScope's compatible mode).
- **copilot**: `refresh_token` holds the long-lived GitHub access token — the
  pool never refreshes this kind. Each dispatch exchanges it (single-flight
  per account, 5-min expiry margin) for a short-lived Copilot token at
  api.github.com and speaks with the Copilot Chat plugin's identity headers;
  a failed exchange fails just that target (failover proceeds).
- Dashboard → Providers shows each account's state (seed / ok / cooldown /
  error).

> ToS note: wrapping CLI subscriptions violates some providers' terms. Internal
> use only.

## Per-CLI setup (all against `http://127.0.0.1:8787`, key `ar-...`)

| CLI | Config |
|---|---|
| **pi** | OpenAI-compatible provider: `base_url: http://127.0.0.1:8787/v1` |
| **Claude Code** | `ANTHROPIC_BASE_URL=http://127.0.0.1:8787 ANTHROPIC_AUTH_TOKEN=ar-...` |
| **Codex** | `~/.codex/config.toml` → `model_providers.ar` with `base_url = "http://127.0.0.1:8787/v1"`, `wire_api = "chat"` |
| **opencode** | provider with OpenAI-compatible base URL `http://127.0.0.1:8787/v1` |
| **Gemini CLI** | `GEMINI_API_KEY=ar-...` + `GOOGLE_GEMINI_BASE_URL=http://127.0.0.1:8787/v1beta` (the CLI appends `/models/{model}:…` itself) |
| **Cline / Cursor** | OpenAI-compatible base URL + key |

## Benchmarks

`yardmaster bench -conns 500` — synthetic SSE upstream, N concurrent
streams, measures proxied-vs-direct TTFT:

```
streams=500  wall=2.684s  total-chunks=151500
TTFT direct   p50=3.0ms p95=5.0ms max=7.0ms
TTFT proxied  p50=3.0ms p95=5.0ms max=8.0ms
overhead      p50=0.0ms p95=0.0ms
stalls        0
phase-0 gate (overhead p95 < 5ms, 0 stalls): PASS
```

Real-provider spot checks through the router (2026-09-16): glm-5.3 via Z.ai
Anthropic passthrough ≈143 tok/s; deepseek-v4-flash via OpenCode Go ≈56–80
tok/s × 3 concurrent streams; glm-5.3-flash ≈36–41 tok/s (thinking included).

## Development

```bash
go test ./...                # Go test suite
cd web && npm ci && npx vitest run   # dashboard tests (React + Vite)
go build -o yardmaster ./cmd/yardmaster
```

The dashboard is embedded via `go:embed` — run `cd web && npx vite build`,
then rebuild the binary to see dashboard changes. UI follows the token system
in [DESIGN.md](DESIGN.md).

`AR_ALLOW_ANON_ADMIN=1` starts the dashboard open without login (screenshot /
demo mode) — bind to `127.0.0.1` only if you use it.

## Contributing

PRs are welcome. Small, focused diffs first; big design changes as an issue
first.

- **Go**: run `go test ./...` and `go vet ./...` before submitting; keep new
  provider quirks in config (`extra_headers`, `body_overrides`, presets), not
  hardcoded branches.
- **Dashboard**: `cd web && npx tsc -b && npx vitest run`; follow
  [DESIGN.md](DESIGN.md) tokens — no ad-hoc colors or shadows.
- **New provider preset**: add it to the Providers-tab registry with docs
  (base URL, wire, quota window behavior) and a config example in this README
  or `docs/`.
- **Wire translation changes** (`internal/translate/`): include a
  streaming tool-call round-trip case in the tests — that's where
  translations break.
- **Commits**: conventional style (`feat:`, `fix:`, `docs:`, …) keeps the
  changelog greppable.

## Status

- Phases 0–4 done (core, translation, stats, dashboard, OAuth subscription
  pools: claude-code + codex + qwen + copilot adapters, responses-wire
  translation, account cooldown/rotation); Gemini-native wire done (inbound
  `/v1beta` serving + `gemini` provider wire; serving Gemini upstreams needs a
  static API key — the `gemini-cli` kind exists as a refresh default only,
  its Code Assist endpoint is a different API shape).
- Deferred: opencode OAuth
  endpoints (set `token_endpoint`+`client_id` when documented). Cursor OAuth
  is blocked: no public refresh endpoint and a ConnectRPC wire. The
  antigravity OAuth kind waits on the v1internal Code Assist surface.

## License

MIT — see [LICENSE](LICENSE).

## Layout

```
cmd/yardmaster/    run | key add | bench | oauth
internal/config/     YAML config + validation + cost table
internal/translate/  openai<->anthropic requests/SSE
internal/provider/   registry + model routing
internal/auth/       inbound keys (RPM) + per-key dispatch limiter
internal/proxy/      streaming pipeline, failover, usage tee
internal/store/      SQLite request log + aggregates
internal/server/     endpoints, admin API, dashboard, quota windows,
                     count_tokens, login throttle
web/                 React + uPlot dashboard (embedded via go:embed)
bench/               perf harness (also `yardmaster bench`)
```
