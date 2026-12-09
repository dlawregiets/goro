package admin

import (
	"errors"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/crypto/bcrypt"

	"github.com/dlawregiets/goro/internal/storage"
)

// usersData is the users page payload.
type usersData struct {
	Users []storage.User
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
	a.render(w, status, "users.html", viewData{
		User:   user,
		CSRF:   a.csrfToken(sessionToken(r)),
		Active: "users",
		Flash:  a.flash(r),
		Error:  errMsg,
		Data:   usersData{Users: users},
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
	if len(password) < minPasswordLength {
		a.renderUsers(w, http.StatusBadRequest, r, "The password must be at least 8 characters.")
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
	http.Redirect(w, r, okWith("/admin/users", "user-added"), http.StatusSeeOther)
}

// toggleUser disables an account or enables it again. Disabling revokes its
// keys and signs it out, but keeps its requests for the audit log and graphs.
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
	target, err := a.db.UserByID(id)
	if errors.Is(err, storage.ErrNotFound) {
		a.renderUsers(w, http.StatusNotFound, r, "Unknown user.")
		return
	}
	if err != nil {
		log.Printf("goro: load user %d: %v", id, err)
		a.renderUsers(w, http.StatusInternalServerError, r, "Cannot load that user.")
		return
	}
	if err := a.db.SetUserDisabled(id, !target.Disabled); err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			a.renderUsers(w, http.StatusNotFound, r, "Unknown user.")
			return
		}
		log.Printf("goro: toggle user %d: %v", id, err)
		a.renderUsers(w, http.StatusInternalServerError, r, "Cannot change that user.")
		return
	}
	flash := "user-disabled"
	if target.Disabled {
		flash = "user-enabled"
	}
	http.Redirect(w, r, okWith("/admin/users", flash), http.StatusSeeOther)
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
		CSRF:   a.csrfToken(sessionToken(r)),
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
