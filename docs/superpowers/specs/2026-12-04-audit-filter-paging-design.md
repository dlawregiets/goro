# Audit filter and keyset paging design

## Intent

The audit view is capped at the newest 200 rows with only a user filter for
admins. On a busy proxy the rows an admin is looking for scroll away, and a
model filter does not exist at all. An admin (or a user scoping their own
traffic) wants to filter by user, by model alias, or both, and page back
through history without rows shifting under them as new requests land.

## Goals

- Filter form gains a model dropdown (exposed aliases) next to the user
  dropdown; both may be combined. Regular users see the same form minus the
  user dropdown, scoped to their own rows and their granted aliases.
- Pages of 50 rows, newest first, with Older / Newer links that carry the
  filters in the query string. New arrivals do not move rows between pages:
  each page continues from the last row shown.
- First page URL stays `/audit` with only filter params, so existing links
  and the nav entry keep working.

## Non-goals

- No "new rows arrived" notice (option 2 from the approaches message).
- No text search, status or cost filters.
- No change to the row columns beyond the seconds the audit view already shows
  (delivered on this branch; `fix/audit-timestamp-seconds` carries the same
  change separately and becomes redundant when this branch merges).

## Constraints

- SQLite; `storage.ListRequests` is the only audit read; ordering stays
  `ts DESC, id DESC` so equal timestamps keep a stable tiebreak.
- Regular users can never see another user's rows; an unknown `user` or
  `model` value filters to nothing rather than erroring.
- Server-rendered links only, matching the existing admin pages. No JS.

## Approaches considered

1. **Keyset paging, cursor in the URL (chosen).** The Older link carries
   `before=<ts>,<id>` of the last row shown; the query adds
   `(ts, id) < (before_ts, before_id)` under the same ordering. New rows
   land above page one and never shift a settled page. Newer links walk
   the saved cursor trail, also in the query string, so URLs stay
   shareable and the back button works.
2. **Offset `?page=N`.** One integer, trivial template, but inserts shift
   every later page: rows repeat or vanish while browsing a live log.
   Rejected for exactly the reason the request names.

## Design

- `storage.ListRequests(userID int64, alias string, before time.Time,
  beforeID int64, limit int)`:
  optional `AND user_id = ?`, `AND alias = ?`, and
  `AND (ts, id) < (?, ?)` clauses over the existing ordering; fetch
  `limit+1` rows so the page knows an older page exists without a count
  query. No count query at all: page numbers are meaningless on a moving
  log, only Older / Newer.
- `auditPage` parses `user`, `model`, `before` (`RFC3339Nano,ts + ,id`);
  an unparseable cursor is ignored (first page). The Newer side replays
  the trail: `after` holds the first row of the current page, and
  requesting it lists newest-down-to that row. Filter changes drop both
  cursors.
- Model dropdown source: `ListModels(false)` for admins, the key owner's
  grant-filtered aliases for regular users (nil grant = all enabled).
- Template: the filter form shows both dropdowns (user dropdown stays
  admin-only); below the table, Older appears when `limit+1` rows came
  back, Newer whenever a cursor is active. Both links resend the filters.
  The "last 200 are shown" lede becomes a "50 per page" note.

## Left to the builder

- Exact cursor encoding (`before=<ts>,<id>` pairs vs opaque token) and
  page-size constant name; keep the constant next to `auditLimit`.
- Whether `ListRequests` keeps its old signature via a wrapper or every
  caller moves to the new one (only the audit page calls it today).
