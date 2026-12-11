# Contributing to Goro

Thanks for looking. This is a small project; small, focused changes are the ones
that land.

## Before you start

For anything larger than a bug fix, open an issue first and say what you plan to
do. It saves you writing code against a direction the project will not take.

## Prerequisites

Go 1.27.5 or newer, as pinned in `go.mod`. SQLite is the pure-Go
`modernc.org/sqlite` driver, so no CGO and no system libraries. Node.js 20 or
newer for full coverage: `TestProvidersPickerScript` runs the admin page script
in node and skips without it. CI installs node, so a skipped script fails the
build there.

## Working on it

```sh
go test ./...            # or: make test
go test ./... -race      # or: make race
go vet ./...             # or: make vet
gofmt -l .               # should print nothing
```

Run it against a throwaway database so you never touch a real one:

```sh
mkdir -p /tmp/goro-dev
GORO_DB=/tmp/goro-dev/goro.db \
GORO_MASTER_KEY=$(head -c32 /dev/urandom | xxd -p -c32) \
GORO_ADMIN_PASSWORD=devpassword123 \
  go run ./cmd/goro
```

`GORO_HTTP_LOOPBACK=1` serves plain HTTP on `127.0.0.1` if you would rather not
click through a certificate warning.

## What a change needs

- **A test.** Behaviour changes come with a test that fails before the change and
  passes after it. Bug fixes come with a test that reproduces the bug. Say in the
  PR which command you ran and what it printed.
- **`gofmt`.** CI checks it and will fail the build.
- **A changelog line** under `## [Unreleased]` in [CHANGELOG.md](CHANGELOG.md)
  if a user would notice the difference.
- **No secrets.** No real API keys, tokens, database files, or `*.pem` in a
  commit or in a pasted log. Redact before you paste.

## Commits and PRs

Commit subjects use a type prefix — `feat:`, `fix:`, `perf:`, `refactor:`,
`docs:`, `test:`, `chore:` — and say what the change does, not which file it
touches.

One logical change per PR. If the diff needs a paragraph to justify it, split it.

## Code style

Match what is already there. That means: standard library first, no dependency
unless the alternative is a lot of code, errors wrapped with what the caller
needs to decide, and comments only where the code cannot say it itself.

## Licence

Contributions are accepted under the [Apache License 2.0](LICENSE). By opening a
PR you agree your contribution may be distributed under it.
