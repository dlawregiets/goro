package admin

import (
	"errors"
	"net/http"
	"strconv"

	"golang.org/x/crypto/bcrypt"

	"github.com/dlawregiets/goro/internal/storage"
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

	hash, err := bcrypt.GenerateFromPassword([]byte(next), bcrypt.DefaultCost)
	if err != nil {
		a.renderAccount(w, http.StatusInternalServerError, r, "Cannot update the password.")
		return
	}
	// One transaction: hash, flag and session revocation apply together, and a
	// concurrent change armed with a stale old hash is rejected whole.
	if err := a.db.ChangePassword(user.ID, user.PasswordHash, string(hash), false); err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			a.renderAccount(w, http.StatusBadRequest, r, "The current password is incorrect.")
			return
		}
		a.renderAccount(w, http.StatusInternalServerError, r, "Cannot update the password.")
		return
	}
	// The transaction revoked every session; this browser gets a fresh cookie so
	// the change does not log its own author out.
	token, err := a.db.CreateSession(user.ID)
	if err != nil {
		a.renderAccount(w, http.StatusInternalServerError, r, "Cannot update the password.")
		return
	}
	a.setSessionCookie(w, r, token)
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
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		a.renderUsers(w, http.StatusInternalServerError, r, "Cannot update the password.")
		return
	}
	// One transaction: the new hash, the forced change and the sign-out of the
	// user's every session apply together. The old password may have leaked,
	// and that is usually why an admin resets it.
	if err := a.db.ResetPassword(id, string(hash), true); err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			a.renderUsers(w, http.StatusNotFound, r, "Unknown user.")
			return
		}
		a.renderUsers(w, http.StatusInternalServerError, r, "Cannot update the password.")
		return
	}
	http.Redirect(w, r, okWith("/admin/users", "password-reset"), http.StatusSeeOther)
}
