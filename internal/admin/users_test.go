package admin

import (
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dlawregiets/goro/internal/storage"
)

// addUser creates a user directly so tests can log in as a non-admin.
func (f *fixture) addUser(t *testing.T, username, password, role string) storage.User {
	t.Helper()
	hash, err := bcryptHash(password)
	if err != nil {
		t.Fatalf("bcryptHash: %v", err)
	}
	u, err := f.db.CreateUser(username, hash, role)
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	return u
}

func (f *fixture) body(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return string(b)
}

// TestAdminCannotDisableItself pins the one lockout the panel could cause: the
// signed-in admin gets no toggle on its own row, and a hand-made POST is refused
// before the account is touched.
func TestAdminCannotDisableItself(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "admin-password-1")
	session := f.login(t, "admin", "admin-password-1")
	token := f.csrfFromGET(t, "/admin/users", session)

	admin, err := f.db.UserByUsername("admin")
	if err != nil {
		t.Fatalf("UserByUsername: %v", err)
	}

	resp := f.post(t, "/admin/users/"+itoa(admin.ID)+"/toggle", url.Values{"csrf_token": {token}, "disabled": {"1"}}, session)
	body := f.body(t, resp)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("self toggle status = %d, want 400; body %s", resp.StatusCode, body)
	}
	if !strings.Contains(body, "You cannot change your own account status.") {
		t.Fatalf("self toggle lost its message: %s", body)
	}
	after, err := f.db.UserByID(admin.ID)
	if err != nil {
		t.Fatalf("UserByID: %v", err)
	}
	if after.Disabled {
		t.Fatal("admin disabled its own account")
	}

	page := f.body(t, f.get(t, "/admin/users", session))
	if strings.Contains(page, "/admin/users/"+itoa(admin.ID)+"/toggle") {
		t.Fatal("users page offers a toggle for the signed-in admin")
	}
	if !strings.Contains(page, "current user") {
		t.Fatal("signed-in admin row is not marked as the current user")
	}
}

func TestUsersPageRequiresAdmin(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "pw-long-enough")
	f.addUser(t, "bob", "pw-long-enough", "user")

	adminSession := f.login(t, "admin", "pw-long-enough")
	if resp := f.get(t, "/admin/users", adminSession); resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		t.Fatalf("admin /admin/users status = %d, want 200", resp.StatusCode)
	} else {
		resp.Body.Close()
	}

	userSession := f.login(t, "bob", "pw-long-enough")
	resp := f.get(t, "/admin/users", userSession)
	body := f.body(t, resp)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("regular user /admin/users status = %d, want 403; body %s", resp.StatusCode, body)
	}
	if strings.Contains(body, "bob") && strings.Contains(body, "<table") {
		t.Fatal("regular user received the user list")
	}

	token := f.csrfFromGET(t, "/", userSession)
	resp2 := f.post(t, "/admin/users", url.Values{
		"csrf_token": {token}, "username": {"eve"}, "password": {"pw-long-enough"}, "role": {"admin"},
	}, userSession)
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusForbidden {
		t.Fatalf("regular user create status = %d, want 403", resp2.StatusCode)
	}
	if _, err := f.db.UserByUsername("eve"); err == nil {
		t.Fatal("regular user created an account")
	}
}

func TestAdminCreatesAndDisablesUsers(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "pw-long-enough")
	adminSession := f.login(t, "admin", "pw-long-enough")
	token := f.csrfFromGET(t, "/admin/users", adminSession)

	resp := f.post(t, "/admin/users", url.Values{
		"csrf_token": {token}, "username": {"carol"}, "password": {"carol-password-1"}, "role": {"user"},
	}, adminSession)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("create user status = %d, want 303; body %s", resp.StatusCode, f.body(t, resp))
	}

	carol, err := f.db.UserByUsername("carol")
	if err != nil {
		t.Fatalf("UserByUsername carol: %v", err)
	}
	if carol.Role != "user" || carol.PasswordHash == "carol-password-1" {
		t.Fatalf("carol = %+v", carol)
	}

	// Duplicate usernames are rejected with a re-rendered form.
	resp2 := f.post(t, "/admin/users", url.Values{
		"csrf_token": {token}, "username": {"carol"}, "password": {"x"}, "role": {"user"},
	}, adminSession)
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusBadRequest {
		t.Fatalf("duplicate status = %d, want 400", resp2.StatusCode)
	}

	// A browser session and an API key must both stop working at disable time.
	bobSession := f.login(t, "carol", "carol-password-1")
	_, plaintext, err := f.db.CreateAPIKey(carol.ID, "carol-laptop")
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}

	resp3 := f.post(t, "/admin/users/"+itoa(carol.ID)+"/toggle", url.Values{"csrf_token": {token}, "disabled": {"1"}}, adminSession)
	defer resp3.Body.Close()
	if resp3.StatusCode != http.StatusSeeOther {
		t.Fatalf("disable status = %d, want 303", resp3.StatusCode)
	}
	carol, err = f.db.UserByUsername("carol")
	if err != nil || !carol.Disabled {
		t.Fatalf("carol after disable = %+v, %v", carol, err)
	}
	keys, err := f.db.ListAPIKeys(carol.ID)
	if err != nil || len(keys) != 0 {
		t.Fatalf("keys after disable = %+v, %v; want none listed", keys, err)
	}
	if _, err := f.db.LookupAPIKey(plaintext); err == nil {
		t.Fatal("key still usable after disable")
	}
	page := f.get(t, "/", bobSession)
	defer page.Body.Close()
	if page.StatusCode != http.StatusSeeOther || page.Header.Get("Location") != "/login" {
		t.Fatalf("disabled user session status = %d, Location = %q", page.StatusCode, page.Header.Get("Location"))
	}
	login, err := f.client().PostForm(f.srv.URL+"/login", url.Values{"username": {"carol"}, "password": {"carol-password-1"}})
	if err != nil {
		t.Fatalf("login as disabled user: %v", err)
	}
	defer login.Body.Close()
	if login.StatusCode != http.StatusUnauthorized {
		t.Fatalf("disabled login status = %d, want 401", login.StatusCode)
	}

	// Enabling restores sign-in, not the revoked key.
	resp4 := f.post(t, "/admin/users/"+itoa(carol.ID)+"/toggle", url.Values{"csrf_token": {token}, "disabled": {"0"}}, adminSession)
	defer resp4.Body.Close()
	if resp4.StatusCode != http.StatusSeeOther {
		t.Fatalf("enable status = %d, want 303", resp4.StatusCode)
	}
	carol, err = f.db.UserByUsername("carol")
	if err != nil || carol.Disabled {
		t.Fatalf("carol after enable = %+v, %v", carol, err)
	}
	f.login(t, "carol", "carol-password-1")
	if _, err := f.db.LookupAPIKey(plaintext); err == nil {
		t.Fatal("key came back after enable")
	}
}

// TestToggleUsesTheRequestedState covers the stale-page case: the form says
// which way to go, so repeating a click cannot flip the account back.
func TestToggleUsesTheRequestedState(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "admin-password-1")
	session := f.login(t, "admin", "admin-password-1")
	token := f.csrfFromGET(t, "/admin/users", session)
	bob := f.addUser(t, "bob", "pw-long-enough", "user")

	toggle := func(value string) {
		t.Helper()
		resp := f.post(t, "/admin/users/"+itoa(bob.ID)+"/toggle",
			url.Values{"csrf_token": {token}, "disabled": {value}}, session)
		resp.Body.Close()
		if resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("toggle %q status = %d, want 303", value, resp.StatusCode)
		}
	}
	disabled := func() bool {
		t.Helper()
		got, err := f.db.UserByID(bob.ID)
		if err != nil {
			t.Fatalf("UserByID: %v", err)
		}
		return got.Disabled
	}

	// Disabling twice keeps the account disabled; the second click is the stale
	// button an admin still sees on an open page.
	toggle("1")
	toggle("1")
	if !disabled() {
		t.Fatal("repeated disable enabled the account")
	}
	toggle("0")
	toggle("0")
	if disabled() {
		t.Fatal("repeated enable disabled the account")
	}

	// A missing or unknown state is a bad request, not a silent enable.
	resp := f.post(t, "/admin/users/"+itoa(bob.ID)+"/toggle", url.Values{"csrf_token": {token}}, session)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("toggle without a state: status = %d, want 400", resp.StatusCode)
	}
	if disabled() {
		t.Fatal("a request without a state changed the account")
	}
}

func TestKeysAreScopedToTheirOwner(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "pw-long-enough")
	bob := f.addUser(t, "bob", "pw-long-enough", "user")

	adminSession := f.login(t, "admin", "pw-long-enough")
	adminToken := f.csrfFromGET(t, "/keys", adminSession)
	resp := f.post(t, "/keys", url.Values{"csrf_token": {adminToken}, "name": {"admin-laptop"}}, adminSession)
	plaintext := f.body(t, resp)
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		t.Fatalf("create key status = %d; body %s", resp.StatusCode, plaintext)
	}
	if !strings.Contains(plaintext, "goro-") {
		t.Fatalf("plaintext key not shown once: %s", plaintext)
	}

	adminKeys, err := f.db.ListAPIKeys(0)
	if err != nil || len(adminKeys) != 1 {
		t.Fatalf("keys = %v, %v", adminKeys, err)
	}
	adminKey := adminKeys[0]

	// The plaintext must not be recoverable from the page afterwards.
	listPage := f.body(t, f.get(t, "/keys", adminSession))
	if idx := strings.Index(listPage, "goro-"); idx >= 0 {
		t.Fatalf("key list shows a plaintext key: %s", listPage[idx:idx+20])
	}

	// Bob sees no keys of his own and cannot revoke the admin's key.
	bobSession := f.login(t, "bob", "pw-long-enough")
	bobPage := f.body(t, f.get(t, "/keys", bobSession))
	if strings.Contains(bobPage, "admin-laptop") {
		t.Fatal("bob sees the admin's key")
	}

	bobToken := f.csrfFromGET(t, "/", bobSession)
	revoke := f.post(t, "/keys/"+itoa(adminKey.ID)+"/revoke", url.Values{"csrf_token": {bobToken}}, bobSession)
	defer revoke.Body.Close()
	if revoke.StatusCode != http.StatusNotFound {
		t.Fatalf("cross-user revoke status = %d, want 404", revoke.StatusCode)
	}
	if keys, err := f.db.ListAPIKeys(bob.ID); err != nil || len(keys) != 0 {
		t.Fatalf("bob's keys = %v, %v", keys, err)
	}

	// The admin's key is still active.
	if _, err := f.db.LookupAPIKey(strings.TrimSpace(extractKey(plaintext))); err != nil {
		t.Fatalf("admin key no longer valid: %v", err)
	}

	// Bob can revoke his own key.
	bobToken2 := f.csrfFromGET(t, "/keys", bobSession)
	created := f.body(t, f.post(t, "/keys", url.Values{"csrf_token": {bobToken2}, "name": {"bob-key"}}, bobSession))
	bobKeys, err := f.db.ListAPIKeys(bob.ID)
	if err != nil || len(bobKeys) != 1 {
		t.Fatalf("bob keys = %v, %v", bobKeys, err)
	}
	bobToken3 := f.csrfFromGET(t, "/keys", bobSession)
	own := f.post(t, "/keys/"+itoa(bobKeys[0].ID)+"/revoke", url.Values{"csrf_token": {bobToken3}}, bobSession)
	defer own.Body.Close()
	if own.StatusCode != http.StatusSeeOther {
		t.Fatalf("own revoke status = %d, want 303", own.StatusCode)
	}
	if keys, err := f.db.ListAPIKeys(bob.ID); err != nil || len(keys) != 0 {
		t.Fatalf("bob key still listed after revoke: %v, %v", keys, err)
	}
	listPage = f.body(t, f.get(t, "/keys", bobSession))
	if strings.Contains(listPage, "bob-key") {
		t.Fatal("revoked key still shown in the list")
	}
	_ = created
}

// TestCreateUserRequiresMinimumPassword holds the new-user form to the same rule
// as every other password entry point.
func TestCreateUserRequiresMinimumPassword(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "admin-password-1")
	session := f.login(t, "admin", "admin-password-1")
	token := f.csrfFromGET(t, "/admin/users", session)

	resp := f.post(t, "/admin/users", url.Values{
		"csrf_token": {token}, "username": {"shorty"}, "password": {"x"}, "role": {"user"},
	}, session)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("one-character password: status = %d, want 400", resp.StatusCode)
	}
	if _, err := f.db.UserByUsername("shorty"); err == nil {
		t.Fatal("account with a one-character password was created")
	}

	resp2 := f.post(t, "/admin/users", url.Values{
		"csrf_token": {token}, "username": {"shorty"}, "password": {"long-enough-pw"}, "role": {"user"},
	}, session)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusSeeOther {
		t.Fatalf("valid password: status = %d, want 303", resp2.StatusCode)
	}
}

// TestConfirmModalWording pins the text the enable/disable modal shows: the
// admin must see what disabling costs, and the modal must be on the page.
func TestConfirmModalWording(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "admin-password-1")
	bob := f.addUser(t, "bob", "pw-long-enough", "user")
	session := f.login(t, "admin", "admin-password-1")

	page := func() string { return f.body(t, f.get(t, "/admin/users", session)) }

	body := page()
	for _, want := range []string{
		`id="confirm-dialog"`,
		`data-confirm-title="Disable bob?"`,
		`data-confirm="Their keys will be revoked and their usage history kept."`,
		`data-confirm-ok="disable"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("enabled user page is missing %s", want)
		}
	}
	if strings.Contains(body, "return confirm(") {
		t.Fatal("page still calls window.confirm()")
	}

	if err := f.db.SetUserDisabled(bob.ID, true); err != nil {
		t.Fatalf("SetUserDisabled: %v", err)
	}
	body = page()
	for _, want := range []string{
		`data-confirm-title="Enable bob?"`,
		`data-confirm-ok="enable"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("disabled user page is missing %s", want)
		}
	}
}

// TestDuplicateUserStillSaysTaken keeps the common case readable: a real name
// clash must still name the clash, not a generic failure.
func TestDuplicateUserStillSaysTaken(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "admin-password-1")
	session := f.login(t, "admin", "admin-password-1")
	token := f.csrfFromGET(t, "/admin/users", session)

	form := url.Values{"csrf_token": {token}, "username": {"admin"}, "password": {"long-enough-pw"}, "role": {"user"}}
	resp := f.post(t, "/admin/users", form, session)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("duplicate username: status = %d, want 400", resp.StatusCode)
	}
	if body := f.body(t, resp); !strings.Contains(body, "already taken") {
		t.Fatalf("duplicate username lost its message: %s", body)
	}
}

// TestAdminSetsUserModelAccess covers the grant page: saving a set, clearing it
// back to "every model", and the admin-only guard.
func TestAdminSetsUserModelAccess(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "pw-long-enough")
	bob := f.addUser(t, "bob", "pw-long-enough", "user")

	p, err := f.db.CreateProvider(storage.Provider{
		Name: "Up", Slug: "up", BaseURL: "http://127.0.0.1:1", Kind: "openai", APIKeyEnc: []byte{1},
	})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}
	for _, alias := range []string{"fast", "big"} {
		if _, err := f.db.CreateModel(p.ID, alias, "up/"+alias, nil); err != nil {
			t.Fatalf("CreateModel %s: %v", alias, err)
		}
	}

	adminSession := f.login(t, "admin", "pw-long-enough")
	grantPath := "/admin/users/" + itoa(bob.ID) + "/models"
	page := f.body(t, f.get(t, grantPath, adminSession))
	if !strings.Contains(page, "fast") || !strings.Contains(page, "big") {
		t.Fatalf("grant page does not list the aliases: %s", page)
	}

	token := f.csrfFromGET(t, grantPath, adminSession)
	resp := f.post(t, grantPath, url.Values{"csrf_token": {token}, "model": {"big"}}, adminSession)
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("save status = %d, want 303", resp.StatusCode)
	}
	got, err := f.db.UserByID(bob.ID)
	if err != nil || !slices.Equal(got.AllowedModels, []string{"big"}) {
		t.Fatalf("grant = %v, %v; want [big]", got.AllowedModels, err)
	}

	// "may use every model" clears the restriction.
	token = f.csrfFromGET(t, grantPath, adminSession)
	resp2 := f.post(t, grantPath, url.Values{"csrf_token": {token}, "all_models": {"1"}}, adminSession)
	resp2.Body.Close()
	if got, _ := f.db.UserByID(bob.ID); got.AllowedModels != nil {
		t.Fatalf("after all_models: %#v, want nil", got.AllowedModels)
	}

	// A regular user cannot reach it.
	bobSession := f.login(t, "bob", "pw-long-enough")
	denied := f.get(t, grantPath, bobSession)
	denied.Body.Close()
	if denied.StatusCode != http.StatusForbidden {
		t.Fatalf("regular user grant page status = %d, want 403", denied.StatusCode)
	}
}

// TestAdminRevokesAnotherUsersKey covers the admin-side key revocation: the
// owner can be evicted from a leaked key without disabling their account,
// and a key id under the wrong user does not resolve.
func TestAdminRevokesAnotherUsersKey(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "admin-password-1")
	bob := f.addUser(t, "bob", "bob-pw", "user")
	alice := f.addUser(t, "alice", "alice-pw", "user")
	_, plain, err := f.db.CreateAPIKey(bob.ID, "bob-key")
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	keyID := int64(-1)
	for _, k := range mustListKeys(t, f.db, bob.ID) {
		keyID = k.ID
	}

	session := f.login(t, "admin", "admin-password-1")
	token := f.csrfFromGET(t, "/admin/users", session)

	resp := f.post(t, "/admin/users/"+itoa(alice.ID)+"/keys/"+itoa(keyID)+"/revoke", url.Values{
		"csrf_token": {token},
	}, session)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("revoke under wrong user: status = %d, want 404", resp.StatusCode)
	}
	if _, err := f.db.LookupAPIKey(plain); err != nil {
		t.Fatalf("key gone after wrong-owner attempt: %v", err)
	}

	// User id 0 must not widen into the ListAPIKeys "all users" sentinel.
	resp = f.post(t, "/admin/users/0/keys/"+itoa(keyID)+"/revoke", url.Values{
		"csrf_token": {token},
	}, session)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("revoke under user 0: status = %d, want 404", resp.StatusCode)
	}
	if _, err := f.db.LookupAPIKey(plain); err != nil {
		t.Fatalf("key gone after user-0 attempt: %v", err)
	}

	resp = f.post(t, "/admin/users/"+itoa(bob.ID)+"/keys/"+itoa(keyID)+"/revoke", url.Values{
		"csrf_token": {token},
	}, session)
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("admin revoke: status = %d, want 303", resp.StatusCode)
	}
	if _, err := f.db.LookupAPIKey(plain); err == nil {
		t.Fatal("key still usable after admin revoke")
	}
}

func mustListKeys(t *testing.T, db *storage.DB, userID int64) []storage.APIKey {
	t.Helper()
	keys, err := db.ListAPIKeys(userID)
	if err != nil {
		t.Fatalf("ListAPIKeys: %v", err)
	}
	return keys
}

// TestCreateKeyExpiryDaysParsing pins the handler's expiry parsing: a valid
// day count lands on the stored key, and every malformed value is a 400
// that creates nothing.
func TestCreateKeyExpiryDaysParsing(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "admin-password-1")
	session := f.login(t, "admin", "admin-password-1")
	token := f.csrfFromGET(t, "/keys", session)
	admin, err := f.db.UserByUsername("admin")
	if err != nil {
		t.Fatalf("UserByUsername: %v", err)
	}

	before := time.Now()
	resp := f.post(t, "/keys", url.Values{
		"csrf_token": {token}, "name": {"expiring"}, "expires_days": {"30"},
	}, session)
	body := f.body(t, resp)
	if resp.StatusCode != http.StatusOK || extractKey(body) == "" {
		t.Fatalf("create expiring key: status = %d; body %s", resp.StatusCode, body)
	}
	keys := mustListKeys(t, f.db, admin.ID)
	if len(keys) != 1 || keys[0].ExpiresAt == nil {
		t.Fatalf("stored keys = %+v, want one with an expiry", keys)
	}
	if exp := *keys[0].ExpiresAt; exp.Before(before.Add(29*24*time.Hour)) || exp.After(before.Add(31*24*time.Hour)) {
		t.Fatalf("expiry = %v, want ~30 days after %v", exp, before)
	}

	for _, bad := range []string{"0", "-1", "abc", "3651", "1.5"} {
		resp := f.post(t, "/keys", url.Values{
			"csrf_token": {token}, "name": {"bad"}, "expires_days": {bad},
		}, session)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("expires_days=%q: status = %d, want 400", bad, resp.StatusCode)
		}
	}
	if keys := mustListKeys(t, f.db, admin.ID); len(keys) != 1 {
		t.Fatalf("invalid expiries created keys: %d keys, want 1", len(keys))
	}
}

// TestCreateKeyHXErrorIsVisible pins the htmx path: a validation error on an
// HX-Request must come back 200 with the message inside the swapped panel,
// because htmx does not swap non-2xx responses.
func TestCreateKeyHXErrorIsVisible(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "admin-password-1")
	session := f.login(t, "admin", "admin-password-1")
	token := f.csrfFromGET(t, "/keys", session)

	form := url.Values{
		"csrf_token": {token}, "name": {"bad-expiry"}, "expires_days": {"abc"},
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, f.srv.URL+"/keys", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	req.AddCookie(session)
	resp, err := f.client().Do(req)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	body := f.body(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HX validation error: status = %d, want 200 so htmx swaps it; body %s", resp.StatusCode, body)
	}
	if !strings.Contains(body, "Expiry must be a whole number of days") {
		t.Fatalf("HX validation error body lacks the message: %s", body)
	}
	if strings.Contains(body, "%!") {
		t.Fatalf("HX validation error body looks like a template error: %s", body)
	}
}

// TestOwnerSeesAndRevokesExpiredKey pins parity with the admin page: an
// expired key is listed (marked expired) on the owner's keys page and the
// self-service revoke still works on it.
func TestOwnerSeesAndRevokesExpiredKey(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "admin-password-1")
	bob := f.addUser(t, "bob", "bob-pw", "user")
	past := time.Now().Add(-time.Hour)
	if _, _, err := f.db.CreateAPIKeyExpiring(bob.ID, "old-key", &past); err != nil {
		t.Fatalf("CreateAPIKeyExpiring: %v", err)
	}
	keys := mustListKeys(t, f.db, bob.ID)
	if len(keys) != 0 {
		t.Fatalf("active listing shows expired key: %+v", keys)
	}

	session := f.login(t, "bob", "bob-pw")
	page := f.body(t, f.get(t, "/keys", session))
	if !strings.Contains(page, "old-key") || !strings.Contains(page, "expired") {
		t.Fatalf("owner keys page lacks the expired key or its marker: %s", page)
	}

	all := mustListKeysIncludingExpired(t, f.db, bob.ID)
	if len(all) != 1 {
		t.Fatalf("including-expired listing = %d keys, want 1", len(all))
	}
	token := f.csrfFromGET(t, "/keys", session)
	resp := f.post(t, "/keys/"+itoa(all[0].ID)+"/revoke", url.Values{"csrf_token": {token}}, session)
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("owner revoke expired key: status = %d, want 303", resp.StatusCode)
	}
	if rest := mustListKeysIncludingExpired(t, f.db, bob.ID); len(rest) != 0 {
		t.Fatalf("keys after revoke = %+v, want none", rest)
	}
}

func mustListKeysIncludingExpired(t *testing.T, db *storage.DB, userID int64) []storage.APIKey {
	t.Helper()
	keys, err := db.ListAPIKeysIncludingExpired(userID)
	if err != nil {
		t.Fatalf("ListAPIKeysIncludingExpired: %v", err)
	}
	return keys
}

// TestUsersPageLinksToPerUserStats gives the admin a direct jump from a user row
// to that user's stats.
func TestUsersPageLinksToPerUserStats(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "pw-long-enough")
	bob := f.addUser(t, "bob", "pw-long-enough", "user")
	page := f.body(t, f.get(t, "/admin/users", f.login(t, "admin", "pw-long-enough")))
	want := `<a href="/stats?user=` + itoa(bob.ID) + `">stats</a>`
	if !strings.Contains(page, want) {
		t.Fatalf("users page lacks %q: %s", want, page)
	}
}
