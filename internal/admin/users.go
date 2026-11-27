package admin

import (
	"errors"
	"log"
	"net/http"
	"strconv"

	"golang.org/x/crypto/bcrypt"

	"github.com/dlawregiets/goro/internal/storage"
)

// usersData is the users page payload.
type usersData struct {
	Users []storage.User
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

// deleteUser removes an account.
func (a *Admin) deleteUser(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		a.renderUsers(w, http.StatusNotFound, r, "Unknown user.")
		return
	}
	user, _ := userFrom(r)
	if id == user.ID {
		a.renderUsers(w, http.StatusBadRequest, r, "You cannot delete your own account.")
		return
	}
	if err := a.db.DeleteUser(id); err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			a.renderUsers(w, http.StatusNotFound, r, "Unknown user.")
			return
		}
		log.Printf("goro: delete user %d: %v", id, err)
		a.renderUsers(w, http.StatusInternalServerError, r, "Cannot delete that user.")
		return
	}
	http.Redirect(w, r, okWith("/admin/users", "user-deleted"), http.StatusSeeOther)
}
