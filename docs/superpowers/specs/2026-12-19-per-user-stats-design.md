# Per-user stats for admins design

## Intent

Admins see usage charts for the whole instance on `/stats` and can filter the
audit log by user, but they cannot see one account's charts and totals without
reading rows one by one. They want to look at a single user's stats (for
example, each kid's spending). A table of all users on `/stats` would grow with
the user list and crowd the page once the instance has more than a handful of
accounts.

## Goals

- An admin-only user picker on `/stats`: "All users" (the default) or one
  account.
- Picking a user scopes the totals and charts to that account and names the
  user in the page lede ("for dave" instead of "across all users").
- Range buttons keep the picked user, and the user form keeps the picked range.
- Each row on `/admin/users` links to that user's stats page.

## Non-goals

- No side-by-side per-user table, and no new admin page.
- No change to `/audit` filters, the dashboard, provider pages, or proxy.
- No change to how disabled users are listed or kept in history: they stay in
  the picker and remain selectable.

## Constraints

- Reuse the existing user-scoped reads `DailyUsage(userID, days)`,
  `HourlyUsage(userID, hours)` and `TotalUsage(userID)`; no schema change and no
  new storage query.
- Regular users keep seeing only their own stats. A hand-crafted `?user=`
  never widens or changes their scope. An unparseable or unknown user value
  matches no rows rather than erroring or falling back to all users (same rule
  as `/audit`).
- Server-rendered GET form only, no JS.
- Range slugs stay `14h`, `14d`, `30d`, `forever`; a missing or hand-edited
  range still falls back to `14d`.

## Approaches considered

1. **Per-user table on `/stats`** — one `GROUP BY user_id` query and a table
   under the charts. Rejected: it grows with the user list and clutters the
   page, which is exactly the concern the admin raised.
2. **User dropdown on `/stats` plus a link from `/admin/users` (chosen)** —
   reuses the dropdown pattern `/audit` already has, costs one `ListUsers`
   read per admin page view, and adds no new page or layout. Scales to any
   number of users.
3. **Separate `/admin/stats` page** — duplicates the `/stats` layout and range
   logic for no gain. Rejected.

## Design

- `statsPage` (`internal/admin/audit.go`): for an admin, `?user=` sets the
  scope. Empty = all users (scope 0). A parseable positive id = that user's id.
  Unparseable = scope -1, which matches no row. Regular users ignore the
  parameter and scope to their own id as today. The picked user's name comes
  from one `ListUsers` call; an id that names no user is labelled "unknown
  user".
- `statsData` gains the admin-only picker list, the raw `user` filter for
  links, and the picked user's label for the lede (`""` when showing all
  users). Range links append `&user=<filter>` when a filter is active. The
  picker is a GET form to `/stats` with a hidden `range` input and a `show`
  submit button, matching the `/audit` filter form.
- `templates/stats.html`: the form renders only for admins; the lede reads
  "across all users", "for <username>" or "for unknown user" for admins, and
  stays unchanged for regular users.
- `templates/users.html`: a `stats` link to `/stats?user=<id>` next to the
  existing `models` link on each row.

## Left to the builder

- Whether `UserFilter` is carried as the raw query string or a normalised
  decimal id; keep the selected-option comparison the same way `/audit` does
  it (`eq $.Data.Scope (printf "%d" .ID)`).
- Wording of the picker's submit button; `show` matches the short lowercase
  buttons elsewhere.
