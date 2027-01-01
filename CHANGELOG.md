# Changelog

All notable changes to this project are documented here.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

Sections marked as generated were built from commit subjects, not release prose.

## [Unreleased]

### Added

- `POST /v1/messages` accepts Anthropic Messages requests, streaming and
  non-streaming, and translates them to the configured OpenAI-compatible
  providers; `x-api-key` authenticates like `Authorization: Bearer`.
- The docker-compose backup job prunes old timestamped snapshots after each
  run, keeping the newest `GORO_BACKUP_KEEP` (default 14) and leaving other
  files in the backup directory alone.
- `GORO_REQUEST_RETENTION_DAYS` deletes audit rows older than the given number
  of days, at startup and once a day in the admin app; unset or `0` keeps every
  row.
- `GET /v1/usage` returns the API key owner's usage for the current UTC day.
- A provider entered by hand lists its upstream models from its own `/models`
  endpoint using the stored API key; exposing one snapshots its prices and
  limits from that list.
- A model added by typing its upstream ID can set its context window and
  output cap on the expose form and edit them later from its row; listed
  models keep taking theirs from the snapshot.
- A model can set a default sampling temperature, sent only when a request
  carries none of its own; set it on the model's row on the models page. On a
  models.dev provider the row shows whether the model supports a temperature
  (or a dash when the snapshot does not say), and a model the snapshot calls
  unsupported hides the form unless a temperature is already stored, so it can
  still be cleared; a provider entered by hand leaves the choice to the admin.
- An exposed model's upstream model ID can be changed from its row, keeping the
  alias, user grants and usage history; new requests go to the new upstream
  model and take its prices, token limits and reasoning. An unknown ID clears
  the old prices so they no longer bill the new upstream and, on a models.dev
  provider, clears limits and reasoning too; a provider entered by hand keeps
  its stored reasoning levels and limits.
- Admins can pick one user on the stats page to see that account's charts and
  totals, and each user row on the users page links to that user's stats.

### Changed

- A provider's session header is a name you choose, not an OpenCode checkbox,
  so providers such as Command Code that require a session header of their own
  work too. Providers that had the OpenCode box ticked keep sending
  `x-opencode-session`.
- A client that names its conversation under the provider's own session header
  keeps one provider-side session per conversation; it was given a fresh
  session id on every request.

### Fixed

- `GET /v1/usage` reports fresh input tokens, not the prompt total that
  already includes cache reads and writes, so summing the four token counts
  matches the dashboard total instead of double-counting cache.
- Deleting a model no longer hides its traffic from its provider's usage
  graphs: requests snapshot the provider, and the upgrade recovers the
  provider of earlier requests. A request whose model was already deleted is
  matched by its alias prefix, the provider slug; one whose alias does not
  start with a provider slug stays without a provider in the graphs.
- A gateway that publishes a cache-read price in its `/models` cost block is
  now billed at that price. Cached tokens were charged at the prompt price
  before, several times what the gateway advertised.
- The models page of a provider entered by hand starts its `/models` fetch in
  the background and asks for a reload, and an added model matches the list
  that view cached, so one slow provider cannot stall every model action that
  redirects there.
- The models page of a provider entered by hand re-reads the cached `/models`
  list's prices, so an exposed model billed at its cache-read price stops
  charging the prompt price, while its edited reasoning levels and token
  limits stay put.
- Exposing a model on a provider entered by hand before its `/models` list has
  arrived no longer fetches again or waits: the next page view fills in that
  list's prices and token figures, and a token figure typed on the form or
  edited later is never replaced.
- Editing a provider's base URL, kind or API key drops the model list cached
  for it, so the corrected connection is used on the next models view instead
  of the old list; a rename or header edit keeps the list.


## [0.13.0] - 2026-12-12

### Added

- The stats page gains 30-day and forever ranges. Forever shows the
  all-time totals only, with no graphs. The main dashboard now defaults
  to the last 30 days instead of 14, and 30-day charts narrow their bars
  so their numbers render at the same size as the 14-day charts.

- `/v1/models` publishes each model's `reasoning` flag and the
  `reasoning_efforts` its upstream accepts, so a harness can offer exactly the
  effort levels that work instead of guessing.
- A model added by typing its upstream ID can set its reasoning levels on
  the expose form and edit them later from its row; listed models keep
  taking theirs from the snapshot.

### Fixed

- Security hardening from a pentest: sign-in failures now back off per
  account in the database (surviving restarts and source-IP changes),
  passwords need 12+ characters and are checked against a common-password
  list, API keys can expire and are revoked when an admin resets a password
  (admins can also revoke another user's key from the users page), provider
  base URLs must be http/https and refuse private or reserved destinations
  unless `GORO_ALLOW_PRIVATE_PROVIDERS=1`, responses carry security headers,
  the session cookie uses the `__Host-` prefix in secure mode, a repeated-
  byte master key is refused, and `/static/` no longer lists its directory.
  Upstream and catalog requests also ignore `HTTP_PROXY`/`HTTPS_PROXY`: a
  deployment that must egress through a proxy can no longer use the
  environment variables for provider traffic, so sealed keys never transit
  an env-configured proxy by accident. Upgrade note: deployments behind a
  reverse proxy that rewrites `Host` (anything other than loopback mode)
  must set `GORO_TRUST_FORWARDED_HOST=1`, or logins are refused as cross-site.
  Logins whose browser sends `Origin: null` (e.g. Firefox private or
  resist-fingerprinting modes) are accepted unless fetch metadata marks
  them cross-site.

- Hovering, clicking or focusing a bar in the tokens-per-hour/day graph now
  swaps the legend under the graph from the window totals to that bar's own
  in/out/cache breakdown.

- A client's conversation id now reaches the provider: Goro forwards
  `x-session-affinity` (and OpenRouter's `x-session-id` to an OpenRouter
  provider, from that header or from `x-session-affinity` when only that name
  was sent), derived from the authenticated user, the provider, the client's
  value and the operator's master key, so two users who pick the same value
  never share a provider-side session, two upstreams cannot link one user's
  traffic, and two Goro installs sharing an upstream derive different ids. The
  provider can then keep one conversation's requests on the same cache replica.
  Other session header names a client may send are not forwarded, because a
  provider may issue those itself. An OpenCode provider reuses that id for
  `x-opencode-session`, preferring the client's own OpenCode header, instead of
  minting a UUID per request; a client that names no session still gets one per
  request. A stored Extra header with the same name takes precedence.

## [0.12.0] - 2026-12-09

### Added

- A stats page shows the same four graphs as the dashboard over a window you
  pick: the last 14 hours in hourly buckets, or the last 14 days in daily
  ones. Admins see every user's traffic; everyone else sees their own.
- The dashboard and a provider's page show a fourth graph, cache rate per day:
  the share of input tokens the upstream served from its cache. Its headline is
  the window's weighted average (total cached over total input), because adding
  up daily percentages would not mean anything and a busy day should count more
  than a quiet one. The graphs sit two per row on desktop and one per row on a
  phone.

### Changed

- The provider form's "From models.dev" field completes as you type: the list
  narrows to the entries whose ID, name or destination holds the text, and a
  click or Enter fills the ID. Without JavaScript the field keeps the browser's
  own datalist completion.
- Revoked API keys are hidden from the keys page, and revoking one deletes its
  stored digest, leaving only the row that the usage history points at. Admin
  users can disable an account instead of deleting it: disabling revokes its
  keys and signs it out, while its requests stay in the audit log, dashboard,
  and graphs. A disabled account can be enabled again, but its old keys stay
  revoked.
- Actions that ask "are you sure?" — revoking a key, removing a model, deleting
  a provider, resetting a password, enabling or disabling a user — now ask in a
  modal dialog that matches the page instead of the browser's plain confirm box.
- An API key issued while an account was being disabled no longer works: key
  authentication and key creation both check `users.disabled`.
- Enable and Disable write the state their button promised, so an admin working
  from an old users page can no longer flip an account the other way.
- `-reset-admin-password` is now `-reset-password <user>`: recovery names the
  account to reset instead of guessing at the first admin, works for any user,
  and enables that account if it was disabled, since a reset password its owner
  cannot sign in with would not recover anything.

### Fixed

- The management UI stays signed in across a browser restart. The session cookie
  now carries an expiry instead of being a session cookie, which Firefox for
  Android drops when it restarts. The server-side session still ends after 30
  days, as before.

## [0.11.0] - 2026-12-08

### Added

- Three running modes in one binary: `goro admin` serves only the management
  UI, `goro api` serves only the client API, and `goro` (or `goro serve`) keeps
  serving both. `GORO_MODE` selects the same modes, and a subcommand wins over
  it. Only the admin app creates and upgrades the database, so an `api` process
  refuses to start on a missing or outdated one and the two can run side by
  side.

### Changed

- The tokens-per-day chart's legend now shows each series' window total (in,
  out, cache) next to the combined total above the bars, so a stacked chart
  reports how the total splits. The legend abbreviates like the headline, the
  column titles and the readout, so one figure is never printed two ways.

## [0.10.0] - 2026-12-06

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

## [0.9.1] - 2026-12-03

<!-- generated from commit subjects -->

### Added

- run Goro with docker compose

### Fixed

- accept logins proxied through a reverse proxy

## [0.9.0] - 2026-12-03

<!-- generated from commit subjects -->

### Added

- abbreviate dashboard figures to K/M/B/T
- show the app mark beside the name
- use the traced logo as the app mark
- set static extra headers per provider
- set static extra headers per model
- fold the models page into openable rows
- set model headers while exposing the model
- add a provider page and move its actions there
- show a provider's own usage on its page
- split prompt tokens into fresh and cached, stack the token chart

### Fixed

- say that token "in" already includes cached tokens
- size charts to their content and show the readout on hover

## [0.8.0] - 2026-12-01

<!-- generated from commit subjects -->

### Added

- report the module version for go install builds

## [0.7.0] - 2026-12-01

<!-- generated from commit subjects -->

### Added

- cache the models.dev snapshot in memory
- record provider dev_id and model reasoning
- add providers from the models.dev snapshot
- list and expose models from the models.dev snapshot
- refresh prices from the models.dev snapshot

### Changed

- update README with some background from on why I started the project
- drop per-vendor /models parsing, document models.dev

### Fixed

- store NULL dev_id for providers without a models.dev link
- validate snapshot-derived providers, show their destination
- harden the models.dev snapshot and its admin pages

## [0.6.0] - 2026-11-29

<!-- generated from commit subjects -->

### Added

- group the dashboard's counts in thousands
- group the usage table's numbers too
- store per-user model access
- enforce per-user model access in the proxy
- admin page for per-user model access

### Changed

- gofmt test files so CI's formatting check passes
- modern for-range in test, check io.Copy error

### Fixed

- address audit findings across proxy, admin and storage
- store only session token digests
- make password changes and resets atomic
- strip client-supplied OpenRouter model fallback fields
- separate known-zero prices from unknown
- surface stream failures and bound the waits around streaming
- per-account login throttling and cross-site login rejection
- loopback cookies Secure, no redirect following, private DB files, stale-key save, global body cap
- close the login/password-change race; harden catalog egress, 3xx streams, line memory
- keep legacy zero prices unknown, audit truncated compat retries

## [0.5.1] - 2026-11-27

<!-- generated from commit subjects -->

### Fixed

- read models.dev per-million prices from the upstream catalog
- stay quiet when the client cancels a stream

## [0.5.0] - 2026-11-27

<!-- generated from commit subjects -->

### Added

- storage open with schema
- AES-GCM upstream key encryption
- users and API key storage
- provider/model storage with price snapshots
- request audit storage
- proxy key auth and model listing
- non-streaming completions with usage audit
- SSE passthrough with usage capture and compat retry
- OpenRouter provider routing
- upstream model catalog client
- admin sessions, CSRF, bootstrap
- user and key management UI
- provider and model management UI
- audit log and usage dashboard
- TLS server and main wiring
- allow plain HTTP on any address behind GORO_INSECURE_HTTP
- bootstrap password is first-start only and forces a change at first login
- send x-opencode-session for OpenCode providers
- reveal chart values on hover and click
- summarize tokens per model on the dashboard
- show a chart total and the selected day's share on the daily graphs
- print the version with -version, and scan for vulnerabilities and leaked secrets in CI

### Changed

- gofmt proxy package
- flash confirmations, confirm dialogs, empty states, dark mode, responsive tables
- terminal UI (direction A) with mobile layout
- read the models table once when counting per provider
- drop the fake API key validateProvider was fed to skip a check
- read the user list once on the audit page

### Fixed

- address review findings (SSE framing, provider edit, price refresh, passwords)
- apply GORO_ADMIN_PASSWORD on every start so a restart cannot lock the admin out
- trim the configured admin password, explain the first sign-in, add admin password recovery
- drop stale session cookies and log why a session was rejected
- stream SSE events of any size instead of ending the response at 4 MiB
- theme chart bars via CSS classes so they are not black
- copy button falls back to selecting the key when the clipboard API is unavailable
- keep the session-header checkbox at its natural size
- read usage from SSE events that omit the space after data:
- never fail a paid request because its price lookup failed
- keep the client's request body numbers exact when rewriting
- bound what an upstream answer can make the proxy buffer
- log failed audit inserts instead of discarding the error
- expire UI sessions and end them when a password changes
- apply the 8-character minimum to new users too
- derive CSRF tokens from the session so they survive a restart
- confirm an allowlist save with its own message
- store a provider's OpenCode flag in the same INSERT as the rest
- regenerate the self-signed pair when only one half exists
- make an unknown username take as long to reject as a wrong password
- tell a duplicate name apart from a failed write
- cut audit error summaries on a rune boundary
- flip a model's enabled flag in one statement
- bound request reads and idle keep-alives on the server
- drop the value label that appeared on top of a bar when it was selected
- report the upstream context window in /v1/models
- report the upstream output cap in /v1/models alongside the context window
- read token limits from DeepSeek- and models.dev-shaped catalogs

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

