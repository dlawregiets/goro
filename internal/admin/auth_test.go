package admin

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dlawregiets/goro/internal/crypto"
	"github.com/dlawregiets/goro/internal/storage"
)

type fixture struct {
	db    *storage.DB
	admin *Admin
	srv   *httptest.Server
}

// bootstrapAdmin creates the first admin and clears the forced password change,
// which is what an operator does at first sign-in.
func (f *fixture) bootstrapAdmin(t *testing.T, password string) {
	t.Helper()
	if err := f.admin.BootstrapAdmin(password); err != nil {
		t.Fatalf("BootstrapAdmin: %v", err)
	}
	u, err := f.db.UserByUsername("admin")
	if err != nil {
		t.Fatalf("UserByUsername: %v", err)
	}
	if err := f.db.SetMustChangePassword(u.ID, false); err != nil {
		t.Fatalf("SetMustChangePassword: %v", err)
	}
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	db, err := storage.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	c, err := crypto.NewCipher(make([]byte, 32))
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}

	// Dead port by default: tests must never fetch the real snapshot. The
	// provider tests point this at their fake upstream.
	a := New(db, c, false, "http://127.0.0.1:1/api.json", false, true)
	srv := httptest.NewServer(a.Handler())
	t.Cleanup(srv.Close)
	return &fixture{db: db, admin: a, srv: srv}
}

// noRedirect keeps the client from following redirects so status codes are
// observable.
func (f *fixture) client() *http.Client {
	return &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// sessionFrom returns the session cookie a response issued, if any. Secure
// mode names it __Host-goro_session; either name may come back.
func (f *fixture) sessionFrom(resp *http.Response) *http.Cookie {
	for _, c := range resp.Cookies() {
		if c.Name == sessionCookie || c.Name == hostSessionCookie {
			return c
		}
	}
	return nil
}

// loginAfterChange signs in with a temporary password, satisfies the forced
// change, and returns the resulting session cookie.
func (f *fixture) loginAfterChange(t *testing.T, username, temporary, next string) *http.Cookie {
	t.Helper()
	session := f.login(t, username, temporary)
	token := f.csrfFromGET(t, "/account", session)
	resp := f.post(t, "/account/password", url.Values{
		"csrf_token": {token}, "current": {temporary}, "new": {next}, "confirm": {next},
	}, session)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("forced password change: status = %d; body %s", resp.StatusCode, f.body(t, resp))
	}
	// The change rotates the session cookie, so keep the new one.
	if fresh := f.sessionFrom(resp); fresh != nil {
		session = fresh
	}
	return session
}

// login returns the session cookie for a successful login.
func (f *fixture) login(t *testing.T, username, password string) *http.Cookie {
	t.Helper()
	form := url.Values{"username": {username}, "password": {password}}
	resp, err := f.client().PostForm(f.srv.URL+"/login", form)
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("login status = %d, want 303; body %s", resp.StatusCode, body)
	}
	for _, c := range resp.Cookies() {
		if c.Name == sessionCookie || c.Name == hostSessionCookie {
			return c
		}
	}
	t.Fatal("login set no session cookie")
	return nil
}

// get issues an authenticated GET with the session cookie.
func (f *fixture) get(t *testing.T, path string, cookie *http.Cookie) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, f.srv.URL+path, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	resp, err := f.client().Do(req)
	if err != nil {
		t.Fatalf("get %s: %v", path, err)
	}
	return resp
}

// post issues a form POST carrying the session cookie.
func (f *fixture) post(t *testing.T, path string, form url.Values, cookie *http.Cookie) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, f.srv.URL+path, strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if cookie != nil {
		req.AddCookie(cookie)
	}
	resp, err := f.client().Do(req)
	if err != nil {
		t.Fatalf("post %s: %v", path, err)
	}
	return resp
}

// csrfFromGET scrapes the CSRF token the layout renders into forms.
func (f *fixture) csrfFromGET(t *testing.T, path string, cookie *http.Cookie) string {
	t.Helper()
	resp := f.get(t, path, cookie)
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	token, ok := extractCSRF(string(body))
	if !ok {
		t.Fatalf("no csrf token in %s: %s", path, body)
	}
	return token
}

func TestBootstrapAdmin(t *testing.T) {
	f := newFixture(t)

	if err := f.admin.BootstrapAdmin("s3cret-password"); err != nil {
		t.Fatalf("BootstrapAdmin: %v", err)
	}
	user, err := f.db.UserByUsername("admin")
	if err != nil {
		t.Fatalf("UserByUsername: %v", err)
	}
	if user.Role != "admin" {
		t.Fatalf("role = %q, want admin", user.Role)
	}
	if user.PasswordHash == "s3cret-password" || !strings.HasPrefix(user.PasswordHash, "$2") {
		t.Fatalf("password not bcrypt-hashed: %q", user.PasswordHash)
	}

	// A restart must never rewrite an existing admin's password.
	if err := f.admin.BootstrapAdmin("different-password"); err != nil {
		t.Fatalf("second BootstrapAdmin: %v", err)
	}
	users, err := f.db.ListUsers()
	if err != nil {
		t.Fatalf("ListUsers: %v", err)
	}
	if len(users) != 1 {
		t.Fatalf("users = %d, want 1", len(users))
	}
	if users[0].PasswordHash != user.PasswordHash {
		t.Fatal("second BootstrapAdmin overwrote the admin password")
	}
}

func TestLoginSuccess(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "pw-long-enough")

	resp, err := f.client().PostForm(f.srv.URL+"/login", url.Values{"username": {"admin"}, "password": {"pw-long-enough"}})
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); loc != "/" {
		t.Fatalf("Location = %q, want /", loc)
	}

	var session *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == sessionCookie || c.Name == hostSessionCookie {
			session = c
		}
	}
	if session == nil {
		t.Fatal("no session cookie set")
	}
	if !session.HttpOnly || session.SameSite != http.SameSiteLaxMode {
		t.Fatalf("cookie flags = %+v", session)
	}

	// The session must authenticate a later request.
	dash := f.get(t, "/", session)
	defer dash.Body.Close()
	if dash.StatusCode != http.StatusOK {
		t.Fatalf("dashboard status = %d, want 200", dash.StatusCode)
	}
}

func TestLoginFailure(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "pw-long-enough")

	for name, form := range map[string]url.Values{
		"wrong password": {"username": {"admin"}, "password": {"nope"}},
		"unknown user":   {"username": {"ghost"}, "password": {"pw-long-enough"}},
	} {
		f.admin.guard = loginGuard{} // throttling has its own test; skip the sleeps here
		resp, err := f.client().PostForm(f.srv.URL+"/login", form)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s: status = %d, want 401", name, resp.StatusCode)
		}
		if len(resp.Cookies()) != 0 {
			t.Fatalf("%s: set a cookie on failure", name)
		}
		if !strings.Contains(string(body), "Invalid") {
			t.Fatalf("%s: body lacks an error message: %s", name, body)
		}
	}
}

func TestCSRFRequired(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "pw-long-enough")
	session := f.login(t, "admin", "pw-long-enough")

	// POST without a token is rejected.
	resp := f.post(t, "/logout", nil, session)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("no-token POST status = %d, want 403", resp.StatusCode)
	}

	// A token minted for another session is rejected too.
	other := f.login(t, "admin", "pw-long-enough")
	otherToken := f.csrfFromGET(t, "/", other)

	resp2 := f.post(t, "/logout", url.Values{"csrf_token": {otherToken}}, session)
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusForbidden {
		t.Fatalf("foreign-token status = %d, want 403", resp2.StatusCode)
	}
}

func TestLogoutDeletesSession(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "pw-long-enough")
	session := f.login(t, "admin", "pw-long-enough")
	token := f.csrfFromGET(t, "/", session)

	resp := f.post(t, "/logout", url.Values{"csrf_token": {token}}, session)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("logout status = %d, want 303", resp.StatusCode)
	}

	// The old cookie no longer authenticates.
	//nolint:bodyclose // closed by the helper's caller contract
	after := f.get(t, "/", session)
	defer after.Body.Close()
	if after.StatusCode != http.StatusSeeOther {
		t.Fatalf("after logout status = %d, want a redirect to /login", after.StatusCode)
	}
}

func TestUnauthenticatedRedirectsToLogin(t *testing.T) {
	f := newFixture(t)

	resp := f.get(t, "/", nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); loc != "/login" {
		t.Fatalf("Location = %q, want /login", loc)
	}

	login := f.get(t, "/login", nil)
	defer login.Body.Close()
	if login.StatusCode != http.StatusOK {
		t.Fatalf("login page status = %d, want 200", login.StatusCode)
	}
}

// TestBootstrapAdminOneShot covers restart: the stored password wins, the
// environment value is not re-applied.
func TestBootstrapAdminOneShot(t *testing.T) {
	f := newFixture(t)
	if err := f.admin.BootstrapAdmin("first-password"); err != nil {
		t.Fatalf("BootstrapAdmin: %v", err)
	}

	// Clear the forced change so the stored password is what login checks.
	admin, err := f.db.UserByUsername("admin")
	if err != nil {
		t.Fatalf("UserByUsername: %v", err)
	}
	if err := f.db.SetMustChangePassword(admin.ID, false); err != nil {
		t.Fatalf("SetMustChangePassword: %v", err)
	}
	original := admin.PasswordHash

	if err := f.admin.BootstrapAdmin("second-password"); err != nil {
		t.Fatalf("second BootstrapAdmin: %v", err)
	}

	after, err := f.db.UserByUsername("admin")
	if err != nil {
		t.Fatalf("UserByUsername: %v", err)
	}
	if after.PasswordHash != original {
		t.Fatal("BootstrapAdmin rewrote the stored password on a restart")
	}

	old, err := f.client().PostForm(f.srv.URL+"/login", url.Values{"username": {"admin"}, "password": {"first-password"}})
	if err != nil {
		t.Fatalf("login old: %v", err)
	}
	old.Body.Close()
	if old.StatusCode != http.StatusSeeOther {
		t.Fatalf("stored password rejected after restart: status = %d", old.StatusCode)
	}
}

// TestBootstrapAdminRequiresPasswordChange covers a fresh install: the bootstrap
// password works, but only for changing it.
func TestBootstrapAdminRequiresPasswordChange(t *testing.T) {
	f := newFixture(t)
	if err := f.admin.BootstrapAdmin("from-env-password"); err != nil {
		t.Fatalf("BootstrapAdmin: %v", err)
	}

	user, err := f.db.UserByUsername("admin")
	if err != nil {
		t.Fatalf("UserByUsername: %v", err)
	}
	if !user.MustChangePassword {
		t.Fatal("bootstrapped admin was not flagged for a password change")
	}

	resp, err := f.client().PostForm(f.srv.URL+"/login", url.Values{"username": {"admin"}, "password": {"from-env-password"}})
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("bootstrap password rejected: status = %d", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); loc != "/account" {
		t.Fatalf("login redirected to %q, want /account so the change is not missed", loc)
	}

	var session *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == sessionCookie || c.Name == hostSessionCookie {
			session = c
		}
	}
	if session == nil {
		t.Fatal("no session cookie")
	}

	// Every other page bounces back to the account page until the change happens.
	for _, path := range []string{"/", "/keys", "/audit", "/admin/users", "/admin/providers"} {
		resp := f.get(t, path, session)
		resp.Body.Close()
		if resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("GET %s before the change: status = %d, want a redirect", path, resp.StatusCode)
		}
		if loc := resp.Header.Get("Location"); loc != "/account" {
			t.Fatalf("GET %s before the change: Location = %q, want /account", path, loc)
		}
	}

	page := f.body(t, f.get(t, "/account", session))
	if !strings.Contains(page, "must") && !strings.Contains(page, "Must") {
		t.Fatalf("account page does not explain the required change: %s", page)
	}

	token := f.csrfFromGET(t, "/account", session)
	resp2 := f.post(t, "/account/password", url.Values{
		"csrf_token": {token}, "current": {"from-env-password"},
		"new": {"my-real-password"}, "confirm": {"my-real-password"},
	}, session)
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusSeeOther {
		t.Fatalf("change status = %d, want 303; body %s", resp2.StatusCode, f.body(t, resp2))
	}

	// The gate lifts and the new password is what counts. The change rotated the
	// cookie, so the dashboard needs the one just issued.
	if fresh := f.sessionFrom(resp2); fresh != nil {
		session = fresh
	}
	dash := f.get(t, "/", session)
	defer dash.Body.Close()
	if dash.StatusCode != http.StatusOK {
		t.Fatalf("dashboard after the change: status = %d, want 200", dash.StatusCode)
	}
	f.login(t, "admin", "my-real-password")
	if !f.mustChange(t, "admin") == false {
		t.Fatal("flag not cleared after the change")
	}
}

// mustChange reports the stored flag for a user.
func (f *fixture) mustChange(t *testing.T, username string) bool {
	t.Helper()
	u, err := f.db.UserByUsername(username)
	if err != nil {
		t.Fatalf("UserByUsername: %v", err)
	}
	return u.MustChangePassword
}

// TestBootstrapAdminNeverInventsASecondAdmin covers an operator who disabled the
// admin: a restart must not quietly recreate one with the env password.
func TestBootstrapAdminNeverInventsASecondAdmin(t *testing.T) {
	f := newFixture(t)
	if err := f.admin.BootstrapAdmin("first-password"); err != nil {
		t.Fatalf("BootstrapAdmin: %v", err)
	}
	admin, err := f.db.UserByUsername("admin")
	if err != nil {
		t.Fatalf("UserByUsername: %v", err)
	}
	if err := f.db.SetUserDisabled(admin.ID, true); err != nil {
		t.Fatalf("SetUserDisabled: %v", err)
	}
	f.addUser(t, "bob", "bob-password", "user")

	if err := f.admin.BootstrapAdmin("second-password"); err != nil {
		t.Fatalf("BootstrapAdmin after disable: %v", err)
	}
	again, err := f.db.UserByUsername("admin")
	if err != nil {
		t.Fatalf("UserByUsername after disable: %v", err)
	}
	if !again.Disabled || again.PasswordHash != admin.PasswordHash {
		t.Fatal("a non-empty database must not overwrite the disabled admin")
	}
}

// TestSessionCookieOutlivesTheBrowser covers a dropped browser session: the
// cookie must be persistent (MaxAge > 0), or Firefox for Android discards it on
// restart while the server-side session is still valid.
func TestSessionCookieOutlivesTheBrowser(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "admin-password-1")

	session := f.login(t, "admin", "admin-password-1")
	want := int(storage.SessionLifetime / time.Second)
	if session.MaxAge != want {
		t.Fatalf("session cookie MaxAge = %d, want %d (a zero MaxAge is a session cookie)", session.MaxAge, want)
	}
	// Expires repeats the deadline for clients that ignore Max-Age.
	if session.Expires.IsZero() {
		t.Fatal("session cookie has no Expires, so a client that ignores Max-Age still drops it")
	}
}

// TestStaleSessionCookieIsCleared covers a browser holding a session from a
// database that no longer exists: it must be told to drop the cookie instead of
// looping between / and /login.
func TestStaleSessionCookieIsCleared(t *testing.T) {
	f := newFixture(t)
	// The correctly named (__Host-) cookie with a bogus value: this reaches
	// the SessionUser failure branch that expires unknown sessions. (The
	// bare-name cookie is covered by TestBareSessionCookieRejectedInSecureMode.)
	stale := &http.Cookie{Name: hostSessionCookie, Value: "stale-session-token"}

	resp := f.get(t, "/", stale)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303 to /login", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); loc != "/login" {
		t.Fatalf("Location = %q, want /login", loc)
	}

	var cleared bool
	for _, c := range resp.Cookies() {
		if c.Name == sessionCookie && c.MaxAge < 0 && !c.Expires.IsZero() {
			cleared = true
		}
	}
	if !cleared {
		t.Fatal("stale session cookie was not expired, so the browser will keep sending it")
	}
}

// TestCSRFTokenSurvivesRestart covers a deploy with a form still open: the
// session lives in the database, so its CSRF token must not die with the
// process that minted it.
func TestCSRFTokenSurvivesRestart(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "admin-password-1")
	session := f.login(t, "admin", "admin-password-1")
	token := f.csrfFromGET(t, "/keys", session)

	// A second Admin over the same database stands in for a restart: fresh
	// in-memory state, same sessions.
	restarted := New(f.db, f.admin.cipher, false, "http://127.0.0.1:1/api.json", false, true)
	req := httptest.NewRequest(http.MethodPost, "/keys", strings.NewReader(url.Values{
		"csrf_token": {token}, "name": {"from-an-old-form"},
	}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(session)
	rec := httptest.NewRecorder()
	restarted.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("token minted before the restart: status = %d, want 200; body %s", rec.Code, rec.Body)
	}
	keys, err := f.db.ListAPIKeys(0)
	if err != nil || len(keys) != 1 {
		t.Fatalf("keys = %v, %v; want the key created", keys, err)
	}
}

// TestLoginHidesUnknownUsernames covers account enumeration: an unknown name must
// cost the same wall-clock time as a known one, because the password comparison
// is what dominates a real login.
func TestLoginHidesUnknownUsernames(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "admin-password-1")

	measure := func(username string) time.Duration {
		f.admin.guard = loginGuard{} // compare bcrypt cost, not the brute-force delay
		start := time.Now()
		resp, err := f.client().PostForm(f.srv.URL+"/login", url.Values{
			"username": {username}, "password": {"wrong-guess"},
		})
		if err != nil {
			t.Fatalf("login %s: %v", username, err)
		}
		resp.Body.Close()
		return time.Since(start)
	}

	// Warm up the bcrypt cost clock and ignore that first run.
	measure("admin")
	known, unknown := measure("admin"), measure("no-such-user")
	if unknown*2 < known {
		t.Fatalf("unknown username answered in %v, known username in %v; the gap leaks which accounts exist", unknown, known)
	}
}

// TestLoginThrottleIsPerAccount covers the shared-IP deployment behind a TLS
// proxy: one account's failures must not throttle another account's login.
func TestLoginThrottleIsPerAccount(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "pw-long-enough")
	f.addUser(t, "bob", "bob-pw", "user")

	// Baseline bob login first: bcrypt alone can exceed a second on a slow
	// -race CI runner, so the comparison below is relative to it.
	start := time.Now()
	f.login(t, "bob", "bob-pw")
	baseline := time.Since(start)

	// Burn three failures as alice from the test client's address.
	for i := range 3 {
		resp, err := f.client().PostForm(f.srv.URL+"/login", url.Values{
			"username": {"alice"}, "password": {"nope"},
		})
		if err != nil {
			t.Fatalf("failed login %d: %v", i, err)
		}
		resp.Body.Close()
	}

	// bob signs in from the same address and must not pay alice's delay.
	start = time.Now()
	f.login(t, "bob", "bob-pw")
	if took := time.Since(start); took > baseline+time.Second {
		t.Fatalf("bob's login took %v (baseline %v): one account's failures throttled another account", took, baseline)
	}
}

// TestLoginGuardCountsInFlight covers the guard's inflight accounting at the
// unit level: attempts that arrive together must not all observe zero delay.
// The handler-level spread of a concurrent burst is pinned separately by
// TestLoginConcurrentGuessesAreSpreadOut.
func TestLoginGuardCountsInFlight(t *testing.T) {
	g := loginGuard{}
	const key = "1.2.3.4|alice"
	delays := make([]time.Duration, 3)
	for i := range delays {
		delays[i] = g.enter(key)
		g.leave(key, false)
	}
	// The three concurrent (still settling) guesses: the first is free, the
	// rest must see the pile growing.
	live := make([]time.Duration, 3)
	for i := range live {
		live[i] = g.enter(key)
	}
	var worst time.Duration
	for _, d := range live {
		if d > worst {
			worst = d
		}
	}
	if worst < 2*time.Second {
		t.Fatalf("parallel guesses all observed zero delay: %v", live)
	}
	for range live {
		g.leave(key, false)
	}
	if d := g.enter(key); d < 5*time.Second {
		t.Fatalf("after five failures the next wait is %v, want at least 5s", d)
	}
}

// TestLoginRejectsCrossSitePOST covers login CSRF: another site can submit its
// own credentials through a victim's browser, landing the victim signed into
// the attacker's account. A mismatched Origin must be refused.
func TestLoginRejectsCrossSitePOST(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "pw-long-enough")

	form := url.Values{"username": {"admin"}, "password": {"pw-long-enough"}}

	forged, err := http.NewRequest(http.MethodPost, f.srv.URL+"/login", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	forged.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	forged.Header.Set("Origin", "https://evil.example")
	resp, err := f.client().Do(forged)
	if err != nil {
		t.Fatalf("forged post: %v", err)
	}
	body := f.body(t, resp)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-site login: status = %d, want 403; body %s", resp.StatusCode, body)
	}
	if len(resp.Cookies()) != 0 {
		t.Fatal("cross-site login issued a session cookie")
	}

	// A same-origin POST is the normal form and must keep working, as must a
	// POST without any Origin header (non-browser clients).
	same, _ := http.NewRequest(http.MethodPost, f.srv.URL+"/login", strings.NewReader(form.Encode()))
	same.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	same.Header.Set("Origin", f.srv.URL)
	resp2, err := f.client().Do(same)
	if err != nil {
		t.Fatalf("same-origin post: %v", err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusSeeOther {
		t.Fatalf("same-origin login: status = %d, want 303", resp2.StatusCode)
	}

	f.admin.guard = loginGuard{}
	resp3, err := f.client().PostForm(f.srv.URL+"/login", form)
	if err != nil {
		t.Fatalf("origin-less post: %v", err)
	}
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusSeeOther {
		t.Fatalf("origin-less login: status = %d, want 303", resp3.StatusCode)
	}
}

// TestLoginAcceptsProxiedPOST covers Goro behind a TLS-terminating reverse
// proxy: the browser's Origin carries the public host, while Host may hold the
// upstream address the proxy connects to (nginx rewrites Host by default). The
// proxy reports the public host in X-Forwarded-Host, which a cross-site browser
// form cannot set, so such a login is same-origin, not forged.
func TestLoginAcceptsProxiedPOST(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "pw-long-enough")

	form := url.Values{"username": {"admin"}, "password": {"pw-long-enough"}}
	proxied := func(origin, forwardedHost string) *http.Response {
		req, err := http.NewRequest(http.MethodPost, f.srv.URL+"/login", strings.NewReader(form.Encode()))
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", origin)
		if forwardedHost != "" {
			req.Header.Set("X-Forwarded-Host", forwardedHost)
		}
		req.Host = "127.0.0.1:8443" // what the proxy puts on the wire
		resp, err := f.client().Do(req)
		if err != nil {
			t.Fatalf("proxied post: %v", err)
		}
		return resp
	}

	resp := proxied("https://goro.example", "goro.example")
	body := f.body(t, resp)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("proxied login: status = %d, want 303; body %s", resp.StatusCode, body)
	}

	// The forwarded host must not become a bypass: another site's Origin still
	// has to be refused.
	f.admin.guard = loginGuard{}
	forged := proxied("https://evil.example", "goro.example")
	defer forged.Body.Close()
	if forged.StatusCode != http.StatusForbidden {
		t.Fatalf("forged proxied login: status = %d, want 403", forged.StatusCode)
	}
}

// TestStaleAuthSessionIsRevoked covers the race finding 3 closes: a password
// change whose transaction commits between the login's auth lookup and its
// session insert deletes every session that existed — not the one the login is
// about to mint. Re-checking the hash after the insert must catch it, or a
// stolen old password timed into a change mints a session that outlives it.
func TestStaleAuthSessionIsRevoked(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "pw-long-enough")

	admin, err := f.db.UserByUsername("admin")
	if err != nil {
		t.Fatalf("UserByUsername: %v", err)
	}
	oldHash := admin.PasswordHash

	// The racing change commits after the login authenticated against
	// oldHash, but before its session insert.
	newHash := []byte("$2a$10$replacement-hash-value-aaaaaaaaaaaaaaaaaaaaa")
	if err := f.db.ChangePassword(admin.ID, oldHash, string(newHash), false); err != nil {
		t.Fatalf("ChangePassword: %v", err)
	}
	token, err := f.db.CreateSession(admin.ID)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	if f.admin.recheckSession(admin.ID, oldHash, token) {
		t.Fatal("a session minted under the old password survived the change")
	}
	if _, err := f.db.SessionUser(token); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("revoked session still resolves, err = %v", err)
	}

	// With no race the recheck leaves the session alone.
	fresh, err := f.db.UserByID(admin.ID)
	if err != nil {
		t.Fatalf("UserByID: %v", err)
	}
	keep, err := f.db.CreateSession(admin.ID)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if !f.admin.recheckSession(admin.ID, fresh.PasswordHash, keep) {
		t.Fatal("recheck revoked a session whose hash never changed")
	}
	if _, err := f.db.SessionUser(keep); err != nil {
		t.Fatalf("session wrongly revoked: %v", err)
	}
}

// TestStaticDirectoryIsNotListed and TestUnknownPathIs404 pin the two routing
// tightenings: files are served but their directory is not, and unknown
// paths are 404 rather than the dashboard catch-all.
func TestStaticDirectoryIsNotListed(t *testing.T) {
	f := newFixture(t)
	resp, err := f.client().Get(f.srv.URL + "/static/")
	if err != nil {
		t.Fatalf("GET /static/: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /static/ = %d, want 404", resp.StatusCode)
	}
	resp, err = f.client().Get(f.srv.URL + "/static/logo.svg")
	if err != nil {
		t.Fatalf("GET /static/logo.svg: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /static/logo.svg = %d, want 200", resp.StatusCode)
	}
}

func TestUnknownPathIs404(t *testing.T) {
	f := newFixture(t)
	resp, err := f.client().Get(f.srv.URL + "/no-such-page")
	if err != nil {
		t.Fatalf("GET /no-such-page: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /no-such-page = %d, want 404", resp.StatusCode)
	}
}

// TestLoginRejectsForgedForwardedHostByDefault pins the default-off gate: a
// directly exposed listener must not let a caller forge X-Forwarded-Host to
// match a cross-site Origin. The fixture enables trust for the proxied-login
// test; this one turns it back off. Deleting the trustForwardedHost check in
// crossSiteLogin must fail here.
func TestLoginRejectsForgedForwardedHostByDefault(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "pw-long-enough")
	f.admin.trustForwardedHost = false

	form := url.Values{"username": {"admin"}, "password": {"pw-long-enough"}}
	req, err := http.NewRequest(http.MethodPost, f.srv.URL+"/login", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set("X-Forwarded-Host", "evil.example")
	resp, err := f.client().Do(req)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("forged forwarded host: status = %d, want 403", resp.StatusCode)
	}
}

// TestAccountLoginDelayCapsAtEightSeconds pins the persistent backoff
// schedule, including the range where a naive 1<<(n-6) * time.Second
// overflows int64 and the delay would vanish (n >= 40).
func TestAccountLoginDelayCapsAtEightSeconds(t *testing.T) {
	f := newFixture(t)
	recorded := 0
	recordUntil := func(target int) {
		for recorded < target {
			if err := f.db.RecordLoginFailure("admin"); err != nil {
				t.Fatalf("RecordLoginFailure: %v", err)
			}
			recorded++
		}
	}
	cases := []struct {
		failures int
		want     time.Duration
	}{
		{5, 0},
		{6, time.Second},
		{8, 4 * time.Second},
		{9, 8 * time.Second},
		{40, 8 * time.Second},
		{200, 8 * time.Second},
	}
	for _, tc := range cases {
		recordUntil(tc.failures)
		if got := f.admin.accountLoginDelay("admin"); got != tc.want {
			t.Fatalf("after %d failures: delay = %v, want %v", tc.failures, got, tc.want)
		}
	}
}

// TestLoginConcurrentGuessesAreSpreadOut pins the handler-level burst
// behavior: concurrent wrong attempts run their bcrypt comparisons under the
// per-account permit (2 at a time), and their responses finish spread out by
// the guard's inflight accounting instead of together. (The delay is paid on
// failure only — see login.) A guess that queues past the permit wait on a
// slow runner answers 429 instead of 401; that is the bound working, not a
// failure, so most — not necessarily all — must still be real 401s.
func TestLoginConcurrentGuessesAreSpreadOut(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "admin-password-1")

	const guesses = 6
	start := make(chan struct{})
	statuses := make(chan int, guesses)
	var wg sync.WaitGroup
	for range guesses {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			resp, err := f.client().PostForm(f.srv.URL+"/login", url.Values{
				"username": {"concurrent-victim"}, "password": {"wrong-guess"},
			})
			if err != nil {
				statuses <- -1
				return
			}
			resp.Body.Close()
			statuses <- resp.StatusCode
		}()
	}
	t0 := time.Now()
	close(start)
	wg.Wait()
	close(statuses)
	unauthorized := 0
	for s := range statuses {
		if s == http.StatusUnauthorized {
			unauthorized++
		} else if s != http.StatusTooManyRequests {
			t.Fatalf("concurrent guess status = %d, want 401 or 429", s)
		}
	}
	if unauthorized < 3 {
		t.Fatalf("only %d of %d concurrent guesses reached a comparison (rest 429); permits too strict", unauthorized, guesses)
	}
	if elapsed := time.Since(t0); elapsed < 2*time.Second {
		t.Fatalf("%d concurrent guesses finished in %v; want the burst spread over at least 2s", guesses, elapsed)
	}
}

// TestLoginGuardComparePermits pins the comparison bound: at most
// loginComparePermits bcrypt comparisons per account run at once, and a
// permit frees up on release.
func TestLoginGuardComparePermits(t *testing.T) {
	var g loginGuard
	for range loginComparePermits {
		if !g.acquireCompare("acct|alice", loginComparePermits, 50*time.Millisecond) {
			t.Fatal("permit denied below the limit")
		}
	}
	if g.acquireCompare("acct|alice", loginComparePermits, 50*time.Millisecond) {
		t.Fatal("third concurrent comparison permit granted")
	}
	if !g.acquireCompare("acct|bob", loginComparePermits, 50*time.Millisecond) {
		t.Fatal("permit denied for a different account")
	}
	g.releaseCompare("acct|alice")
	if !g.acquireCompare("acct|alice", loginComparePermits, 50*time.Millisecond) {
		t.Fatal("permit still denied after a release")
	}
	// The server-wide bound is separate: filling the global permits must not
	// depend on which account asks.
	var g2 loginGuard
	for range loginGlobalComparePermits {
		if !g2.acquireCompare("global", loginGlobalComparePermits, 50*time.Millisecond) {
			t.Fatal("global permit denied below the limit")
		}
	}
	if g2.acquireCompare("global", loginGlobalComparePermits, 50*time.Millisecond) {
		t.Fatal("global comparison bound exceeded")
	}
}

// TestBareSessionCookieRejectedInSecureMode pins the __Host- defence: a valid
// token presented under the bare goro_session name must NOT authenticate in
// secure mode (a hostile subdomain can toss that name with Domain=...). The
// stale-cookie test covers the other-name clearing branch; this one covers
// the credential rejection itself.
func TestBareSessionCookieRejectedInSecureMode(t *testing.T) {
	f := newFixture(t) // plainHTTP=false: secure mode
	f.bootstrapAdmin(t, "admin-password-1")
	session := f.login(t, "admin", "admin-password-1")

	bare := &http.Cookie{Name: sessionCookie, Value: session.Value}
	resp := f.get(t, "/", bare)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/login" {
		t.Fatalf("bare cookie with valid token: status = %d Location = %q, want 303 /login",
			resp.StatusCode, resp.Header.Get("Location"))
	}
}

// TestLoginGuardEvictsToNinetyPercent pins the lazy bound: once the map
// crosses the cap, enter trims it to 90% instead of sorting on every
// subsequent attempt.
func TestLoginGuardEvictsToNinetyPercent(t *testing.T) {
	var g loginGuard
	for i := range loginGuardMaxKeys + 10 {
		key := "user-" + strconv.Itoa(i)
		g.enter(key)
		g.leave(key, false)
	}
	g.mu.Lock()
	n := len(g.fails)
	g.mu.Unlock()
	if n > loginGuardMaxKeys*9/10+20 {
		t.Fatalf("guard map after crossing the cap = %d entries, want trimmed near 90%% of %d", n, loginGuardMaxKeys)
	}
}

// TestLoginNullOrigin covers browsers that serialize Origin as "null" on
// same-origin form POSTs (Firefox private/resist-fingerprinting modes):
// accepted unless fetch metadata marks the request cross-site, which is the
// signal a sandboxed cross-origin frame would carry.
func TestLoginNullOrigin(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "admin-password-1")

	post := func(fetchSite string) *http.Response {
		form := url.Values{"username": {"admin"}, "password": {"admin-password-1"}}
		req, err := http.NewRequest(http.MethodPost, f.srv.URL+"/login", strings.NewReader(form.Encode()))
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", "null")
		if fetchSite != "" {
			req.Header.Set("Sec-Fetch-Site", fetchSite)
		}
		resp, err := f.client().Do(req)
		if err != nil {
			t.Fatalf("post: %v", err)
		}
		return resp
	}

	resp := post("same-origin")
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("null Origin + same-origin fetch metadata: status = %d, want 303", resp.StatusCode)
	}

	resp = post("cross-site")
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("null Origin + cross-site fetch metadata: status = %d, want 403", resp.StatusCode)
	}

	resp = post("")
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("null Origin without fetch metadata: status = %d, want 303", resp.StatusCode)
	}
}
