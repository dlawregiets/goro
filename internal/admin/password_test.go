package admin

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestChangeOwnPassword(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "old-password")
	session := f.login(t, "admin", "old-password")
	token := f.csrfFromGET(t, "/account", session)

	// Wrong current password is rejected and changes nothing.
	resp := f.post(t, "/account/password", url.Values{
		"csrf_token": {token}, "current": {"nope"}, "new": {"new-password"}, "confirm": {"new-password"},
	}, session)
	if body := f.body(t, resp); resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "current password") {
		t.Fatalf("wrong current password: status = %d; body %s", resp.StatusCode, body)
	}

	// Mismatched confirmation is rejected.
	resp = f.post(t, "/account/password", url.Values{
		"csrf_token": {token}, "current": {"old-password"}, "new": {"new-password"}, "confirm": {"other"},
	}, session)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("mismatched confirmation: status = %d, want 400", resp.StatusCode)
	}

	// A correct change works and the old password stops working.
	resp = f.post(t, "/account/password", url.Values{
		"csrf_token": {token}, "current": {"old-password"}, "new": {"new-password"}, "confirm": {"new-password"},
	}, session)
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("change status = %d, want 303", resp.StatusCode)
	}

	oldLogin, err := f.client().PostForm(f.srv.URL+"/login", url.Values{"username": {"admin"}, "password": {"old-password"}})
	if err != nil {
		t.Fatalf("login old: %v", err)
	}
	oldLogin.Body.Close()
	if oldLogin.StatusCode != http.StatusUnauthorized {
		t.Fatalf("old password still works: status = %d", oldLogin.StatusCode)
	}
	f.admin.guard = loginGuard{} // the failed old-password login would stall this one
	f.login(t, "admin", "new-password")
}

func TestAdminResetsUserPassword(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "pw-long-enough")
	bob := f.addUser(t, "bob", "bob-old-password", "user")

	session := f.login(t, "admin", "pw-long-enough")
	token := f.csrfFromGET(t, "/admin/users", session)

	resp := f.post(t, "/admin/users/"+itoa(bob.ID)+"/password", url.Values{
		"csrf_token": {token}, "password": {"bob-new-password"},
	}, session)
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("reset status = %d, want 303", resp.StatusCode)
	}

	// The reset password is temporary: bob lands on the account page and must
	// change it before anything else.
	bobSession := f.loginAfterChange(t, "bob", "bob-new-password", "bob-own-password")

	// A regular user cannot reset anyone's password, including their own via
	// this admin route.
	bobToken := f.csrfFromGET(t, "/", bobSession)
	resp = f.post(t, "/admin/users/"+itoa(bob.ID)+"/password", url.Values{
		"csrf_token": {bobToken}, "password": {"hijack"},
	}, bobSession)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("regular user reset status = %d, want 403", resp.StatusCode)
	}
	f.login(t, "bob", "bob-own-password")
}

// TestLoginPageExplainsFirstStart covers the state a new install is in before
// anyone has signed in.
func TestLoginPageExplainsFirstStart(t *testing.T) {
	f := newFixture(t)
	if err := f.admin.BootstrapAdmin("starter-password"); err != nil {
		t.Fatalf("BootstrapAdmin: %v", err)
	}

	page := f.body(t, f.get(t, "/login", nil))
	if !strings.Contains(page, "First sign-in") {
		t.Fatalf("login page does not mention the first sign-in: %s", page)
	}

	// Once the change is done the hint disappears.
	session := f.loginAfterChange(t, "admin", "starter-password", "chosen-password")
	_ = session
	page = f.body(t, f.get(t, "/login", nil))
	if strings.Contains(page, "First sign-in") {
		t.Fatalf("login page still explains the first sign-in after it happened: %s", page)
	}
}

// TestResetUserPassword covers the recovery path when a password is lost: an
// explicit one-shot reset of a named account, not a reset on every start.
func TestResetUserPassword(t *testing.T) {
	f := newFixture(t)

	// Nothing to reset on an empty database.
	if err := f.admin.ResetUserPassword("admin", "recovered-password"); err == nil {
		t.Fatal("ResetUserPassword succeeded with no user in the database")
	}

	if err := f.admin.BootstrapAdmin("starter-password"); err != nil {
		t.Fatalf("BootstrapAdmin: %v", err)
	}
	if err := f.admin.ResetUserPassword("admin", "recovered-password"); err != nil {
		t.Fatalf("ResetUserPassword: %v", err)
	}

	// The recovered password works and still forces a change.
	session := f.login(t, "admin", "recovered-password")
	if !f.mustChange(t, "admin") {
		t.Fatal("reset did not re-arm the forced password change")
	}
	resp := f.get(t, "/", session)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("GET / after reset: status = %d, want a redirect to /account", resp.StatusCode)
	}

	// A restart does not re-apply the bootstrap password.
	if err := f.admin.BootstrapAdmin("another-password"); err != nil {
		t.Fatalf("BootstrapAdmin after reset: %v", err)
	}
	if err := f.admin.ResetUserPassword("admin", ""); err == nil {
		t.Fatal("ResetUserPassword accepted an empty password")
	}

	// An unknown name fails and leaves the recovered password in place.
	if err := f.admin.ResetUserPassword("nobody", "someone-elses-password"); err == nil {
		t.Fatal("ResetUserPassword succeeded for an unknown user")
	}
	f.login(t, "admin", "recovered-password")
}

// TestResetUserPasswordEnables covers the lockout the recovery exists for: a
// disabled account cannot sign in, so recovering it enables it too.
func TestResetUserPasswordEnables(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "admin-password-1")
	bob := f.addUser(t, "bob", "bob-pw", "user")
	if err := f.db.SetUserDisabled(bob.ID, true); err != nil {
		t.Fatalf("SetUserDisabled: %v", err)
	}

	if err := f.admin.ResetUserPassword("bob", "bob-recovered-pw"); err != nil {
		t.Fatalf("ResetUserPassword: %v", err)
	}
	got, err := f.db.UserByID(bob.ID)
	if err != nil || got.Disabled {
		t.Fatalf("bob after recovery = %+v, %v; want enabled", got, err)
	}
	f.loginAfterChange(t, "bob", "bob-recovered-pw", "bob-own-password")
}

// TestAdminResetKeepsDisabledUserDisabled keeps the two resets apart: the UI
// reset changes a password, while only recovery also lifts a disable.
func TestAdminResetKeepsDisabledUserDisabled(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "admin-password-1")
	bob := f.addUser(t, "bob", "bob-pw", "user")
	if err := f.db.SetUserDisabled(bob.ID, true); err != nil {
		t.Fatalf("SetUserDisabled: %v", err)
	}

	session := f.login(t, "admin", "admin-password-1")
	token := f.csrfFromGET(t, "/admin/users", session)
	resp := f.post(t, "/admin/users/"+itoa(bob.ID)+"/password", url.Values{
		"csrf_token": {token}, "password": {"bob-temp-password"},
	}, session)
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("reset status = %d, want 303", resp.StatusCode)
	}
	got, err := f.db.UserByID(bob.ID)
	if err != nil || !got.Disabled {
		t.Fatalf("bob after a UI reset = %+v, %v; want still disabled", got, err)
	}
}

// TestChangePasswordSignsOutOtherSessions covers the point of changing a
// password: whoever else holds a cookie stops working, while the browser that
// made the change stays signed in.
func TestChangePasswordSignsOutOtherSessions(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "first-password")

	stolen := f.login(t, "admin", "first-password")
	changing := f.login(t, "admin", "first-password")

	token := f.csrfFromGET(t, "/account", changing)
	resp := f.post(t, "/account/password", url.Values{
		"csrf_token": {token}, "current": {"first-password"}, "new": {"second-password"}, "confirm": {"second-password"},
	}, changing)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("change password: status = %d", resp.StatusCode)
	}

	// A fresh cookie was issued, so the changing browser is still signed in.
	fresh := f.sessionFrom(resp)
	if fresh == nil {
		t.Fatal("password change issued no new session cookie; the user is logged out")
	}
	if page := f.get(t, "/account", fresh); page.StatusCode != http.StatusOK {
		t.Fatalf("new session: status = %d, want 200", page.StatusCode)
	}

	for name, cookie := range map[string]*http.Cookie{"stolen": stolen, "old": changing} {
		page := f.get(t, "/account", cookie)
		page.Body.Close()
		if page.StatusCode != http.StatusSeeOther {
			t.Fatalf("%s session: status = %d, want a redirect to login", name, page.StatusCode)
		}
	}
}

// TestAdminResetSignsTheUserOut covers an admin-set temporary password ending
// the user's open sessions.
func TestAdminResetSignsTheUserOut(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "admin-password")
	if _, err := f.db.CreateUser("bob", "$2a$10$"+strings.Repeat("x", 53), "user"); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	bob, err := f.db.UserByUsername("bob")
	if err != nil {
		t.Fatalf("UserByUsername: %v", err)
	}
	bobSession, err := f.db.CreateSession(bob.ID)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	admin := f.login(t, "admin", "admin-password")
	token := f.csrfFromGET(t, "/admin/users", admin)
	resp := f.post(t, "/admin/users/"+itoa(bob.ID)+"/password", url.Values{
		"csrf_token": {token}, "password": {"temporary-one"},
	}, admin)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("reset password: status = %d", resp.StatusCode)
	}

	if _, err := f.db.SessionUser(bobSession); err == nil {
		t.Fatal("bob's session survived an admin password reset")
	}
}

// TestPasswordProblem pins the shared password rule: length bounds and the
// common-password denylist.
func TestPasswordProblem(t *testing.T) {
	cases := []struct {
		password string
		problem  bool
	}{
		{"short", true},
		{"password1234", true},
		{"Password1234!", true},
		{strings.Repeat("a", 73), true},
		{"a-distinct-passphrase", false},
		{"correct-horse-battery", false},
		// The minimum counts characters, not bytes: six 3-byte runes are
		// 18 bytes but only 6 characters; twelve of them pass.
		{"éééééé", true},
		{"éééééééééééé", false},
	}
	for _, tc := range cases {
		if got := passwordProblem(tc.password) != ""; got != tc.problem {
			t.Errorf("passwordProblem(%q) problem = %v, want %v", tc.password, got, tc.problem)
		}
	}
}
