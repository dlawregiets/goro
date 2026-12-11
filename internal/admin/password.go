package admin

import (
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"

	"github.com/dlawregiets/goro/internal/storage"
)

// Password length bounds. The minimum keeps dictionary words out; the maximum
// is bcrypt's own input limit, enforced here so an over-long password fails
// with a readable message instead of silently truncating.
const (
	minPasswordLength = 12
	maxPasswordLength = 72
)

// commonPasswords are passwords that meet the length rule but protect
// nothing. The check is exact (case-insensitive, one trailing "!" ignored):
// a hint, not airtight screening.
var commonPasswords = map[string]bool{
	"password1234": true, "password123!": true, "passw0rd1234": true,
	"123456789012": true, "qwertyuiop12": true, "iloveyou1234": true,
	"admin1234567": true, "letmein12345": true, "changeme1234": true,
	"welcome12345": true, "dragon123456": true, "monkey123456": true,
	"football1234": true, "baseball1234": true, "sunshine1234": true,
	"master123456": true, "shadow123456": true, "superman1234": true,
	"trustno12345": true, "login1234567": true, "goro12345678": true,
	"winter123456": true, "summer123456": true, "computer1234": true,
}

// passwordProblem returns why a newly chosen password is not acceptable, or
// "" when it is. Every entry point that sets a user-chosen password uses it.
// The minimum counts characters (runes); the maximum counts bytes, because
// bcrypt's 72-byte input limit is in bytes — a 12-rune password of multibyte
// characters must not sneak past the minimum on byte length alone.
func passwordProblem(password string) string {
	switch {
	case utf8.RuneCountInString(password) < minPasswordLength:
		return "The password must be at least 12 characters."
	case len(password) > maxPasswordLength:
		return "The password must be at most 72 bytes."
	case commonPasswords[strings.ToLower(strings.TrimSuffix(password, "!"))] ||
		commonPasswords[strings.ToLower(password)]:
		return "That password is too common. Choose a less obvious one."
	}
	return ""
}

// accountPage renders the change-password form.
func (a *Admin) accountPage(w http.ResponseWriter, r *http.Request) {
	a.renderAccount(w, http.StatusOK, r, "")
}

// renderAccount renders the account page with optional error text.
func (a *Admin) renderAccount(w http.ResponseWriter, status int, r *http.Request, errMsg string) {
	user, _ := userFrom(r)
	a.render(w, status, "account.html", viewData{
		User:   user,
		CSRF:   a.csrfToken(a.sessionToken(r)),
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

	problem := passwordProblem(next)
	switch {
	case bcrypt.CompareHashAndPassword([]byte(user.PasswordHash), []byte(current)) != nil:
		a.renderAccount(w, http.StatusBadRequest, r, "The current password is incorrect.")
		return
	case next == current:
		a.renderAccount(w, http.StatusBadRequest, r, "The new password must differ from the current one.")
		return
	case problem != "":
		a.renderAccount(w, http.StatusBadRequest, r, problem)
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
	log.Printf("goro: user %q changed their password", user.Username)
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
	if msg := passwordProblem(password); msg != "" {
		a.renderUsers(w, http.StatusBadRequest, r, msg)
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
	actor, _ := userFrom(r)
	log.Printf("goro: admin %q reset the password for user id=%d", actor.Username, id)
	http.Redirect(w, r, okWith("/admin/users", "password-reset"), http.StatusSeeOther)
}
