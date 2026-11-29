# Per-user model access

## Intent

Today every enabled model alias is usable by anybody holding a valid API key: the
proxy never looks at who the key belongs to. An admin running Goro for a team
wants to give some people only a subset of the exposed aliases (a cheap model
for a contractor, say) while everyone else keeps the full list.

## Goals

- An admin can restrict one user to a chosen set of exposed aliases.
- Unrestricted stays the default, for every existing user and every new one, so
  an upgrade never breaks a working harness.
- A restricted user cannot use an alias they were not granted: `/v1/models`
  omits it and `/v1/chat/completions` answers `404 model_not_found`, the same
  answer an unknown alias gets, so the alias list does not leak.

## Non-goals

- Model access per API key. A user has one grant set, whatever keys they issue.
- Groups, roles or quotas. `users.role` keeps meaning "can administer Goro".
- Admin exemption. An admin's own proxy key obeys their grant list like anyone
  else's; the default (unrestricted) means admins are unaffected in practice.

## Constraints

- SQLite, hand-rolled migrations in `storage.migrate`; `schema.sql` only creates
  missing tables.
- "All models" and "no models" must be distinguishable, since granting nothing
  is a legitimate setting.

## Approaches considered

1. **`users.allowed_models` TEXT, JSON array, NULL = all models.** Chosen. Same
   encoding as the existing `models.allowlist` column, so `scanModel`'s pattern
   carries over, no join table, one migration line. Cost: if a model is deleted
   and a new one later takes its alias, the old grant comes back silently;
   stale aliases otherwise never match anything.
2. **`user_models` join table plus a `models_restricted` flag on `users`.** More
   relational, cascades on delete, but two schema objects and a flag that only
   exists to tell "all" from "none".
3. **Deny-list table.** Zero rows means all, new models auto-allowed, but the UI
   reads backwards and "nothing allowed" needs a sentinel.

## Design

- Schema: `users.allowed_models TEXT` added to `schema.sql` and to `migrate`
  (bump `user_version` to 5). NULL means every model.
- `storage.User` gains `AllowedModels []string`; `nil` means unrestricted, an
  empty non-nil slice means none. Three queries (`UserByUsername`, `ListUsers`,
  `SessionUser`) select the column through one shared scanner. New
  `SetUserAllowedModels(id, aliases)` writes it: `nil` → NULL, otherwise JSON
  (so `[]` round-trips as "none"). Dedicated decode because the existing
  `encodeAllowlist` collapses an empty list into NULL.
- `storage.UserByID(id)` is added so the proxy can read a key owner's grant
  without a session.
- Proxy: both handlers resolve the user from the key's `UserID`.
  `listModels` filters through one `allowed(alias)` helper; `chatCompletions`
  turns a non-granted alias into the existing `model_not_found` error.
- Admin UI: on `/admin/users`, each row gets a `models` link to
  `/admin/users/{id}/models` (GET renders, POST saves), which lists every
  exposed alias — disabled ones included, so saving does not drop grants for a
  temporarily disabled model — with a per-alias checkbox and a "may use every
  model" checkbox that wins when ticked. Unchecking everything else saves `[]`.
  New flash code `models-saved`.
- Docs: README's admin/users paragraph and a CHANGELOG entry.

## Left to the builder

- Whether the grant page lists disabled aliases with a "disabled" marker (yes)
  and how to word the "all models" checkbox.
- Test coverage: storage round-trip of all/none/some, proxy 404 + filtered
  `/v1/models` for a restricted key, admin save from the new page.
