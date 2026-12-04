# Upstream model filter Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Filter the "Available upstream" list on the provider models page by typing part of a model ID.

**Architecture:** Server-rendered page gains a search box and `data-model-id` row hooks; a small script in the existing `layout.html` footer block hides non-matching rows client-side.

**Tech Stack:** Go `html/template`, vanilla JS in `internal/admin/templates/layout.html`, existing admin test fixtures.

**Spec:** `docs/superpowers/specs/2026-12-04-upstream-model-filter-design.md`

## Global Constraints

- SQLite, hand-rolled migrations in `storage.migrate`; `schema.sql` only creates missing tables.
- Match model ID substring only, case-insensitively; no server-side filtering, no fuzzy matching.
- Without JS the full list renders unchanged.
- Go gates before any claim: `gofmt -l .` (no output), `go vet ./...`, `golangci-lint run ./...`, `go test -race ./...`, `go build ./...`.

## Review Focus

- Typing filters only the upstream list, never the exposed-aliases list — covered in Task 2's DOM-hook scoping test.
- A query matching none of the snapshot models shows the empty note rather than a blank page — covered in Task 1's template test.
- Open rows stay usable after filtering (no forced close) — pinned by the Task 1 assertion that filtering hooks do not touch the `<details open>` attribute.

---

### Task 1: Search hooks on the upstream list

**Files:**
- Modify: `internal/admin/templates/models.html`
- Test: `internal/admin/providers_test.go`

**Interfaces:**
- Consumes: `setupProviders(t, f, upstream)` and `devSnapshot` in `internal/admin/providers_test.go`; `f.body`, `f.get` fixture helpers.
- Produces: rendered models page containing `id="upstream-filter"`, `id="upstream-count"`, `id="upstream-empty"`, and one `data-model-id="<id>"` per upstream row inside the Available-upstream `.mlist`.

- [ ] **Step 1: Write the failing test**

```go
func TestModelsPageHasUpstreamFilter(t *testing.T) {
	f := newFixture(t)
	upstream := devServer(t)
	session, token := setupProviders(t, f, upstream)

	resp := f.post(t, "/admin/providers", url.Values{
		"csrf_token": {token}, "dev_id": {"openrouter"}, "api_key": {"sk"},
	}, session)
	resp.Body.Close()
	providers, _ := f.db.ListProviders()

	page := f.body(t, f.get(t, "/admin/providers/"+itoa(providers[0].ID)+"/models", session))
	for _, want := range []string{
		`id="upstream-filter"`,
		`id="upstream-count"`,
		`id="upstream-empty"`,
		`data-model-id="z-ai/glm-4.6"`,
		`data-model-id="z-ai/glm-4.5"`,
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("models page lacks %q", want)
		}
	}
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/admin/ -run TestModelsPageHasUpstreamFilter -count=1 -v`
Expected: FAIL listing the missing hooks.

- [ ] **Step 3: Add the search box, count, empty note, and row hooks in `internal/admin/templates/models.html`**

Exact additions: `<label for="upstream-filter">`, `<input type="search" id="upstream-filter">`, `<p id="upstream-count">`, `<p id="upstream-empty" hidden>`, all above the Available-upstream `.mlist`; add `data-model-id="{{.ID}}"` to each upstream `<details>` only. Keep the exposed-aliases `.mlist` and the typed-ID form untouched.

- [ ] **Step 4: Run test to verify it passes**

Run: `go test ./internal/admin/ -run TestModelsPageHasUpstreamFilter -count=1 -v`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/admin/templates/models.html internal/admin/providers_test.go docs/superpowers/specs/2026-12-04-upstream-model-filter-design.md
git commit -m "feat(admin): add search hooks to upstream model list"
```

### Task 2: Client-side filtering script

**Files:**
- Modify: `internal/admin/templates/layout.html`
- Test: manual browser check (no JS test harness in repo)

**Interfaces:**
- Consumes: the Task 1 hooks (`upstream-filter`, `upstream-count`, `upstream-empty`, `data-model-id` inside the Available-upstream `.mlist`).
- Produces: typing narrows visible upstream rows by ID substring (case-insensitive); the count reads "showing N of M"; the empty note shows only when N is 0; clearing restores all rows.

- [ ] **Step 1: Write the manual check**

With the dev server fixture page open (or the live admin page on a provider with several upstream models): type `glm` and confirm only `z-ai/glm-*` rows show with a matching count; type a string matching nothing and confirm the empty note appears; clear the box and confirm all rows return.

- [ ] **Step 2: Run the check to verify it fails**

Run: perform the check above on the unmodified page.
Expected: FAIL — no filter box exists.

- [ ] **Step 3: Implement `filterUpstreamModels()` in `internal/admin/templates/layout.html`**

Follow the `addHeaderRow(button)` pattern: a function in the existing footer `<script>`, wired via `oninput`/`addEventListener`, guarded so pages without the filter elements are unaffected, scoping row selection to the Available-upstream `.mlist` only. No new dependencies.

- [ ] **Step 4: Run the check to verify it passes**

Run: repeat the Step 1 check.
Expected: PASS on all three cases.

- [ ] **Step 5: Run the gates and commit**

Run: `gofmt -l .`, `go vet ./...`, `golangci-lint run ./...`, `go test -race ./internal/admin/ -count=1`, `go build ./...`
Expected: all green.

```bash
git add internal/admin/templates/layout.html
git commit -m "feat(admin): filter upstream models by ID as you type"
```
