# Audit filter and keyset paging Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Filter the audit view by user and model alias, and page through history with keyset cursors that stay stable as new requests arrive.

**Architecture:** `storage.ListRequests` gains optional alias and keyset-cursor predicates and over-fetches by one to detect an older page; `auditPage` parses `user`, `model`, `before`, `after` from the query and renders Older/Newer links carrying the full filter state.

**Tech Stack:** Go `html/template`, SQLite via `storage`, existing admin test fixtures.

**Spec:** `docs/superpowers/specs/2026-12-04-audit-filter-paging-design.md`

## Global Constraints

- SQLite, hand-rolled migrations in `storage.migrate`; `schema.sql` only creates missing tables.
- Ordering stays `ts DESC, id DESC`; page size 50; no count query.
- Regular users can never see another user's rows; an unknown `user` or `model` value filters to nothing rather than erroring.
- Server-rendered links only, no JS.
- Go gates before any claim: `gofmt -l .` (no output), `go vet ./...`, `golangci-lint run ./...`, `go test -race ./...`, `go build ./...`.

## Review Focus

- A `before`/`after` cursor naming a row deleted or never existing still returns the page that would follow it, rather than an error or an empty page — covered in Task 1's cursor tests.
- Requesting `after=<first row ever>` returns the first page with no Newer link, instead of an empty page or a link loop — covered in Task 2's edge tests.
- Filter values containing template-significant characters (`<`, `"`) render escaped in the form and links — covered in Task 2's escaping test.
- A regular user hand-crafting `?user=<other id>` still sees only their own rows — covered in Task 2's scope test.
- Two requests sharing a timestamp page without duplication or loss — covered in Task 1's tiebreak test.

---

### Task 1: Keyset query in storage

**Files:**
- Modify: `internal/storage/requests.go`
- Test: `internal/storage/requests_test.go`

**Interfaces:**
- Consumes: `formatTime`/`parseTime` in `internal/storage/storage.go`; existing `requests_test.go` helpers (`newTestDB`, `mustUser`, `mustModel`).
- Produces: `func (db *DB) ListRequests(userID int64, alias string, before time.Time, beforeID int64, limit int) ([]Request, error)` — zero `userID` means all users, empty `alias` means all models, zero `before` disables the cursor, returns at most `limit+1` rows newest-first. Existing callers (`internal/admin/audit.go`, `cmd/goro/main_test.go`, `internal/storage/requests_test.go`) move to the new signature.

- [ ] **Step 1: Write the failing tests**

```go
func TestListRequestsFiltersByAlias(t *testing.T) {
	// two models, one request each; ListRequests(0, "alias-a", zero, 0, 10) returns only alias-a.
}

func TestListRequestsKeysetPaging(t *testing.T) {
	// 5 requests with distinct timestamps; page 1 (limit 2) returns the 2 newest plus 1 extra;
	// page 2 with before=(page1[1].TS, page1[1].ID) returns rows 3-4 plus row 5 as the extra.
}

func TestListRequestsCursorSkipsNewArrivals(t *testing.T) {
	// take page 1, insert a newer row, re-request page 2 with the old cursor: page 2 is unchanged.
}

func TestListRequestsSameTimestampTiebreak(t *testing.T) {
	// 3 rows sharing one TS; paging by 2s returns all 3 exactly once across two pages.
}
```

Keep each test to the arrange/act/assert above using the existing helpers; exact row counts as stated.

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./internal/storage/ -run 'TestListRequests' -count=1 -v`
Expected: FAIL — `ListRequests` has no such signature (compile error naming the new parameters).

- [ ] **Step 3: Implement the new `ListRequests` in `internal/storage/requests.go`**

Optional `AND user_id = ?`, `AND alias = ?`, and `AND (ts, id) < (?, ?)` clauses over the existing `ORDER BY ts DESC, id DESC LIMIT ?` with `limit+1` as the bound. Update the two non-test callers to the new signature with zero-value extras (same result as today).

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test ./internal/storage/ -run 'TestListRequests|TestInsertAndList' -count=1 -v`
Expected: PASS, including the pre-existing `TestInsertAndList` (updated call sites).

- [ ] **Step 5: Run the full storage suite and commit**

Run: `go test -race ./internal/storage/ -count=1`
Expected: PASS.

```bash
git add internal/storage/requests.go internal/storage/requests_test.go internal/admin/audit.go cmd/goro/main_test.go
git commit -m "feat(storage): filter audit reads by alias with keyset paging"
```

### Task 2: Audit page filters and Older/Newer links

**Files:**
- Modify: `internal/admin/audit.go`, `internal/admin/templates/audit.html`
- Test: `internal/admin/audit_test.go`

**Interfaces:**
- Consumes: Task 1's `ListRequests(userID, alias, before, beforeID, limit)`; `ListModels(false)` for the admin dropdown; the key owner's grant (via `storage.User.AllowedModels`, nil = all) for the regular-user dropdown; `auditData` extended with `Model string`, `HasOlder bool`, `OlderURL, NewerURL string`.
- Produces: rendered `/audit` honoring `?user=&model=&before=&after=`; filter form preserving values; Older/Newer links carrying the full state.

- [ ] **Step 1: Write the failing tests**

```go
func TestAuditFiltersByModel(t *testing.T) {
	// admin seeds two aliases; GET /audit?model=up/model-a shows only alias-a rows and the form keeps model-a selected.
}

func TestAuditCombinesUserAndModelFilters(t *testing.T) {
	// two users x two aliases; GET /audit?user=<bob>&model=<alias-b> shows only bob's alias-b rows.
}

func TestAuditPagesWithKeyset(t *testing.T) {
	// 55 rows; page 1 shows 50 with an Older link and no Newer link; following Older shows the remaining 5 with a Newer link back; re-fetching page 2 after inserting a newer row returns the same 5.
}

func TestAuditIgnoresBadCursor(t *testing.T) {
	// GET /audit?before=junk returns page 1 with an Older link.
}

func TestAuditUserCannotEscapeScope(t *testing.T) {
	// bob GETs /audit?user=<admin id>: sees only bob's rows.
}
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./internal/admin/ -run 'TestAuditFiltersByModel|TestAuditCombinesUserAndModelFilters|TestAuditPagesWithKeyset|TestAuditIgnoresBadCursor|TestAuditUserCannotEscapeScope' -count=1 -v`
Expected: FAIL — no `model` param, no Older/Newer links.

- [ ] **Step 3: Implement `auditPage` parsing, cursors, and links in `internal/admin/audit.go`**

Parse `user` (admin only), `model`, `before`/`after` cursors; zero-value extras preserve today's behavior. `before`/`after` encode `RFC3339Nano,ts + ,id`; unparseable cursors are ignored. `after=<first row of page>` lists newest-down-to that row (Newer); `before=<last row shown>` continues older (Older). Fetch `pageSize+1` (pageSize 50, keep next to `auditLimit`), trim to 50 for display, set `HasOlder`. Newer appears whenever a cursor is active; Older when the extra row came back. Model dropdown: `ListModels(false)` aliases for admins; grant-filtered enabled aliases for regular users.

- [ ] **Step 4: Update `internal/admin/templates/audit.html`**

Model `<select>` next to the user one (form visible to regular users too, minus the user dropdown); Older/Newer links below the table resending `user`+`model`+cursor; lede "the last 200 are shown" becomes per-page wording. Escape all values through the template as today.

- [ ] **Step 5: Run tests to verify they pass**

Run: `go test ./internal/admin/ -run 'TestAudit' -count=1 -v`
Expected: PASS, including pre-existing `TestAuditScopesRowsByUser`, `TestAuditCostColumnBlankWhenUnknown`, `TestAuditGroupsThousands`, `TestAuditTimestampShowsSeconds`.

- [ ] **Step 6: Run the gates and commit**

Run: `gofmt -l .`, `go vet ./...`, `golangci-lint run ./...`, `go test -race ./internal/admin/ ./internal/storage/ -count=1`, `go build ./...`
Expected: all green.

```bash
git add internal/admin/audit.go internal/admin/templates/audit.html internal/admin/audit_test.go docs/superpowers/specs/2026-12-04-audit-filter-paging-design.md
git commit -m "feat(admin): filter audit by user and model with keyset paging"
```
