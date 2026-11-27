package admin

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"goro/internal/crypto"
	"goro/internal/storage"
)

type fixture struct {
	db    *storage.DB
	admin *Admin
	srv   *httptest.Server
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

	a := New(db, c)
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
		if c.Name == sessionCookie {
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

	// Re-running with the same password must not rewrite the hash.
	if err := f.admin.BootstrapAdmin("s3cret-password"); err != nil {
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
	if err := f.admin.BootstrapAdmin("pw"); err != nil {
		t.Fatalf("BootstrapAdmin: %v", err)
	}

	resp, err := f.client().PostForm(f.srv.URL+"/login", url.Values{"username": {"admin"}, "password": {"pw"}})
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
		if c.Name == sessionCookie {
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
	if err := f.admin.BootstrapAdmin("pw"); err != nil {
		t.Fatalf("BootstrapAdmin: %v", err)
	}

	for name, form := range map[string]url.Values{
		"wrong password": {"username": {"admin"}, "password": {"nope"}},
		"unknown user":   {"username": {"ghost"}, "password": {"pw"}},
	} {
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
	if err := f.admin.BootstrapAdmin("pw"); err != nil {
		t.Fatalf("BootstrapAdmin: %v", err)
	}
	session := f.login(t, "admin", "pw")

	// POST without a token is rejected.
	resp := f.post(t, "/logout", nil, session)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("no-token POST status = %d, want 403", resp.StatusCode)
	}

	// A token minted for another session is rejected too.
	other := f.login(t, "admin", "pw")
	otherToken := f.csrfFromGET(t, "/", other)

	resp2 := f.post(t, "/logout", url.Values{"csrf_token": {otherToken}}, session)
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusForbidden {
		t.Fatalf("foreign-token status = %d, want 403", resp2.StatusCode)
	}
}

func TestLogoutDeletesSession(t *testing.T) {
	f := newFixture(t)
	if err := f.admin.BootstrapAdmin("pw"); err != nil {
		t.Fatalf("BootstrapAdmin: %v", err)
	}
	session := f.login(t, "admin", "pw")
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

// TestBootstrapAdminReappliesPassword covers the restart case: the password in
// the environment must win over whatever is stored.
func TestBootstrapAdminReappliesPassword(t *testing.T) {
	f := newFixture(t)
	if err := f.admin.BootstrapAdmin("first-password"); err != nil {
		t.Fatalf("BootstrapAdmin: %v", err)
	}

	if err := f.admin.BootstrapAdmin("second-password"); err != nil {
		t.Fatalf("second BootstrapAdmin: %v", err)
	}

	// The new password works and the old one no longer does.
	resp, err := f.client().PostForm(f.srv.URL+"/login", url.Values{"username": {"admin"}, "password": {"second-password"}})
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("new password rejected after restart: status = %d", resp.StatusCode)
	}

	old, err := f.client().PostForm(f.srv.URL+"/login", url.Values{"username": {"admin"}, "password": {"first-password"}})
	if err != nil {
		t.Fatalf("login old: %v", err)
	}
	old.Body.Close()
	if old.StatusCode != http.StatusUnauthorized {
		t.Fatalf("old password still accepted: status = %d", old.StatusCode)
	}

	users, err := f.db.ListUsers()
	if err != nil || len(users) != 1 {
		t.Fatalf("users = %v, %v; want exactly one admin", users, err)
	}
}

// TestBootstrapAdminRestoresMissingAdmin covers a deleted or demoted admin.
func TestBootstrapAdminRestoresMissingAdmin(t *testing.T) {
	f := newFixture(t)
	if err := f.admin.BootstrapAdmin(""); err != nil {
		t.Fatalf("BootstrapAdmin: %v", err)
	}
	admin, err := f.db.UserByUsername("admin")
	if err != nil {
		t.Fatalf("UserByUsername: %v", err)
	}
	if err := f.db.DeleteUser(admin.ID); err != nil {
		t.Fatalf("DeleteUser: %v", err)
	}
	f.addUser(t, "bob", "bob-password", "user")

	// With no admin and no configured password, nothing is invented.
	if err := f.admin.BootstrapAdmin(""); err != nil {
		t.Fatalf("BootstrapAdmin without password: %v", err)
	}
	if _, err := f.db.UserByUsername("admin"); err == nil {
		t.Fatal("created an admin without a configured password")
	}

	// With a configured password, the admin is restored.
	if err := f.admin.BootstrapAdmin("restored-password"); err != nil {
		t.Fatalf("BootstrapAdmin restore: %v", err)
	}
	restored, err := f.db.UserByUsername("admin")
	if err != nil {
		t.Fatalf("admin not restored: %v", err)
	}
	if restored.Role != "admin" {
		t.Fatalf("role = %q, want admin", restored.Role)
	}
	resp, err := f.client().PostForm(f.srv.URL+"/login", url.Values{"username": {"admin"}, "password": {"restored-password"}})
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("restored admin cannot log in: status = %d", resp.StatusCode)
	}
}
