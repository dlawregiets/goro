package admin

import (
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/dlawregiets/goro/internal/storage"
)

// keysData is the keys page payload.
type keysData struct {
	Keys      []storage.APIKey
	Plaintext string
}

// keysPage lists the current user's keys.
func (a *Admin) keysPage(w http.ResponseWriter, r *http.Request) {
	a.renderKeys(w, http.StatusOK, r, "", "")
}

// renderKeys renders the keys page, or only its panel for htmx requests.
func (a *Admin) renderKeys(w http.ResponseWriter, status int, r *http.Request, plaintext, errMsg string) {
	user, _ := userFrom(r)
	// Including expired (marked Expired in the template): owners must be
	// able to see and revoke their own expired keys, matching the admin page.
	keys, err := a.db.ListAPIKeysIncludingExpired(user.ID)
	if err != nil {
		a.render(w, http.StatusInternalServerError, "error.html", viewData{User: user, Error: "Cannot list keys."})
		return
	}

	name := "keys.html"
	if r.Header.Get("HX-Request") == "true" {
		name = "keys-panel"
		// htmx does not swap non-2xx responses, so a validation error
		// rendered into the panel would never reach the user. The error
		// lives in the panel template; answer 200 for HX form errors so
		// the swap actually happens.
		if errMsg != "" {
			status = http.StatusOK
		}
	}
	a.render(w, status, name, viewData{
		User:   user,
		CSRF:   a.csrfToken(a.sessionToken(r)),
		Active: "keys",
		Flash:  a.flash(r),
		Error:  errMsg,
		Data:   keysData{Keys: keys, Plaintext: plaintext},
	})
}

// createKey issues a new key and shows its plaintext once. An optional
// expires_days field bounds the key's life; blank means it never expires.
func (a *Admin) createKey(w http.ResponseWriter, r *http.Request) {
	name := formValue(r, "name")
	if name == "" {
		a.renderKeys(w, http.StatusBadRequest, r, "", "A key name is required.")
		return
	}
	var expiresAt *time.Time
	if days := strings.TrimSpace(r.PostFormValue("expires_days")); days != "" {
		n, err := strconv.Atoi(days)
		if err != nil || n < 1 || n > 3650 {
			a.renderKeys(w, http.StatusBadRequest, r, "", "Expiry must be a whole number of days between 1 and 3650, or blank for never.")
			return
		}
		t := time.Now().UTC().Add(time.Duration(n) * 24 * time.Hour)
		expiresAt = new(t)
	}
	user, _ := userFrom(r)
	_, plaintext, err := a.db.CreateAPIKeyExpiring(user.ID, name, expiresAt)
	if err != nil {
		a.renderKeys(w, http.StatusInternalServerError, r, "", "Cannot create the key.")
		return
	}
	log.Printf("goro: user %q created API key %q", user.Username, name)
	a.renderKeys(w, http.StatusOK, r, plaintext, "")
}

// revokeKey revokes one of the current user's keys.
func (a *Admin) revokeKey(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		a.renderKeys(w, http.StatusNotFound, r, "", "Unknown key.")
		return
	}

	user, _ := userFrom(r)
	// Ownership is checked server-side: a key id from another account is
	// indistinguishable from a key that does not exist.
	owns, err := a.ownsKey(user.ID, id)
	if err != nil {
		a.renderKeys(w, http.StatusInternalServerError, r, "", "Cannot revoke the key.")
		return
	}
	if !owns {
		a.renderKeys(w, http.StatusNotFound, r, "", "Unknown key.")
		return
	}

	if err := a.db.RevokeAPIKey(id); err != nil {
		a.renderKeys(w, http.StatusNotFound, r, "", "Unknown key.")
		return
	}
	log.Printf("goro: user %q revoked API key id=%d", user.Username, id)
	if r.Header.Get("HX-Request") == "true" {
		a.renderKeys(w, http.StatusOK, r, "", "")
		return
	}
	http.Redirect(w, r, okWith("/keys", "key-revoked"), http.StatusSeeOther)
}

// ownsKey reports whether id belongs to userID.
// ownsKey reports whether key id belongs to userID. It resolves the owner
// directly rather than listing the user's keys: the list view hides expired
// keys (which must still be revocable) and treats userID 0 as "every user",
// which a scoped ownership check must never silently mean.
func (a *Admin) ownsKey(userID, id int64) (bool, error) {
	if userID <= 0 {
		return false, nil
	}
	owner, err := a.db.APIKeyUserID(id)
	if errors.Is(err, storage.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return owner == userID, nil
}
