# <img src="internal/admin/static/logo.svg" alt="" width="30"> Goro

[![CI](https://github.com/dlawregiets/goro/actions/workflows/ci.yml/badge.svg)](https://github.com/dlawregiets/goro/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/dlawregiets/goro)](https://github.com/dlawregiets/goro/releases)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue)](LICENSE)
[![Go](https://img.shields.io/github/go-mod/go-version/dlawregiets/goro)](go.mod)

A self-hosted LLM API proxy. One OpenAI-compatible endpoint for your coding
harnesses (Pi, OpenCode, anything OpenAI-compatible), backed by the upstream
providers you configure, with per-request usage accounting.

## Read this first

> [!WARNING]
> **This is vibe-coded software. Use with caution.**
>
> Goro was written mostly by AI agents under human direction. It has a test
> suite and it does what the README says, but it has **not** had a security
> audit and it has not been battle-tested. It holds your upstream provider API
> keys.
>
> Read the code before you trust it with real credentials, and do not put it on
> the public internet without your own review and a TLS-terminating proxy in
> front of it. Reports and fixes are welcome — see [SECURITY.md](SECURITY.md).

## Reason for existing

Goro exists because I got tired of managing a huge list of models I want to use in
my coding harnesses (pi/opencode/etc). I also want to allow my kids to use my
subscriptions/credits (OpenCode Go, CommandCode GOAT, DeepSeek API, OpenRouter)
in an easier way for me to manage.

I created Goro to live in my home network as a router where different agents around
the house can have a single configured endpoint for all of their needs.

Admins control the providers, the models allowed via exposed aliases (eg. ds/ds-flash),
and users and their individually allowed model access. Users can create API keys.

## Install

### Docker

```sh
export GORO_MASTER_KEY=$(head -c32 /dev/urandom | xxd -p -c32)   # save this somewhere safe

docker run -d --name goro -p 127.0.0.1:8443:8443 \
  -v goro-data:/data \
  -e GORO_MASTER_KEY \
  -e GORO_ADMIN_PASSWORD=choose-something \
  ghcr.io/dlawregiets/goro:latest
```

The volume holds the database and the self-signed certificate. Lose
`GORO_MASTER_KEY` and every stored upstream key is unreadable. The container
runs as uid 10001, so a bind-mounted host directory must be writable by it.

The generated certificate is only valid for `localhost`, `127.0.0.1`, and `::1`.
To reach Goro at any other hostname, set `GORO_TLS_CERT` and `GORO_TLS_KEY` to a
real certificate.

### Docker Compose, with backups

```sh
cp .env.example .env   # set GORO_MASTER_KEY
mkdir -p data backups
docker compose up -d
```

Besides `goro`, the compose file starts
[ofelia](https://github.com/mcuadros/ofelia), which runs `sqlite3 .backup` inside
the `goro` container every 12 hours and writes one timestamped snapshot to
`GORO_BACKUP_DIR` (default `./backups`). The same snapshot runs as a `pre_stop`
hook, so `docker compose stop`/`down`/`restart` also leaves a fresh one; a
crashed or killed container does not. Ofelia needs the Docker socket mounted
read-only to reach the container. Both jobs run as the container user
(`GORO_UID`/`GORO_GID`) and write mode 0600 files, since a snapshot holds every
sealed upstream key; on start the compose file hands `/backups` to that user, so
snapshots taken as root before that need a one-time
`sudo chown -R "$(id -u):$(id -g)" backups`. After each snapshot the job keeps
the newest `GORO_BACKUP_KEEP` snapshots (default 14) and deletes older
timestamped snapshots (`goro-YYYYMMDDTHHMMSS.db`); other files in the directory
are left alone.

### Prebuilt binary

Download the archive for your platform from the
[releases page](https://github.com/dlawregiets/goro/releases), or install it with
Go:

```sh
go install github.com/dlawregiets/goro/cmd/goro@latest
```

Set `GORO_MASTER_KEY` (and `GORO_ADMIN_PASSWORD` on the first run) and start it.

## Screenshots

The data in these is invented; the layout is what you get after adding a couple
of providers and pointing a harness at it. They are shot at phone size
(390 × 844), the layout the admin pages switch to on a narrow screen.

| Dashboard | Usage |
| --- | --- |
| ![Dashboard](docs/screenshots/dashboard.png) | ![Usage](docs/screenshots/audit.png) |

| Providers | API keys |
| --- | --- |
| ![Providers](docs/screenshots/providers.png) | ![API keys](docs/screenshots/keys.png) |

<details>
<summary>Sign-in page</summary>

![Sign in](docs/screenshots/login.png)

</details>

## Quick start

Building from source:

```sh
export GORO_MASTER_KEY=$(head -c32 /dev/urandom | xxd -p -c32)   # keep this safe
export GORO_ADMIN_PASSWORD=choose-something                       # first run only
make build
./build/goro
```

Goro serves HTTPS on `https://localhost:8443` using a self-signed certificate it
generates on first run (kept as `cert.pem` / `key.pem` beside the database).
Browsers will warn about it; that is expected for a self-signed cert.

Some providers require a session id under a header name of their own: OpenCode
wants `x-opencode-session`, Command Code wants `CommandCode-Session-Id`. Put
that name in the provider's **Session header** field and Goro sends it on every
request to that provider. The value is derived from the client's conversation
id when it sends one; otherwise Goro mints a UUID per request.

Goro forwards a client's conversation id so an upstream can route one
conversation's requests to the same cache replica. It sends `x-session-affinity`
to any provider, and OpenRouter's `x-session-id` to a provider of kind
OpenRouter (from the client's `x-session-id`, or from `x-session-affinity` when
that is the only name sent). The other names a client might use (`session-id`,
`session_id`) are not forwarded: a provider may issue those itself. The id is
derived from the authenticated user, the provider, the client's value and the
operator's master key, so two users who pick the same value never share a
provider-side session, two upstreams cannot link one user's traffic, and two
Goro installs that share an upstream derive different ids, while one
conversation keeps the same id across requests. A stored Extra header with the
same name takes precedence.

A provider's **Extra headers** rows on its edit page take a static name and
value each, for example `x-cmd-zdr` / `1`. Goro sends them on every request to
that provider. Values are literal: nothing generates them per request. Goro's
own `Authorization` and `Content-Type` headers, and the provider's session
header, cannot be overridden there.

An exposed model's **Extra headers** rows work the same way, for a header only
that model needs. Set them when you expose the model or later from its row on the
provider's page. Model headers go on top of the provider's, so a shared name
takes the model's value.

An exposed model can also carry a default sampling temperature. Goro adds it to
an upstream request only when the client sends no `temperature` of its own, so a
client that sets one keeps control. On a model linked to models.dev the row
shows whether the model supports a temperature, and the form is hidden when the
snapshot says it does not, unless a value is already stored so you can clear it.
A provider entered by hand leaves the choice to you.

Sign in as `admin` with that starter password. Goro locks everything except the
account page until you choose your own password, then lets you through.

Add a provider from the [models.dev](https://models.dev) picker: choosing an
entry fills in its name, slug, base URL and kind, leaving only the API key. The
models you can then expose, with their pricing, reasoning and temperature
support, come from that same snapshot, which Goro caches for 12 hours. A model the snapshot does not
list can still be exposed by typing its upstream ID; it starts with no prices or
limits and picks them up once the snapshot lists it. On that form you can set
its reasoning levels, and change them later from the model's row: a model the
snapshot does not list has nothing to overwrite them with, while a listed
model's levels always come from the snapshot.

Providers entered by hand have no models.dev entry: their models page reads the
provider's own `/models` endpoint using its stored API key, listing its models
with their prices and token limits. The first view starts that fetch in the
background and asks for a reload, so a slow or unreachable provider never
stalls the page; the list, or the error, appears on the next view. Providers
created before Goro read models.dev are not linked to it, so their model list
is unavailable. To link one, delete it and create it again from the picker;
deleting a provider also removes its exposed models and their price history.

Then create an API key and point your harness at `https://localhost:8443/v1`.

## Configuration

| Variable | Default | Meaning |
| --- | --- | --- |
| `GORO_MASTER_KEY` | required | 32 bytes, hex or base64. Encrypts upstream API keys. Losing it means re-entering every provider key. |
| `GORO_DB` | `goro.db` | SQLite file. `cert.pem`/`key.pem` live in the same directory. |
| `GORO_LISTEN` | `:8443` | Listen address. |
| `GORO_TLS_CERT`, `GORO_TLS_KEY` | unset | Use your own certificate instead of the self-signed one. Set both. |
| `GORO_ADMIN_PASSWORD` | unset | First start only: the password for the initial `admin` account (surrounding whitespace is trimmed), at least 12 characters — a shorter value fails the first start with an error in the log. Goro forces a password change at first sign-in, and this value is never re-applied, so changing it later has no effect. Unset it and one is generated and printed once. |
| `GORO_HTTP_LOOPBACK=1` | off | Serve plain HTTP on `127.0.0.1` only, for use behind a TLS-terminating proxy. Session cookies stay `Secure`, so for development with a browser talking to Goro directly, use `GORO_INSECURE_HTTP=1` with a loopback `GORO_LISTEN` instead. |
| `GORO_INSECURE_HTTP=1` | off | Serve plain HTTP on any `GORO_LISTEN` address, including non-localhost. Only for networks you already trust (a private LAN or a container network); keys and prompts are unencrypted on the wire. Mutually exclusive with `GORO_HTTP_LOOPBACK`. |
| `GORO_MODE` | `serve` | Which surface this process serves: `admin`, `api` or `serve`. A subcommand wins over this. See [Running modes](#running-modes). |
| `GORO_ALLOW_PRIVATE_PROVIDERS=1` | off | Allow provider base URLs on private or reserved addresses (LAN gateways, link-local ranges). Off by default; providers on loopback always work. DNS names are checked again when dialed, so a name resolving to a private address is refused too. |
| `GORO_TRUST_FORWARDED_HOST=1` | off | Trust `X-Forwarded-Host` in the login CSRF check. Required for sign-in to work behind a reverse proxy that rewrites `Host` (outside loopback mode, which implies it); without it every login is refused as cross-site. Set it only when such a trusted proxy is really in front. |
| `GORO_REQUEST_RETENTION_DAYS` | unset | Delete audit rows older than this many days (0 to 36500), at startup and once a day in the admin app. Unset or `0` keeps every row. |

### Running modes

One binary serves three surfaces, chosen by a subcommand or `GORO_MODE`:

| Mode | Serves |
| --- | --- |
| `serve` | the admin app and the client API on one listener (the default) |
| `admin` | the management UI only; `/v1` answers 404 |
| `api` | the client API only; the UI routes answer 404 |

```sh
goro                    # serve
goro serve              # same
goro admin              # or: GORO_MODE=admin goro
goro api                # or: GORO_MODE=api goro
```

A subcommand wins over `GORO_MODE`. `-version` and `-reset-password <user>`
work in every mode.

The admin app owns the database: it creates the file, applies schema upgrades
and creates the first admin account. An `api` process opens the database the
admin app provisioned, and refuses to start when the file is missing or its
schema is out of date. After an upgrade, start the admin app once before
starting the api app.

To run the surfaces as two processes, give each its own listener. Both need the
same `GORO_DB` and the same `GORO_MASTER_KEY`: the key decrypts the provider keys
and sessions in that database, and a mismatch only shows up as failed requests,
not at startup.

```sh
# terminal 1: the admin app provisions the database, so start it first
export GORO_DB=/data/goro.db
export GORO_MASTER_KEY=...                # the key this database was created with
GORO_LISTEN=127.0.0.1:8443 GORO_MODE=admin ./build/goro

# terminal 2: the same database and key
export GORO_DB=/data/goro.db
export GORO_MASTER_KEY=...
GORO_LISTEN=0.0.0.0:9443 GORO_MODE=api ./build/goro
```

Each command serves until interrupted, so they need separate shells. Roll back
the listener and ingress settings together with the binary: an older build
ignores the mode and serves both surfaces on that address.

Both processes write to the same SQLite file, so keep it on a local filesystem
(not a network share, not a container bind mount over SMB). The provider price
refresh runs only where the admin app runs.

### Locked out of the admin account?

```sh
export GORO_MASTER_KEY=...                      # the key this database was created with
export GORO_ADMIN_PASSWORD=new-password
export GORO_DB=/path/to/goro.db

./build/goro -reset-password admin
```

With Docker, point it at the same volume:

```sh
docker run --rm -it -v goro-data:/data \
  -e GORO_MASTER_KEY -e GORO_ADMIN_PASSWORD=new-password \
  ghcr.io/dlawregiets/goro:latest -reset-password admin
```

Name the account: `admin` on a database the admin app created, or any other
username you set up. The password in `GORO_ADMIN_PASSWORD` is set once and the
command exits; the next sign-in must choose a new password. It must meet the
usual password policy (12+ characters) — a shorter one is refused. A disabled account
is enabled again, since the new password is useless otherwise. It never runs
automatically.

## Roles

Admins manage providers, exposed models and users. Regular users manage their
own API keys and see their own usage.

Every user may call every exposed model unless an admin restricts them: on
*users*, the *models* link next to an account picks that account's aliases. A
restricted key gets `model_not_found` for anything outside the grant, and
`/v1/models` lists only what the key's owner may use.

## Notes

- Streaming completions pass through as they arrive; the final usage chunk Goro
  requests for accounting is removed unless the client asked for it.
- Upstreams that reject `stream_options` are retried once without it; those
  requests record zero tokens.
- Token counts are per request. Cost is shown only where the provider reports
  pricing, using the price snapshot in effect at request time.
- Upstream and catalog requests ignore `HTTP_PROXY`/`HTTPS_PROXY` from the
  environment: sealed provider keys never transit an env-configured proxy,
  and provider names resolving to private addresses are refused at dial time
  (see `GORO_ALLOW_PRIVATE_PROVIDERS`).
- `POST /v1/messages` accepts Anthropic Messages requests, streaming and
  non-streaming, and translates them to the configured OpenAI-compatible
  providers. `x-api-key` works as well as `Authorization: Bearer`. `top_k`,
  `metadata` and thinking blocks are dropped, and `GET /v1/models` stays
  OpenAI-shaped.
- `GET /v1/usage` returns the API key owner's usage for the current UTC day:
  requests, recorded cost, and input/output/cache-read/cache-write tokens.
  pi-bar's `goro` segment reads it.

## Development

```sh
make test    # go test ./...
make race    # go test ./... -race
make vet     # go vet ./...
```

See [CONTRIBUTING.md](CONTRIBUTING.md) if you want to send a change.
