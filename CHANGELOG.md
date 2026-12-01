# Changelog

All notable changes to this project are documented here.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- Model access is per user: an admin can restrict one account, on
  *users → models*, to a subset of the exposed aliases. Everyone else keeps the
  full list, so nothing changes on upgrade. A restricted key gets
  `model_not_found` for an alias outside its grant and no longer sees it in
  `/v1/models`.
- `goro -version`, which prints the release version. The release build stamps
  it, a `go install ...@vX.Y.Z` build reports the module version it was built
  from, and a build with no version control information says `dev`.
- Providers are added from the [models.dev](https://models.dev) catalog: picking
  an entry fills in its name, slug, base URL and kind, and the models available
  to expose, with their pricing and reasoning support, come from the same
  snapshot. The snapshot is cached for 12 hours.
- A model models.dev does not list can still be exposed by typing its upstream
  ID, so a brand-new model works before the snapshot catches up.
- `/v1/models` reports each alias's `context_length` and `max_tokens`, taken
  from the models.dev snapshot. Clients that size their context window from them
  (Pi, OpenRouter-shaped harnesses) no longer fall back to a 128k window and a
  16k output cap for a 1M-token model.

### Changed

- The per-vendor `/models` parsing is gone. models.dev is now the only source of
  a provider's model list, pricing, token limits and reasoning support, so one
  snapshot replaces the OpenRouter, DeepSeek and OpenCode response shapes. Cost
  tiers, `context_over_200k`, cache writes and per-reasoning-token prices are not
  billed: a request is priced from the base input, output and cache-read prices
  alone.
- Providers created before this change have no `dev_id`, so their model list is
  unavailable. Re-create one from the picker to link it; deleting a provider also
  removes its exposed models and price history. Existing databases gain the
  `providers.dev_id` link and the models' `reasoning` and `reasoning_effort`
  columns on startup.
- Existing databases gain the `users.allowed_models` column on startup.
- The admin models page now stores both limits alongside the pricing snapshot,
  so an already-exposed model picks them up the next time that page loads.
  Existing databases gain the columns on startup.
- Loopback mode issues `Secure` session cookies, since it belongs behind a
  TLS-terminating proxy. For development with a browser talking to goro
  directly over plain HTTP, use `GORO_INSECURE_HTTP=1` with a loopback
  `GORO_LISTEN` instead.

### Security

- Session tokens are stored only as SHA-256 digests, so a leaked database no
  longer yields usable admin sessions. Upgrading invalidates every open
  session once: sign in again.
- Password changes and resets apply the new hash, the forced-change flag and
  the sign-out of every session in one transaction; a login that races a
  password change is re-checked and cannot keep a session alive past it.
- The proxy and the model catalog no longer follow upstream redirects, so a
  redirecting provider cannot aim goro at another server.
- Client-supplied OpenRouter `models`/`fallbacks` are stripped: an allowed
  alias cannot smuggle a request to a model the operator never exposed.
- Login throttling is per account as well as address, so behind a TLS proxy
  one account's failed guesses no longer delay everyone else's login, and
  parallel guesses can no longer slip past the delay. Cross-site login form
  submissions are rejected.
- The SQLite file and its WAL/SHM siblings are kept mode 0600 regardless of
  umask, and every request body is capped at 33 MiB before routing.

### Fixed

- A published zero cache-read price now prices cached tokens at $0 instead of
  the prompt rate, and an all-zero published price is a real $0; when no usage
  or pricing was reported the cost stays blank instead of a confident $0.00.
- Streaming latency and price snapshots are measured from the request start,
  like non-streaming calls, and prices refresh at startup and every 12 hours
  instead of only when an admin opens the models page.
- A stream the upstream breaks mid-response is recorded in the audit trail as
  `stream ended early` instead of a clean 200; `[DONE]` ends the copy even
  when the upstream holds the connection open; a failed `stream_options`
  compat retry reports its own error, not the stale first one; an explicit
  `include_usage:false` is honored.
- Saving a provider with a blank key field no longer writes the old key back
  over a newer rotation done elsewhere.
- The wait for the upstream's first response bytes is bounded (60s), and
  SIGTERM waits 5 minutes for in-flight generations instead of 10 seconds.

## [0.1.0] - 2026-11-26

First public release.

### Added

- OpenAI-compatible `/v1` endpoint, so any OpenAI-compatible client or coding
  harness can point at one URL.
- Upstream providers: base URL, API key, slug, and kind, with the models you
  choose to expose selected per provider.
- Per-request token accounting (input, output, cached) with a daily dashboard,
  per-model summaries, and an audit log.
- API keys for clients, and multi-user access with `admin` and regular roles.
- Upstream API keys sealed at rest with AES-256-GCM under `GORO_MASTER_KEY`.
- Streaming pass-through that still records usage, dropping the extra usage
  chunk unless the client asked for it.
- Self-signed TLS certificate generated on first run, or your own via
  `GORO_TLS_CERT` / `GORO_TLS_KEY`.
- `GORO_HTTP_LOOPBACK` for local plain HTTP and `GORO_INSECURE_HTTP` for a
  trusted private network.
- `-reset-admin-password` flag for recovering a locked-out admin account.
- Docker image and static binaries for Linux, macOS, and Windows on amd64 and
  arm64.
