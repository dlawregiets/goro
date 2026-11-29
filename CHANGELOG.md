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
  it; a source build says `dev`.
- Prices are also read from the models.dev-shaped `cost` block that gateways
  such as OpenCode publish (dollars per million tokens), so their requests
  finally land a cost in the audit trail.
- `/v1/models` reports each alias's `context_length` and `max_tokens`, taken
  from the upstream catalog, whether it names its limits OpenRouter-style
  (`context_length`), DeepSeek-style (`context_window`) or models.dev-style
  (`limit.context`). Clients that size their context window from them
  (Pi, OpenRouter-shaped harnesses) no longer fall back to a 128k window and a
  16k output cap for a 1M-token model.

### Changed

- Existing databases gain the `users.allowed_models` column on startup.
- The admin models page now stores both limits alongside the pricing snapshot,
  so an already-exposed model picks them up the next time that page loads.
  Existing databases gain the columns on startup.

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
