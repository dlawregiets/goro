package admin

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestChangeOwnPassword(t *testing.T) {
	f := newFixture(t)
	if err := f.admin.BootstrapAdmin("old-password"); err != nil {
		t.Fatalf("BootstrapAdmin: %v", err)
	}
	session := f.login(t, "admin", "old-password")
	token := f.csrfFromGET(t, "/account", session)

	// Wrong current password is rejected and changes nothing.
	resp := f.post(t, "/account/password", url.Values{
		"csrf_token": {token}, "current": {"nope"}, "new": {"new-password"}, "confirm": {"new-password"},
	}, session)
	if body := f.body(t, resp); resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "current password") {
		t.Fatalf("wrong current password: status = %d; body %s", resp.StatusCode, body)
	}
	if err := f.admin.BootstrapAdmin("x"); err != nil {
		t.Fatalf("bootstrap: %v", err)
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
	f.login(t, "admin", "new-password")
}

func TestAdminResetsUserPassword(t *testing.T) {
	f := newFixture(t)
	if err := f.admin.BootstrapAdmin("pw"); err != nil {
		t.Fatalf("BootstrapAdmin: %v", err)
	}
	bob := f.addUser(t, "bob", "bob-old-password", "user")

	session := f.login(t, "admin", "pw")
	token := f.csrfFromGET(t, "/admin/users", session)

	resp := f.post(t, "/admin/users/"+itoa(bob.ID)+"/password", url.Values{
		"csrf_token": {token}, "password": {"bob-new-password"},
	}, session)
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("reset status = %d, want 303", resp.StatusCode)
	}

	f.login(t, "bob", "bob-new-password")

	// A regular user cannot reset anyone's password, including their own via
	// this admin route.
	bobSession := f.login(t, "bob", "bob-new-password")
	bobToken := f.csrfFromGET(t, "/", bobSession)
	resp = f.post(t, "/admin/users/"+itoa(bob.ID)+"/password", url.Values{
		"csrf_token": {bobToken}, "password": {"hijack"},
	}, bobSession)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("regular user reset status = %d, want 403", resp.StatusCode)
	}
	f.login(t, "bob", "bob-new-password")
}
