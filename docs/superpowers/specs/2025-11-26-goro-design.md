# Goro — Design

Self-hosted LLM API proxy in Go. One OpenAI-compatible endpoint for coding
harnesses (Pi, OpenCode, anything OpenAI-compatible), with a web UI for an
admin to manage upstream providers, exposed models, users, and API keys,
plus per-request usage auditing.

## Intent / why

The owner runs multiple coding harnesses against multiple upstream LLM
providers. Goro centralizes upstream credentials and model selection in one
place, gives harnesses a single stable endpoint and simple model aliases
(e.g. `openrouter/deepseek`), and records token usage so spend and activity
are visible. Multi-user so others can be given access without handing out
upstream keys.

## Goals

- OpenAI-compatible client API: `GET /v1/models`, `POST /v1/chat/completions`
  (streaming SSE and non-streaming), authenticated with Goro-issued API keys.
- Admin-managed upstream providers: base URL, API key, name, slug.
- Admin selects which upstream models to expose, each mapped to a
  client-facing alias `slug/model-name` (admin-global catalog; every user
  sees the same allowed models).
- OpenRouter-aware: per-model provider selection, show pricing (in/out,
  cache-read) and throughput when the upstream reports them.
- Multi-user: admin + regular users. Regular users manage only their own
  Goro API keys and view their own usage. Admin manages everything.
- Per-request audit: user, key, alias, upstream, tokens in/out/cache,
  latency, status. Daily usage charts in the UI. Tokens are mandatory;
  dollar cost is best-effort: computed from a price snapshot captured at
  request time when the provider reports pricing (OpenRouter, DeepSeek),
  left null otherwise. No manual price entry in v1.
- Upstream API keys encrypted at rest (threat model: stolen DB file).
- HTTPS only, with self-signed cert generation or user-supplied certs.
- Clean htmx-based management UI.

## Non-goals (v1)

- Anthropic-native (`/v1/messages`) or other protocol surfaces; embeddings,
  images, audio; `/v1/completions` (legacy).
- Per-user model restrictions, quotas, billing, rate limiting.
- Multi-node / HA deployment, Postgres, Prometheus/metrics stack.
- Protection against a local user who can read the process environment
  (master key). Future upgrade: OS secret service integration.
- TPS as a hard requirement — displayed only when upstream provides it.
- Manual price entry / cost for upstreams that don't report pricing
  (price columns in the model picker stay blank for those).

## Approaches considered

- **A (chosen): single Go binary, everything in-process.** Proxy, UI,
  SQLite, TLS in one process. Simplest to deploy: one binary, one env var,
  one DB file. Chosen by the owner.
- **B: split proxy and admin UI into two services.** Cleaner isolation,
  independent restarts; rejected for v1 as pure ops overhead at this
  scale. Owner wants A structured so B stays possible: proxy hot path and
  admin/UI handlers are separate packages sharing a storage layer, no
  cross-imports between them, so a future split is a wiring change, not a
  rewrite. No further abstraction for this beyond package boundaries.
- **C: adopt LiteLLM/one-api.** Cheapest, but not Go, not owner's code, and
  weak OpenRouter provider-selection UX. Rejected.

## Architecture (approach A)

Single binary, packages roughly:

- `storage` — SQLite (pure-Go driver, e.g. `modernc.org/sqlite`, no cgo),
  schema + queries. The only package both sides share.
- `proxy` — `/v1/*` handlers: key auth, alias resolution, upstream
  forwarding, SSE passthrough, usage capture, audit writes.
- `admin` — session-auth web UI handlers (users, providers, models, keys,
  audit/graphs) + login.
- `main` — config, TLS listener, wiring.

Go `html/template` + htmx for the UI; no SPA build chain. Charts rendered
server-side (simple SVG or a small vendored JS chart lib — builder's call).

### Data model (shape, not final schema)

- `users`: id, username, password hash (argon2id or bcrypt), role
  (admin|user).
- `providers`: id, name, slug (unique), base_url, api_key_encrypted,
  kind (`openai` | `openrouter` — kind drives extra UI/routing behavior).
- `models`: id, provider_id, upstream_model_id, alias (unique,
  `slug/name`), enabled, openrouter_provider_allowlist (JSON, nullable),
  cached pricing/context metadata.
- Price snapshots: pricing cached on the model row is versioned (new row
  or effective-dated snapshot when fetched pricing changes); audit rows
  reference the snapshot in effect at request time so historical cost is
  never recomputed from current prices. Exact mechanism builder's call.
- `api_keys`: id, user_id, name, key_hash (SHA-256; plaintext shown once
  at creation), created_at, revoked_at.
- `requests` (audit): id, ts, user_id, api_key_id, alias, upstream model,
  tokens_in, tokens_out, tokens_cache_read, cost (nullable, computed from
  price snapshot), latency_ms, status, error.

### Client API behavior

- Auth: `Authorization: Bearer <goro key>`; hash-lookup; revoked keys
  rejected. Standard OpenAI error JSON shape on failures.
- `GET /v1/models`: enabled aliases only, OpenAI list shape.
- `POST /v1/chat/completions`: resolve alias → provider + upstream model.
  Forward the request body upstream mostly as-is; inject
  `stream_options.include_usage=true` when streaming so the final chunk
  carries usage. For OpenRouter models with a provider allowlist, inject
  OpenRouter's `provider` routing object (`only: [...]`, no fallback
  outside the allowlist).
- `stream_options` compatibility (design call): if the upstream rejects
  the request specifically because of `stream_options` (4xx mentioning
  the field), retry once with the field removed; usage then stored as 0
  for that request. If the client itself sent `stream_options`, forward
  it untouched and never retry-strip it.
- Streaming: forward SSE chunks as they arrive (no buffering), with one
  filter (design call): the usage-only final chunk Goro caused by its
  injection is captured for audit and **stripped** before forwarding,
  unless the client itself requested `include_usage`. All other chunks
  pass through byte-for-byte. Non-streaming: read `usage` from the
  response body. Cache tokens: OpenAI
  `prompt_tokens_details.cached_tokens`, OpenRouter usage accounting —
  best-effort, store 0 when absent.
- If usage is missing (client disconnect, upstream error), still write the
  audit row with what is known.
- Unknown alias → 404 model-not-found in OpenAI error shape.

### Upstream integration

- Generic OpenAI-compatible upstream: `GET {base}/models` to list models
  for the selection UI; `POST {base}/chat/completions` to proxy.
- OpenRouter (verified against live API):
  - `GET https://openrouter.ai/api/v1/models` — pricing per token
    (`pricing.prompt`, `pricing.completion`, `pricing.input_cache_read`),
    context length.
  - `GET .../models/{author}/{slug}/endpoints` — per-provider endpoints
    with pricing, quantization, context, and `throughput_last_30m`
    (nullable — show TPS only when present).
- Model metadata is fetched on demand in the admin UI and cached on the
  model row; no background polling in v1.
- v1 compatibility targets (owner's actual upstreams): OpenRouter,
  OpenCode (opencode.ai zen), CommandCode, DeepSeek API. All are
  OpenAI-compatible; DeepSeek additionally reports cache hit/miss tokens
  (`prompt_cache_hit_tokens`/`prompt_cache_miss_tokens`) and pricing.
  The strip-and-retry path covers any of these that reject
  `stream_options`.

### Security

- Upstream keys: AES-256-GCM, random nonce per encryption. Master key from
  `GORO_MASTER_KEY` env (32 bytes, hex/base64); never stored in the DB.
  Missing/invalid key at startup → refuse to start (no silent plaintext
  fallback).
- Goro API keys: high-entropy random, prefixed (`goro-`), stored only as
  SHA-256 hash, shown once at creation.
- UI auth: username/password, session cookie (HttpOnly, Secure,
  SameSite=Lax), CSRF protection on mutating forms. Admin bootstrapped on
  first run (credentials printed to stdout or set via env — builder's
  call, must not be a fixed default password).
- Regular users: own keys + own usage only; every admin route
  role-checked server-side.

### TLS

- HTTPS-only listener. If cert/key files configured, use them. Otherwise
  generate a self-signed cert on first start and persist it next to the
  DB. Works behind TLS-terminating reverse proxies too (plain HTTP
  loopback bind is an explicit config flag, off by default).

### UI pages

Login; dashboard (usage charts: requests/day, tokens/day, per-model
breakdown, cost/day where pricing is known); providers (CRUD + model selection with pricing/TPS columns
and OpenRouter provider allowlist picker); models/aliases; users (admin);
my API keys; audit log (filterable table, admin sees all, user sees own).

## Constraints

- Go, single binary, SQLite, no cgo requirement, no SPA toolchain.
- Package split proxy/admin/storage kept clean so approach B remains a
  future wiring change.

## Left to the builder

- Exact schema, indexes, migration approach.
- Router/HTTP framework choice (stdlib `net/http` mux is fine), htmx
  version, chart rendering method.
- Password hash parameters, session storage details, CSRF mechanism.
- Admin bootstrap mechanics, config file vs flags vs env details.
- Retry/timeout policy for upstream calls (sensible defaults; no retry on
  streaming after first byte).
- Test strategy: at minimum, proxy alias resolution + forwarding
  (httptest upstream), usage capture from SSE, usage-chunk stripping
  (client did/didn't ask for include_usage), strip-and-retry on
  stream_options rejection, cost computation from price snapshot, key
  auth, encryption round-trip, role checks.