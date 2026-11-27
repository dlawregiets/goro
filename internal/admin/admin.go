// Package admin serves the management UI.
package admin

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"html/template"
	"io/fs"
	"log"
	"net/http"
	"strconv"
	"strings"

	"goro/internal/crypto"
	"goro/internal/storage"
)

// defaultOpenRouterBase is OpenRouter's public API root.
const defaultOpenRouterBase = "https://openrouter.ai/api/v1"

// sessionCookie is the UI session cookie name.
const sessionCookie = "goro_session"

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static/*
var staticFS embed.FS

// Admin serves the management UI.
type Admin struct {
	db        *storage.DB
	cipher    *crypto.Cipher
	templates *template.Template
	csrfKey   []byte // per-process HMAC key for CSRF tokens

	// openRouterBase is the API root used for per-model endpoint lookups.
	// Tests point it at a fake upstream.
	openRouterBase string
}

// New builds the admin UI.
func New(db *storage.DB, c *crypto.Cipher) *Admin {
	csrfKey := make([]byte, 32)
	if _, err := rand.Read(csrfKey); err != nil {
		panic("admin: cannot read random bytes: " + err.Error())
	}
	return &Admin{
		db:     db,
		cipher: c,
		templates: template.Must(template.New("goro").
			Funcs(template.FuncMap{"mtok": mtok, "tail": tail, "tps": tpsfmt}).
			ParseFS(templateFS, "templates/*.html")),
		csrfKey:        csrfKey,
		openRouterBase: defaultOpenRouterBase,
	}
}

// Handler returns the UI routes.
func (a *Admin) Handler() http.Handler {
	mux := http.NewServeMux()

	static, err := fs.Sub(staticFS, "static")
	if err != nil {
		panic("admin: static files: " + err.Error())
	}
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))

	mux.HandleFunc("GET /login", a.loginPage)
	mux.HandleFunc("POST /login", a.login)
	mux.Handle("POST /logout", a.requireUser(http.HandlerFunc(a.logout)))
	mux.Handle("GET /", a.requireUser(http.HandlerFunc(a.dashboard)))

	mux.Handle("GET /account", a.requireUser(http.HandlerFunc(a.accountPage)))
	mux.Handle("POST /account/password", a.requireUser(http.HandlerFunc(a.changePassword)))

	mux.Handle("GET /audit", a.requireUser(http.HandlerFunc(a.auditPage)))

	mux.Handle("GET /keys", a.requireUser(http.HandlerFunc(a.keysPage)))
	mux.Handle("POST /keys", a.requireUser(http.HandlerFunc(a.createKey)))
	mux.Handle("POST /keys/{id}/revoke", a.requireUser(http.HandlerFunc(a.revokeKey)))

	mux.Handle("GET /admin/users", a.requireAdmin(http.HandlerFunc(a.usersPage)))
	mux.Handle("POST /admin/users", a.requireAdmin(http.HandlerFunc(a.createUser)))
	mux.Handle("POST /admin/users/{id}/password", a.requireAdmin(http.HandlerFunc(a.resetUserPassword)))
	mux.Handle("POST /admin/users/{id}/delete", a.requireAdmin(http.HandlerFunc(a.deleteUser)))

	mux.Handle("GET /admin/providers", a.requireAdmin(http.HandlerFunc(a.providersPage)))
	mux.Handle("POST /admin/providers", a.requireAdmin(http.HandlerFunc(a.createProvider)))
	mux.Handle("GET /admin/providers/{id}/edit", a.requireAdmin(http.HandlerFunc(a.editProviderPage)))
	mux.Handle("POST /admin/providers/{id}", a.requireAdmin(http.HandlerFunc(a.updateProvider)))
	mux.Handle("POST /admin/providers/{id}/delete", a.requireAdmin(http.HandlerFunc(a.deleteProvider)))
	mux.Handle("GET /admin/providers/{id}/models", a.requireAdmin(http.HandlerFunc(a.providerModelsPage)))
	mux.Handle("POST /admin/providers/{id}/models", a.requireAdmin(http.HandlerFunc(a.createModel)))
	mux.Handle("POST /admin/models/{id}/allowlist", a.requireAdmin(http.HandlerFunc(a.setModelAllowlist)))
	mux.Handle("POST /admin/models/{id}/toggle", a.requireAdmin(http.HandlerFunc(a.toggleModel)))
	mux.Handle("POST /admin/models/{id}/delete", a.requireAdmin(http.HandlerFunc(a.deleteModel)))
	return mux
}

// csrfToken derives the CSRF token for a session.
func (a *Admin) csrfToken(sessionToken string) string {
	mac := hmac.New(sha256.New, a.csrfKey)
	mac.Write([]byte(sessionToken))
	return hex.EncodeToString(mac.Sum(nil))
}

// validCSRF reports whether the posted token belongs to this session.
func (a *Admin) validCSRF(r *http.Request, sessionToken string) bool {
	return hmac.Equal([]byte(r.PostFormValue("csrf_token")), []byte(a.csrfToken(sessionToken)))
}

// mtok formats a per-token price as a per-million-token figure, trimming float
// noise to six significant digits.
func mtok(perToken float64) string {
	return strconv.FormatFloat(perToken*1e6, 'g', 6, 64)
}

// tpsfmt formats an optional throughput figure, empty when unknown.
func tpsfmt(throughput *float64) string {
	if throughput == nil {
		return ""
	}
	return strconv.FormatFloat(*throughput, 'f', 1, 64)
}

// tail returns the last "/" segment of an upstream model id.
func tail(modelID string) string {
	_, after, found := strings.CutLast(modelID, "/")
	if !found {
		return modelID
	}
	return after
}

// viewData is the base data every template receives.
type viewData struct {
	User     storage.User
	CSRF     string
	Error    string
	Flash    string
	Active   string
	FirstRun bool
	Data     any
}

// render executes a page template with the shared layout data.
func (a *Admin) render(w http.ResponseWriter, status int, name string, data viewData) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := a.templates.ExecuteTemplate(w, name, data); err != nil {
		// Headers are already written; log-worthy but not recoverable here.
		_ = err
	}
}

// sessionToken extracts the session token from the request cookie.
func sessionToken(r *http.Request) string {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return ""
	}
	return c.Value
}

// requireUser rejects unauthenticated requests and enforces CSRF on mutations.
func (a *Admin) requireUser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := sessionToken(r)
		if token == "" {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		user, err := a.db.SessionUser(token)
		if err != nil {
			// A cookie that no longer resolves (a recreated database, a deleted
			// session) has to be dropped, or the browser keeps sending it and
			// every page bounces to the login form.
			log.Printf("goro: rejected session cookie: %v; clearing it", err)
			a.clearSessionCookie(w, r)
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		if user.MustChangePassword && !passwordChangeAllowed(r.URL.Path) {
			http.Redirect(w, r, "/account", http.StatusSeeOther)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if err := r.ParseForm(); err != nil || !a.validCSRF(r, token) {
				a.render(w, http.StatusForbidden, "error.html", viewData{
					User:  user,
					CSRF:  a.csrfToken(token),
					Error: "Invalid or missing CSRF token. Reload the page and try again.",
				})
				return
			}
		}
		next.ServeHTTP(w, r.WithContext(contextWithUser(r, user)))
	})
}

// passwordChangeAllowed reports whether path is reachable while a user still has
// to change their password.
func passwordChangeAllowed(path string) bool {
	return path == "/account" || path == "/account/password" || path == "/logout"
}

// requireAdmin additionally demands the admin role.
func (a *Admin) requireAdmin(next http.Handler) http.Handler {
	return a.requireUser(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, _ := userFrom(r)
		if user.Role != "admin" {
			a.render(w, http.StatusForbidden, "error.html", viewData{
				User:  user,
				CSRF:  a.csrfToken(sessionToken(r)),
				Error: "Administrators only.",
			})
			return
		}
		next.ServeHTTP(w, r)
	}))
}

// setSessionCookie issues the session cookie.
func (a *Admin) setSessionCookie(w http.ResponseWriter, r *http.Request, token string) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   r.TLS != nil,
		SameSite: http.SameSiteLaxMode,
	})
}

// clearSessionCookie expires the session cookie.
func (a *Admin) clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   r.TLS != nil,
		SameSite: http.SameSiteLaxMode,
	})
}

// flashes maps a redirect code to the confirmation shown on the next page. Only
// these fixed strings are ever rendered, so the query string cannot inject text.
var flashes = map[string]string{
	"provider-added":   "Provider added.",
	"provider-updated": "Provider saved.",
	"provider-deleted": "Provider deleted.",
	"model-added":      "Model exposed. Copy the alias into your harness.",
	"model-toggled":    "Model updated.",
	"model-deleted":    "Model removed.",
	"allowlist-saved":  "Provider allowlist saved.",
	"user-added":       "User added.",
	"user-deleted":     "User deleted.",
	"password-reset":   "Password reset. The user must choose a new one at next sign-in.",
	"key-revoked":      "Key revoked.",
	"password-changed": "Password updated.",
}

// flash resolves the confirmation message for the current request.
func (a *Admin) flash(r *http.Request) string {
	return flashes[r.URL.Query().Get("ok")]
}

// okWith builds a redirect target carrying a flash code.
func okWith(path, code string) string {
	return path + "?ok=" + code
}

// itoa formats an id for URL building.
func itoa(id int64) string {
	return strconv.FormatInt(id, 10)
}

// formValue trims a submitted form field.
func formValue(r *http.Request, name string) string {
	return strings.TrimSpace(r.PostFormValue(name))
}
