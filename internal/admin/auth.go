package admin

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"log"
	"net/http"

	"golang.org/x/crypto/bcrypt"

	"github.com/dlawregiets/goro/internal/storage"
)

// dummyPasswordHash is a bcrypt hash of a throwaway password, compared when no
// user matches so an unknown username costs the same as a known one.
const dummyPasswordHash = "$2a$10$i1IG5bFhv3g6RCI0ngu67OezkbOgQ/ynlB5xfYb/nhUNkG2/OmKSS"

// userKey is the context key holding the authenticated user.
type userKey struct{}

// contextWithUser stashes the authenticated user on the request context.
func contextWithUser(r *http.Request, u storage.User) context.Context {
	return context.WithValue(r.Context(), userKey{}, u)
}

// userFrom returns the authenticated user.
func userFrom(r *http.Request) (storage.User, bool) {
	u, ok := r.Context().Value(userKey{}).(storage.User)
	return u, ok
}

// ResetAdminPassword sets the admin password once, for recovery from a lost
// password, and re-arms the forced change. Unlike BootstrapAdmin it is never
// called automatically.
func (a *Admin) ResetAdminPassword(password string) error {
	if password == "" {
		return errors.New("a password is required")
	}
	users, err := a.db.ListUsers()
	if err != nil {
		return err
	}
	admin, found := findAdmin(users)
	if !found {
		return errors.New("no admin account to reset")
	}
	if err := a.setPassword(admin.ID, password); err != nil {
		return err
	}
	if err := a.db.SetMustChangePassword(admin.ID, true); err != nil {
		return err
	}
	// Recovery means the old password is gone: every open session goes with it.
	if err := a.db.DeleteUserSessions(admin.ID); err != nil {
		return err
	}
	log.Printf("goro: admin password reset; a new password must be chosen at next sign-in")
	return nil
}

// findAdmin returns the first admin account.
func findAdmin(users []storage.User) (storage.User, bool) {
	for _, u := range users {
		if u.Role == "admin" {
			return u, true
		}
	}
	return storage.User{}, false
}

// BootstrapAdmin creates the first admin on a fresh database, using the
// configured password or a generated one printed to stdout. The new admin must
// change that password before using anything else. On later starts it does
// nothing: GORO_ADMIN_PASSWORD is a first-start value, never a live reset.
func (a *Admin) BootstrapAdmin(password string) error {
	users, err := a.db.ListUsers()
	if err != nil {
		return err
	}
	if len(users) > 0 {
		if _, found := findAdmin(users); !found {
			log.Printf("goro: no admin account exists; refusing to create one on a non-empty database")
		}
		return nil
	}

	generated := false
	if password == "" {
		buf := make([]byte, 12)
		if _, err := rand.Read(buf); err != nil {
			return err
		}
		password = base64.RawURLEncoding.EncodeToString(buf)
		generated = true
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	admin, err := a.db.CreateUser("admin", string(hash), "admin")
	if err != nil {
		return err
	}
	if err := a.db.SetMustChangePassword(admin.ID, true); err != nil {
		return err
	}
	if password != "" {
		log.Printf("goro: first start: created admin with the password from GORO_ADMIN_PASSWORD; a new password must be chosen at first sign-in")
	}
	if generated {
		log.Printf("goro: first-start admin password: %s (change it after signing in)", password)
	}
	return nil
}

// loginPage renders the login form, explaining the first-start state when the
// admin still has to choose a password.
func (a *Admin) loginPage(w http.ResponseWriter, r *http.Request) {
	a.render(w, http.StatusOK, "login.html", viewData{FirstRun: a.firstRunPending()})
}

// firstRunPending reports whether the only admin still needs to change the
// starter password.
func (a *Admin) firstRunPending() bool {
	users, err := a.db.ListUsers()
	if err != nil {
		return false
	}
	admin, found := findAdmin(users)
	return found && admin.MustChangePassword
}

// login authenticates a username and password.
func (a *Admin) login(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		a.render(w, http.StatusBadRequest, "login.html", viewData{Error: "Malformed form submission."})
		return
	}
	username := formValue(r, "username")
	password := formValue(r, "password")

	user, err := a.db.UserByUsername(username)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		a.render(w, http.StatusInternalServerError, "login.html", viewData{Error: "Internal error."})
		return
	}
	// An unknown username is compared against a throwaway hash, so the response
	// takes as long as a wrong password and cannot reveal which accounts exist.
	hash := user.PasswordHash
	if err != nil {
		hash = dummyPasswordHash
	}
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) != nil {
		a.render(w, http.StatusUnauthorized, "login.html", viewData{Error: "Invalid username or password."})
		return
	}

	token, err := a.db.CreateSession(user.ID)
	if err != nil {
		a.render(w, http.StatusInternalServerError, "login.html", viewData{Error: "Internal error."})
		return
	}
	a.setSessionCookie(w, r, token)
	if user.MustChangePassword {
		http.Redirect(w, r, "/account", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// logout ends the session.
func (a *Admin) logout(w http.ResponseWriter, r *http.Request) {
	token := sessionToken(r)
	if token != "" {
		if err := a.db.DeleteSession(token); err != nil {
			_ = err
		}
	}
	a.clearSessionCookie(w, r)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}
