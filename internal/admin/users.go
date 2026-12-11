package admin

import (
	"errors"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/crypto/bcrypt"

	"github.com/dlawregiets/goro/internal/storage"
)

// usersData is the users page payload.
type usersData struct {
	Users []storage.User
	// KeysByUser lists each user's live API keys so an admin can revoke a
	// compromised key without disabling the whole account.
	KeysByUser map[int64][]storage.APIKey
}

// userModelsData is the per-user model access page payload.
type userModelsData struct {
	Target storage.User
	Models []userModelRow
	// All is true when the user may use every model, so the page can tick the
	// override box.
	All bool
}

// userModelRow is one alias with its tick state.
type userModelRow struct {
	Alias   string
	Enabled bool
	Granted bool
}

// usersPage lists users and offers the create form.
func (a *Admin) usersPage(w http.ResponseWriter, r *http.Request) {
	a.renderUsers(w, http.StatusOK, r, "")
}

// renderUsers renders the users page with optional error text.
func (a *Admin) renderUsers(w http.ResponseWriter, status int, r *http.Request, errMsg string) {
	user, _ := userFrom(r)
	users, err := a.db.ListUsers()
	if err != nil {
		a.render(w, http.StatusInternalServerError, "error.html", viewData{User: user, Error: "Cannot list users."})
		return
	}
	// Including expired: the admin must be able to see (marked Expired) and
	// revoke a key whose expiry has passed, not lose sight of it.
	keys, err := a.db.ListAPIKeysIncludingExpired(0)
	if err != nil {
		a.render(w, http.StatusInternalServerError, "error.html", viewData{User: user, Error: "Cannot list API keys."})
		return
	}
	keysByUser := make(map[int64][]storage.APIKey)
	for _, k := range keys {
		keysByUser[k.UserID] = append(keysByUser[k.UserID], k)
	}
	a.render(w, status, "users.html", viewData{
		User:   user,
		CSRF:   a.csrfToken(a.sessionToken(r)),
		Active: "users",
		Flash:  a.flash(r),
		Error:  errMsg,
		Data:   usersData{Users: users, KeysByUser: keysByUser},
	})
}

// createUser handles the add-user form.
func (a *Admin) createUser(w http.ResponseWriter, r *http.Request) {
	username := formValue(r, "username")
	password := formValue(r, "password")
	role := formValue(r, "role")

	if username == "" || (role != "admin" && role != "user") {
		a.renderUsers(w, http.StatusBadRequest, r, "Username and a valid role are required.")
		return
	}
	if len(username) > 64 || strings.ContainsFunc(username, func(c rune) bool {
		return unicode.IsSpace(c) || unicode.IsControl(c)
	}) {
		a.renderUsers(w, http.StatusBadRequest, r, "The username cannot contain spaces or control characters, and must be at most 64 characters.")
		return
	}
	if msg := passwordProblem(password); msg != "" {
		a.renderUsers(w, http.StatusBadRequest, r, msg)
		return
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		a.renderUsers(w, http.StatusInternalServerError, r, "Cannot hash the password.")
		return
	}
	if _, err := a.db.CreateUser(username, string(hash), role); err != nil {
		a.renderUsers(w, http.StatusBadRequest, r, saveError(err, "That username is already taken."))
		return
	}
	actor, _ := userFrom(r)
	log.Printf("goro: admin %q created user %q role=%s", actor.Username, username, role)
	http.Redirect(w, r, okWith("/admin/users", "user-added"), http.StatusSeeOther)
}

// toggleUser disables an account or enables it again. The form sends the state
// it asked for, so a stale page cannot flip the account the other way. Disabling
// revokes its keys and signs it out, but keeps its requests for the audit log
// and graphs.
func (a *Admin) toggleUser(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		a.renderUsers(w, http.StatusNotFound, r, "Unknown user.")
		return
	}
	user, _ := userFrom(r)
	if id == user.ID {
		a.renderUsers(w, http.StatusBadRequest, r, "You cannot change your own account status.")
		return
	}
	var disabled bool
	switch formValue(r, "disabled") {
	case "1":
		disabled = true
	case "0":
	default:
		a.renderUsers(w, http.StatusBadRequest, r, "Choose whether to enable or disable the account.")
		return
	}
	if err := a.db.SetUserDisabled(id, disabled); err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			a.renderUsers(w, http.StatusNotFound, r, "Unknown user.")
			return
		}
		log.Printf("goro: toggle user %d: %v", id, err)
		a.renderUsers(w, http.StatusInternalServerError, r, "Cannot change that user.")
		return
	}
	flash := "user-disabled"
	if !disabled {
		flash = "user-enabled"
	}
	log.Printf("goro: admin %q set user id=%d disabled=%v", user.Username, id, disabled)
	http.Redirect(w, r, okWith("/admin/users", flash), http.StatusSeeOther)
}

// revokeUserKey revokes one of user {id}'s API keys at an admin's request. A
// key id that belongs to somebody else is indistinguishable from a missing
// one (mirrors the self-service revoke in keys.go).
func (a *Admin) revokeUserKey(w http.ResponseWriter, r *http.Request) {
	userID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		a.renderUsers(w, http.StatusNotFound, r, "Unknown user.")
		return
	}
	keyID, err := strconv.ParseInt(r.PathValue("key_id"), 10, 64)
	if err != nil {
		a.renderUsers(w, http.StatusNotFound, r, "Unknown key.")
		return
	}
	owns, err := a.ownsKey(userID, keyID)
	if err != nil {
		a.renderUsers(w, http.StatusInternalServerError, r, "Cannot revoke the key.")
		return
	}
	if !owns {
		a.renderUsers(w, http.StatusNotFound, r, "Unknown key.")
		return
	}
	if err := a.db.RevokeAPIKey(keyID); err != nil {
		a.renderUsers(w, http.StatusNotFound, r, "Unknown key.")
		return
	}
	actor, _ := userFrom(r)
	log.Printf("goro: admin %q revoked API key id=%d of user id=%d", actor.Username, keyID, userID)
	http.Redirect(w, r, okWith("/admin/users", "key-revoked"), http.StatusSeeOther)
}

// userModelsPage shows which models one user may use.
func (a *Admin) userModelsPage(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		a.renderUsers(w, http.StatusNotFound, r, "Unknown user.")
		return
	}
	a.renderUserModels(w, http.StatusOK, r, id, "")
}

// renderUserModels renders the grant page, listing every exposed model so a
// save never drops a grant for a model that is merely disabled.
func (a *Admin) renderUserModels(w http.ResponseWriter, status int, r *http.Request, id int64, errMsg string) {
	admin, _ := userFrom(r)
	target, err := a.db.UserByID(id)
	if errors.Is(err, storage.ErrNotFound) {
		a.renderUsers(w, http.StatusNotFound, r, "Unknown user.")
		return
	}
	if err != nil {
		a.render(w, http.StatusInternalServerError, "error.html", viewData{User: admin, Error: "Cannot load that user."})
		return
	}
	models, err := a.db.ListModels(false)
	if err != nil {
		a.render(w, http.StatusInternalServerError, "error.html", viewData{User: admin, Error: "Cannot list models."})
		return
	}

	rows := make([]userModelRow, 0, len(models))
	for _, m := range models {
		rows = append(rows, userModelRow{
			Alias:   m.Alias,
			Enabled: m.Enabled,
			Granted: target.AllowedModels == nil || slices.Contains(target.AllowedModels, m.Alias),
		})
	}

	a.render(w, status, "user-models.html", viewData{
		User:   admin,
		CSRF:   a.csrfToken(a.sessionToken(r)),
		Active: "users",
		Flash:  a.flash(r),
		Error:  errMsg,
		Data:   userModelsData{Target: target, Models: rows, All: target.AllowedModels == nil},
	})
}

// saveUserModels stores a user's grant. The "every model" box wins; otherwise
// the ticked aliases are the whole grant, so ticking none means no access.
func (a *Admin) saveUserModels(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		a.renderUsers(w, http.StatusNotFound, r, "Unknown user.")
		return
	}
	if err := r.ParseForm(); err != nil {
		a.renderUserModels(w, http.StatusBadRequest, r, id, "Malformed form submission.")
		return
	}

	var aliases []string
	if r.PostFormValue("all_models") == "" {
		aliases = []string{} // restricted to nothing, which is a real setting
		for _, alias := range r.PostForm["model"] {
			if alias = strings.TrimSpace(alias); alias != "" {
				aliases = append(aliases, alias)
			}
		}
	}

	if err := a.db.SetUserAllowedModels(id, aliases); err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			a.renderUsers(w, http.StatusNotFound, r, "Unknown user.")
			return
		}
		a.renderUserModels(w, http.StatusInternalServerError, r, id, "Cannot save model access.")
		return
	}
	http.Redirect(w, r, okWith("/admin/users", "models-saved"), http.StatusSeeOther)
}
