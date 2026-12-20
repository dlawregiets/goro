# Goro usage in pi-bar — design

**Date:** 2026-12-20
**Repos:** `~/code/goro`, `~/code/pi-bar`
**Status:** approved for planning

## Intent

Show, in the pi-bar footer, how much the current Goro user has spent and used
today across every client that talks to Goro. Pi itself shows session cost
from its own usage records, but `pi-goro` reports zero prices because Goro
bills upstream and keeps the real numbers. Goro already records per-request
tokens, cost and user in its `requests` table and already shows the owner's
usage in its admin stats page. The missing piece is a client-API view of that
data and a pi-bar segment that renders it.

## Goals

- `GET /v1/usage` on Goro, authenticated with the same Bearer API key as
  `/v1/models`, returns the key owner's usage for the current UTC day.
- A `goro` segment in pi-bar showing `G$<cost> <tokens>` for today.
- No new pi-bar settings: reuse `pi-goro`'s stored login or the
  `GORO_URL`/`GORO_API_KEY` environment, default `https://localhost:8443/v1`.
- The segment is opt-in (`segments` must include `"goro"`), so the stock
  footer is unchanged for everyone else.

## Non-goals

- Per-model, per-key or per-day breakdowns, history, charts, or a standalone
  TUI. That was the earlier `goro-usage` idea; this is the one-number segment.
- Any pi-bar setting for the Goro URL or key.
- Changes to Goro's admin stats page or its existing storage queries.

## Approaches

1. **Scrape Goro's admin `/stats` page from pi-bar.** Needs a browser login
   session and CSRF handling, and breaks on every HTML change. Rejected.
2. **Read Goro's SQLite database from pi-bar.** Goro runs on another host or
   in Docker; the file is not on the laptop. Rejected.
3. **Add `GET /v1/usage` to Goro's proxy API and fetch it from a pi-bar
   segment.** Reuses the existing Bearer-key auth and the existing
   `DailyUsage(userID, days)` query; small on both sides. Chosen.

## Design

### Goro: `GET /v1/usage`

- Route registered on the proxy mux next to `/v1/models` and wrapped in
  `p.auth`.
- Handler resolves the key owner with `p.keyUser(r)`, calls
  `p.db.DailyUsage(user.ID, 1)` (one UTC day bucket, today, already padded)
  and returns:

```json
{
  "date": "2026-12-20",
  "requests": 12,
  "cost": 0.1234,
  "tokens": {
    "input": 1000,
    "output": 500,
    "cache_read": 20000,
    "cache_write": 50
  }
}
```

- `date` is the bucket label (`YYYY-MM-DD`, UTC). `cost` is the sum of
  recorded request costs; 0 when no request had a known price. Auth failures
  and internal errors use the existing OpenAI error envelope from `writeError`.
- Scope is the key owner (all of that user's keys and clients), matching what
  the user's own stats page shows.

### pi-bar: `goro` segment

- New `extensions/goro-usage.ts` holds config resolution, response parsing and
  the fetch; `extensions/status-bar.ts` holds the segment text and refresh
  wiring.
- Config: `ctx.modelRegistry.getProviderAuth("goro")` (what `pi-goro`'s
  `/login goro` stores) wins, then `process.env.GORO_URL` /
  `process.env.GORO_API_KEY`, then the default URL. No key means no fetch and
  the segment is hidden.
- Text: `G$0.12 1.2M` where the token figure is today's input + output + cache
  read + cache write; `G$0.00` when today has cost but no tokens; the segment
  is omitted when no usage has been fetched.
- Refresh: once at `session_start` (only when `"goro"` is in the segment list)
  and after every `turn_end`; one fetch in flight at a time. A failed fetch
  keeps the last good figure and never notifies or blocks the footer.
- `goro` is not in `DEFAULT_SEGMENTS`. It gets its own colour
  (`syntaxNumber`).

## Constraints

- Goro: `go test -race ./...`, `gofmt -l .`, `go vet ./...`, `golangci-lint`,
  `govulncheck`, `go build ./...`; add a CHANGELOG entry under Unreleased.
- pi-bar: `bun test` and `bun run typecheck` pass; no new dependencies or
  settings.
- Goro's `/v1/models` and existing stats page behavior must not change.
