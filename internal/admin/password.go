package admin

import (
	"net/http"
	"strconv"

	"golang.org/x/crypto/bcrypt"
)

// minPasswordLength is the shortest password any entry point accepts.
const minPasswordLength = 8

// accountPage renders the change-password form.
func (a *Admin) accountPage(w http.ResponseWriter, r *http.Request) {
	a.renderAccount(w, http.StatusOK, r, "")
}

// renderAccount renders the account page with optional error text.
func (a *Admin) renderAccount(w http.ResponseWriter, status int, r *http.Request, errMsg string) {
	user, _ := userFrom(r)
	a.render(w, status, "account.html", viewData{
		User:   user,
		CSRF:   a.csrfToken(sessionToken(r)),
		Active: "account",
		Flash:  a.flash(r),
		Error:  errMsg,
	})
}

// changePassword updates the current user's password after verifying the old one.
func (a *Admin) changePassword(w http.ResponseWriter, r *http.Request) {
	user, _ := userFrom(r)
	current := formValue(r, "current")
	next := formValue(r, "new")
	confirm := formValue(r, "confirm")

	switch {
	case bcrypt.CompareHashAndPassword([]byte(user.PasswordHash), []byte(current)) != nil:
		a.renderAccount(w, http.StatusBadRequest, r, "The current password is incorrect.")
		return
	case len(next) < minPasswordLength:
		a.renderAccount(w, http.StatusBadRequest, r, "The new password must be at least 8 characters.")
		return
	case next != confirm:
		a.renderAccount(w, http.StatusBadRequest, r, "The new passwords do not match.")
		return
	}

	if err := a.setPassword(user.ID, next); err != nil {
		a.renderAccount(w, http.StatusInternalServerError, r, "Cannot update the password.")
		return
	}
	if err := a.db.SetMustChangePassword(user.ID, false); err != nil {
		a.renderAccount(w, http.StatusInternalServerError, r, "Cannot update the password.")
		return
	}
	// Every other browser holding a session for this user is now stale; this
	// one gets a fresh cookie so the change does not log its own author out.
	if err := a.renewSession(w, r, user.ID); err != nil {
		a.renderAccount(w, http.StatusInternalServerError, r, "Cannot update the password.")
		return
	}
	http.Redirect(w, r, okWith("/account", "password-changed"), http.StatusSeeOther)
}

// resetUserPassword lets an admin set another account's password.
func (a *Admin) resetUserPassword(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		a.renderUsers(w, http.StatusNotFound, r, "Unknown user.")
		return
	}
	password := formValue(r, "password")
	if len(password) < minPasswordLength {
		a.renderUsers(w, http.StatusBadRequest, r, "The password must be at least 8 characters.")
		return
	}
	if err := a.setPassword(id, password); err != nil {
		a.renderUsers(w, http.StatusNotFound, r, "Unknown user.")
		return
	}
	// An admin-set password is temporary: the user picks their own next login.
	if err := a.db.SetMustChangePassword(id, true); err != nil {
		a.renderUsers(w, http.StatusInternalServerError, r, "Cannot update the password.")
		return
	}
	// Sign the user out everywhere: the old password may have leaked, and that
	// is usually why an admin resets it.
	if err := a.db.DeleteUserSessions(id); err != nil {
		a.renderUsers(w, http.StatusInternalServerError, r, "Cannot update the password.")
		return
	}
	http.Redirect(w, r, okWith("/admin/users", "password-reset"), http.StatusSeeOther)
}

// renewSession drops every session of a user and issues a new one for this
// browser, so a password change signs out everyone else.
func (a *Admin) renewSession(w http.ResponseWriter, r *http.Request, userID int64) error {
	if err := a.db.DeleteUserSessions(userID); err != nil {
		return err
	}
	token, err := a.db.CreateSession(userID)
	if err != nil {
		return err
	}
	a.setSessionCookie(w, r, token)
	return nil
}

// setPassword hashes and stores a new password for a user.
func (a *Admin) setPassword(userID int64, password string) error {
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	return a.db.SetPasswordHash(userID, string(hash))
}
