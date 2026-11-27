package admin

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"log"
	"net/http"

	"golang.org/x/crypto/bcrypt"

	"goro/internal/storage"
)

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

// BootstrapAdmin makes sure an admin account exists. A non-empty password is
// authoritative: it is applied at every start, so a restart with a new
// GORO_ADMIN_PASSWORD always yields a working login. An empty password leaves an
// existing admin untouched and, on a fresh database, generates one and prints it
// once.
func (a *Admin) BootstrapAdmin(password string) error {
	users, err := a.db.ListUsers()
	if err != nil {
		return err
	}

	if admin, found := findAdmin(users); found {
		if password == "" {
			return nil
		}
		// Comparing first keeps the common case free of writes.
		if bcrypt.CompareHashAndPassword([]byte(admin.PasswordHash), []byte(password)) == nil {
			return nil
		}
		if err := a.setPassword(admin.ID, password); err != nil {
			return err
		}
		log.Printf("goro: admin password updated from GORO_ADMIN_PASSWORD")
		return nil
	}

	// No admin yet: only invent one when asked, so an operator who renamed or
	// removed the admin is not silently given a second one.
	if len(users) > 0 && password == "" {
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
	if _, err := a.db.CreateUser("admin", string(hash), "admin"); err != nil {
		return err
	}
	if generated {
		log.Printf("goro: created admin user with generated password: %s", password)
	}
	return nil
}

// findAdmin returns the first admin account, if there is one.
func findAdmin(users []storage.User) (storage.User, bool) {
	for _, u := range users {
		if u.Role == "admin" {
			return u, true
		}
	}
	return storage.User{}, false
}

// loginPage renders the login form.
func (a *Admin) loginPage(w http.ResponseWriter, r *http.Request) {
	a.render(w, http.StatusOK, "login.html", viewData{})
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
	if err != nil || bcrypt.CompareHashAndPassword([]byte(user.PasswordHash), []byte(password)) != nil {
		a.render(w, http.StatusUnauthorized, "login.html", viewData{Error: "Invalid username or password."})
		return
	}

	token, err := a.db.CreateSession(user.ID)
	if err != nil {
		a.render(w, http.StatusInternalServerError, "login.html", viewData{Error: "Internal error."})
		return
	}
	a.setSessionCookie(w, r, token)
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
