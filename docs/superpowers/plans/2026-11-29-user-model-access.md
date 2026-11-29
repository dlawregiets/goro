# Per-user model access Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Let an admin restrict a user to a chosen set of exposed model aliases, enforced in the proxy API, with every model allowed by default.

**Architecture:** One nullable JSON column on `users`; `nil` means every model. The proxy filters `/v1/models` and turns a non-granted alias into the existing `model_not_found` 404. A per-user admin page edits the set.

**Tech Stack:** Go 1.27, SQLite (modernc.org/sqlite), `html/template`, `net/http` ServeMux.

**Spec:** `docs/superpowers/specs/2026-11-29-user-model-access-design.md`

## Global Constraints

- NULL / `nil` means "every model". A JSON `[]` / empty non-nil slice means "none".
- Existing and future users default to unrestricted; no behaviour change on upgrade.
- Rejection wording is unchanged: `404` with code `model_not_found`.
- Follow the existing storage/admin/proxy file conventions; no new dependencies.

## Review Focus

- A user granted nothing must still be denied (`[]` must not read as NULL).
- A user whose grant list names a model disabled by the admin must lose access to it.
- Deleting a provider cascade-deletes its models; grant lists may name dead aliases and must not error.
- Grant check must run on the alias the client sent, not the upstream id.
- `/v1/models` and `/v1/chat/completions` must agree on what is allowed.

---

### Task 1: Storage — grant column and accessors

**Files:**
- Modify: `internal/storage/schema.sql` (users table), `internal/storage/storage.go` (`migrate`), `internal/storage/users.go`, `internal/storage/sessions.go`
- Test: `internal/storage/users_test.go`

**Interfaces:**
- Produces:
  - `type User struct { …; AllowedModels []string }` — `nil` = every model.
  - `func (db *DB) SetUserAllowedModels(id int64, aliases []string) error`
  - `func (db *DB) UserByID(id int64) (User, error)`

- [ ] **Step 1: Write the failing test**

```go
// internal/storage/users_test.go
func TestUserAllowedModels(t *testing.T) {
	db := newTestDB(t)
	u, err := db.CreateUser("dana", "hash", "user")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	got, err := db.UserByID(u.ID)
	if err != nil || got.AllowedModels != nil {
		t.Fatalf("fresh user = %+v, %v; want nil AllowedModels", got, err)
	}

	if err := db.SetUserAllowedModels(u.ID, []string{"fast", "big"}); err != nil {
		t.Fatalf("SetUserAllowedModels: %v", err)
	}
	if got, _ = db.UserByUsername("dana"); !slices.Equal(got.AllowedModels, []string{"fast", "big"}) {
		t.Fatalf("AllowedModels = %v, want [fast big]", got.AllowedModels)
	}

	// An empty grant list is a real setting, not "unrestricted".
	if err := db.SetUserAllowedModels(u.ID, []string{}); err != nil {
		t.Fatalf("SetUserAllowedModels empty: %v", err)
	}
	if got, _ = db.UserByID(u.ID); got.AllowedModels == nil || len(got.AllowedModels) != 0 {
		t.Fatalf("empty grant = %#v, want non-nil empty", got.AllowedModels)
	}

	users, err := db.ListUsers()
	if err != nil || len(users) != 1 || users[0].AllowedModels == nil {
		t.Fatalf("ListUsers = %+v, %v", users, err)
	}

	token, err := db.CreateSession(u.ID)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if got, err = db.SessionUser(token); err != nil || got.AllowedModels == nil {
		t.Fatalf("SessionUser = %+v, %v", got, err)
	}

	if err := db.SetUserAllowedModels(u.ID, nil); err != nil {
		t.Fatalf("SetUserAllowedModels nil: %v", err)
	}
	if got, _ = db.UserByID(u.ID); got.AllowedModels != nil {
		t.Fatalf("after clearing: %#v, want nil", got.AllowedModels)
	}
}
```

Also replace the `got != user` struct comparison in `TestUserCRUD` (User now holds a slice, so `!=` stops compiling) with field-wise checks.

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/storage -run TestUserAllowedModels`
Expected: FAIL, `SetUserAllowedModels`/`UserByID` undefined (and `TestUserCRUD` build error).

- [ ] **Step 3: Implement**

- `users.allowed_models TEXT` in `schema.sql` and an `ALTER TABLE users ADD COLUMN allowed_models TEXT` step in `migrate`, bumping `user_version` to 5.
- `User.AllowedModels []string`, filled by a shared `scanUser(rowScanner) (User, error)` used by `UserByUsername`, `ListUsers`, `UserByID` and `SessionUser`.
- Decode: NULL → nil; otherwise `json.Unmarshal` (JSON `[]` yields a non-nil empty slice).
- `encodeAliases(aliases []string) (sql.NullString, error)`: `nil` → invalid NullString, anything else → `json.Marshal`. Do **not** reuse `encodeAllowlist`; it collapses an empty list to NULL.
- `SetUserAllowedModels` is an `UPDATE` plus `requireAffected`.

- [ ] **Step 4: Run tests**

Run: `go test ./internal/storage`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/storage && git commit -m "feat: store per-user model access"
```

### Task 2: Proxy — enforce the grant

**Files:**
- Modify: `internal/proxy/proxy.go`, `internal/proxy/completions.go`
- Test: `internal/proxy/proxy_test.go` (list) and `internal/proxy/completions_test.go` (route)

**Interfaces:**
- Consumes: `storage.UserByID`, `storage.User.AllowedModels`.
- Produces: `func modelAllowed(alias string, allowed []string) bool`; `func (p *Proxy) route(alias string, user storage.User) (storage.Model, storage.Provider, error)`.

- [ ] **Step 1: Write the failing tests**

```go
// internal/proxy/proxy_test.go — the fixture's user is "alice".
func TestListModelsHonoursUserGrant(t *testing.T) {
	f := newFixture(t)
	f.addModel(t, "up/allowed", true)
	f.addModel(t, "up/hidden", true)
	alice, err := f.db.UserByUsername("alice")
	if err != nil {
		t.Fatalf("UserByUsername: %v", err)
	}
	if err := f.db.SetUserAllowedModels(alice.ID, []string{"up/allowed"}); err != nil {
		t.Fatalf("SetUserAllowedModels: %v", err)
	}

	resp, err := f.get(t, "/v1/models", f.key)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()
	var out struct {
		Data []struct{ ID string } `json:"data"`
	}
	if err := json.Unmarshal(mustRead(t, resp), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(out.Data) != 1 || out.Data[0].ID != "up/allowed" {
		t.Fatalf("models = %+v, want only up/allowed", out.Data)
	}
}

func TestChatCompletionsRejectsNonGrantedAlias(t *testing.T) {
	f := newFixture(t)
	u := newUpstream(t, http.StatusOK, upstreamOK)
	p := f.addProvider(t, u)
	if _, err := f.db.CreateModel(p.ID, "m", "up/m", nil); err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	alice, _ := f.db.UserByUsername("alice")
	// Granting an unrelated alias leaves up/m out of reach.
	if err := f.db.SetUserAllowedModels(alice.ID, []string{"other"}); err != nil {
		t.Fatalf("SetUserAllowedModels: %v", err)
	}

	resp, err := f.post(t, "/v1/chat/completions", completionBody)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	body := string(mustRead(t, resp))
	if resp.StatusCode != http.StatusNotFound || !strings.Contains(body, "model_not_found") {
		t.Fatalf("status = %d body = %s, want 404 model_not_found", resp.StatusCode, body)
	}
	if u.callCount != 0 {
		t.Fatalf("upstream called %d times for a non-granted model", u.callCount)
	}
}
```

(`mustRead` = existing read-all helper if one exists; otherwise `io.ReadAll` inline. `addModel` already exists in `proxy_test.go`.)

- [ ] **Step 2: Run to verify failure**

Run: `go test ./internal/proxy -run 'Grant|NonGranted'`
Expected: FAIL — the hidden alias is listed / the request reaches the upstream.

- [ ] **Step 3: Implement**

- `modelAllowed(alias string, allowed []string) bool` — `allowed == nil || slices.Contains(allowed, alias)`.
- `route` takes the user and returns `storage.ErrNotFound` when `!model.Enabled || !modelAllowed(model.Alias, user.AllowedModels)`.
- `listModels` reads the key owner via `p.db.UserByID(apiKeyFrom(r).UserID)` and skips aliases `modelAllowed` rejects; a lookup error is the existing 500.
- `chatCompletions` fetches the same user once and passes it to `route`.

- [ ] **Step 4: Run tests**

Run: `go test ./internal/proxy`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/proxy && git commit -m "feat: enforce per-user model access in the proxy"
```

### Task 3: Admin UI — grant page

**Files:**
- Create: `internal/admin/templates/user-models.html`
- Modify: `internal/admin/users.go`, `internal/admin/admin.go` (routes, `flashes`), `internal/admin/templates/users.html`
- Test: `internal/admin/users_test.go`

**Interfaces:**
- Consumes: `storage.SetUserAllowedModels`, `storage.UserByID`.
- Produces: routes `GET|POST /admin/users/{id}/models`; flash code `models-saved`.

- [ ] **Step 1: Write the failing test**

```go
func TestAdminSetsUserModelAccess(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "pw")
	bob := f.addUser(t, "bob", "pw", "user")
	p, err := f.db.ProviderBySlug("up") // or whatever the providers test fixture creates
	// create one provider and two models directly:
	// f.db.CreateProvider(storage.Provider{Name:"Up", Slug:"up", BaseURL:"http://127.0.0.1:1", Kind:"openai", APIKeyEnc: sealed})
	for _, alias := range []string{"fast", "big"} {
		if _, err := f.db.CreateModel(p.ID, alias, alias, nil); err != nil {
			t.Fatalf("CreateModel %s: %v", alias, err)
		}
	}

	adminSession := f.login(t, "admin", "pw")
	page := f.body(t, f.get(t, "/admin/users/"+itoa(bob.ID)+"/models", adminSession))
	if !strings.Contains(page, "fast") || !strings.Contains(page, "big") {
		t.Fatalf("grant page does not list the aliases: %s", page)
	}

	token := f.csrfFromGET(t, "/admin/users/"+itoa(bob.ID)+"/models", adminSession)
	resp := f.post(t, "/admin/users/"+itoa(bob.ID)+"/models",
		url.Values{"csrf_token": {token}, "model": {"big"}}, adminSession)
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("save status = %d, want 303", resp.StatusCode)
	}
	got, err := f.db.UserByID(bob.ID)
	if err != nil || !slices.Equal(got.AllowedModels, []string{"big"}) {
		t.Fatalf("grant = %v, %v; want [big]", got.AllowedModels, err)
	}

	// "may use every model" clears the restriction.
	token = f.csrfFromGET(t, "/admin/users/"+itoa(bob.ID)+"/models", adminSession)
	resp2 := f.post(t, "/admin/users/"+itoa(bob.ID)+"/models",
		url.Values{"csrf_token": {token}, "all_models": {"1"}}, adminSession)
	resp2.Body.Close()
	if got, _ := f.db.UserByID(bob.ID); got.AllowedModels != nil {
		t.Fatalf("after all_models: %#v, want nil", got.AllowedModels)
	}

	// A regular user cannot reach it.
	bobSession := f.login(t, "bob", "pw")
	denied := f.get(t, "/admin/users/"+itoa(bob.ID)+"/models", bobSession)
	denied.Body.Close()
	if denied.StatusCode != http.StatusForbidden {
		t.Fatalf("regular user grant page status = %d, want 403", denied.StatusCode)
	}
}
```

- [ ] **Step 2: Run to verify failure**

Run: `go test ./internal/admin -run TestAdminSetsUserModelAccess`
Expected: FAIL — 404 on the new route.

- [ ] **Step 3: Implement**

- Register both routes under `requireAdmin`.
- `userModelsPage`: load the user and every model via `ListModels(false)`, build `[]userModelRow{Alias string; Enabled, Granted bool}` (`Granted` = `modelAllowed` semantics: `user.AllowedModels == nil` → all ticked; else `slices.Contains`), render `user-models.html`.
- `saveUserModels`: `all_models` non-empty → `SetUserAllowedModels(id, nil)`; otherwise `aliases := append([]string{}, r.PostForm["model"]...)` filtered for blanks → set. Redirect `okWith("/admin/users", "models-saved")`.
- `flashes["models-saved"] = "Model access saved."`
- Template: hidden CSRF, a "may use every model" checkbox (`all_models`), one `model` checkbox per row (disabled ones marked), submit; the "all" checkbox is a server-side override, no JS.
- `users.html`: add a `models` link in each row, before Reset.

- [ ] **Step 4: Run tests**

Run: `go test ./internal/admin`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/admin && git commit -m "feat: admin page for per-user model access"
```

### Task 4: Docs

**Files:**
- Modify: `README.md` (Roles section), `CHANGELOG.md` (`## [Unreleased] / ### Added`)

- [ ] **Step 1: Edit the README Roles section** — replace "Everyone sees the same model catalog." with a line saying each user may use every exposed model unless an admin restricts them on *users → models*, and that a restricted user's key gets `model_not_found` for an alias outside the grant.
- [ ] **Step 2: Add a CHANGELOG entry** under Unreleased / Added: admins can restrict a user to a subset of exposed models; everyone else keeps the full list.
- [ ] **Step 3: Verify the whole suite**

Run: `go build ./... && go vet ./... && go test ./...`
Expected: PASS.

- [ ] **Step 4: Commit**

```bash
git add README.md CHANGELOG.md docs && git commit -m "docs: per-user model access"
```
