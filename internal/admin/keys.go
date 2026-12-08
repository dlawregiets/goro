package admin

import (
	"errors"
	"net/http"
	"strconv"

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
	keys, err := a.db.ListAPIKeys(user.ID)
	if err != nil {
		a.render(w, http.StatusInternalServerError, "error.html", viewData{User: user, Error: "Cannot list keys."})
		return
	}

	name := "keys.html"
	if r.Header.Get("HX-Request") == "true" {
		name = "keys-panel"
	}
	a.render(w, status, name, viewData{
		User:   user,
		CSRF:   a.csrfToken(sessionToken(r)),
		Active: "keys",
		Flash:  a.flash(r),
		Error:  errMsg,
		Data:   keysData{Keys: keys, Plaintext: plaintext},
	})
}

// createKey issues a new key and shows its plaintext once.
func (a *Admin) createKey(w http.ResponseWriter, r *http.Request) {
	name := formValue(r, "name")
	if name == "" {
		a.renderKeys(w, http.StatusBadRequest, r, "", "A key name is required.")
		return
	}
	user, _ := userFrom(r)
	_, plaintext, err := a.db.CreateAPIKey(user.ID, name)
	if err != nil {
		a.renderKeys(w, http.StatusInternalServerError, r, "", "Cannot create the key.")
		return
	}
	a.renderKeys(w, http.StatusOK, r, plaintext, "")
}

// revokeKey revokes one of the current user's keys.
func (a *Admin) revokeKey(w http.ResponseWriter, r *http.Request) {
	id, ok := a.ownKey(w, r)
	if !ok {
		return
	}

	if err := a.db.RevokeAPIKey(id); err != nil {
		a.renderKeys(w, http.StatusNotFound, r, "", "Unknown key.")
		return
	}
	if r.Header.Get("HX-Request") == "true" {
		a.renderKeys(w, http.StatusOK, r, "", "")
		return
	}
	http.Redirect(w, r, okWith("/keys", "key-revoked"), http.StatusSeeOther)
}

// deleteKey removes one of the current user's keys. The page only offers this
// for a key no request refers to; a used key can only be revoked, because the
// audit history keeps its id.
func (a *Admin) deleteKey(w http.ResponseWriter, r *http.Request) {
	id, ok := a.ownKey(w, r)
	if !ok {
		return
	}

	if err := a.db.DeleteAPIKey(id); err != nil {
		if errors.Is(err, storage.ErrInUse) {
			a.renderKeys(w, http.StatusConflict, r, "", "This key has request history, so it can only be revoked.")
			return
		}
		a.renderKeys(w, http.StatusNotFound, r, "", "Unknown key.")
		return
	}
	if r.Header.Get("HX-Request") == "true" {
		a.renderKeys(w, http.StatusOK, r, "", "")
		return
	}
	http.Redirect(w, r, okWith("/keys", "key-deleted"), http.StatusSeeOther)
}

// ownKey resolves the {id} path value to a key the current user owns, writing
// the error response itself when it cannot. A key id from another account is
// indistinguishable from a key that does not exist.
func (a *Admin) ownKey(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		a.renderKeys(w, http.StatusNotFound, r, "", "Unknown key.")
		return 0, false
	}
	user, _ := userFrom(r)
	owns, err := a.ownsKey(user.ID, id)
	if err != nil {
		a.renderKeys(w, http.StatusInternalServerError, r, "", "Cannot revoke the key.")
		return 0, false
	}
	if !owns {
		a.renderKeys(w, http.StatusNotFound, r, "", "Unknown key.")
		return 0, false
	}
	return id, true
}

// ownsKey reports whether id belongs to userID.
func (a *Admin) ownsKey(userID, id int64) (bool, error) {
	keys, err := a.db.ListAPIKeys(userID)
	if err != nil {
		return false, err
	}
	for _, k := range keys {
		if k.ID == id {
			return true, nil
		}
	}
	return false, nil
}
