// Package admin serves the management UI.
package admin

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/dlawregiets/goro/internal/catalog"
	"github.com/dlawregiets/goro/internal/crypto"
	"github.com/dlawregiets/goro/internal/storage"
)

// defaultOpenRouterBase is OpenRouter's public API root.
const defaultOpenRouterBase = "https://openrouter.ai/api/v1"

// sessionCookie is the UI session cookie name in plain-HTTP development
// mode. In secure mode the __Host- prefix applies instead (see cookieName).
const sessionCookie = "goro_session"

// hostSessionCookie is the secure-mode cookie name. The __Host- prefix makes
// browsers refuse it from subdomains or without Secure/Path=/, which blocks
// session-cookie tossing from a hostile subdomain of the same site.
const hostSessionCookie = "__Host-goro_session"

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static/*
var staticFS embed.FS

// Admin serves the management UI.
type Admin struct {
	db        *storage.DB
	cipher    *crypto.Cipher
	templates *template.Template

	// plainHTTP is true only when the operator explicitly chose the
	// development-only GORO_INSECURE_HTTP. Loopback mode serves behind a
	// TLS-terminating proxy, so its cookies stay Secure even though r.TLS is
	// nil.
	plainHTTP bool

	// guard slows repeated password guessing per client IP; the database
	// counter in LoginFailures slows it per account from every IP.
	guard loginGuard

	// allowPrivateProviders permits provider base URLs on private or
	// reserved addresses (GORO_ALLOW_PRIVATE_PROVIDERS). Loopback is always
	// allowed, for local gateways.
	allowPrivateProviders bool

	// trustForwardedHost honors X-Forwarded-Host in the login CSRF check.
	// Only a TLS-terminating proxy between browser and Goro needs it, so it
	// is opt-in (or implied by loopback mode, which is proxy-only by design).
	trustForwardedHost bool

	// openRouterBase is the API root used for per-model endpoint lookups.
	// Tests point it at a fake upstream.
	openRouterBase string

	// dev is the models.dev snapshot the provider picker reads. Tests point it
	// at a fake snapshot.
	dev *catalog.DevSource

	// manual caches the /models list of each provider entered by hand, so a
	// page view does not wait on the provider on every load.
	manual manualList
}

// New builds the admin UI. modelsDevURL is the models.dev snapshot the provider
// picker reads; tests point it at a fake snapshot. allowPrivateProviders and
// trustForwardedHost mirror their GORO_* switches (see the fields).
func New(db *storage.DB, c *crypto.Cipher, plainHTTP bool, modelsDevURL string, allowPrivateProviders, trustForwardedHost bool) *Admin {
	return &Admin{
		db:     db,
		cipher: c,
		templates: template.Must(template.New("goro").
			Funcs(template.FuncMap{"mtok": mtok, "tail": tail, "tps": tpsfmt, "comma": comma, "abbr": abbr, "uncached": uncached}).
			ParseFS(templateFS, "templates/*.html")),
		plainHTTP:             plainHTTP,
		allowPrivateProviders: allowPrivateProviders,
		trustForwardedHost:    trustForwardedHost,
		openRouterBase:        defaultOpenRouterBase,
		dev:                   catalog.NewDevSource(modelsDevURL),
	}
}

// Handler returns the UI routes.
func (a *Admin) Handler() http.Handler {
	mux := http.NewServeMux()

	static, err := fs.Sub(staticFS, "static")
	if err != nil {
		panic("admin: static files: " + err.Error())
	}
	// The file server would list the embedded directory at /static/; only
	// files are served.
	files := http.FileServerFS(static)
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// After stripping, the directory itself arrives as "" (from
		// /static/) or with a trailing slash.
		if r.URL.Path == "" || strings.HasSuffix(r.URL.Path, "/") {
			http.NotFound(w, r)
			return
		}
		files.ServeHTTP(w, r)
	})))

	mux.HandleFunc("GET /login", a.loginPage)
	mux.HandleFunc("POST /login", a.login)
	mux.Handle("POST /logout", a.requireUser(http.HandlerFunc(a.logout)))
	mux.Handle("GET /{$}", a.requireUser(http.HandlerFunc(a.dashboard)))
	mux.Handle("GET /stats", a.requireUser(http.HandlerFunc(a.statsPage)))

	mux.Handle("GET /account", a.requireUser(http.HandlerFunc(a.accountPage)))
	mux.Handle("POST /account/password", a.requireUser(http.HandlerFunc(a.changePassword)))

	mux.Handle("GET /audit", a.requireUser(http.HandlerFunc(a.auditPage)))

	mux.Handle("GET /keys", a.requireUser(http.HandlerFunc(a.keysPage)))
	mux.Handle("POST /keys", a.requireUser(http.HandlerFunc(a.createKey)))
	mux.Handle("POST /keys/{id}/revoke", a.requireUser(http.HandlerFunc(a.revokeKey)))

	mux.Handle("GET /admin/users", a.requireAdmin(http.HandlerFunc(a.usersPage)))
	mux.Handle("POST /admin/users", a.requireAdmin(http.HandlerFunc(a.createUser)))
	mux.Handle("GET /admin/users/{id}/models", a.requireAdmin(http.HandlerFunc(a.userModelsPage)))
	mux.Handle("POST /admin/users/{id}/models", a.requireAdmin(http.HandlerFunc(a.saveUserModels)))
	mux.Handle("POST /admin/users/{id}/password", a.requireAdmin(http.HandlerFunc(a.resetUserPassword)))
	mux.Handle("POST /admin/users/{id}/toggle", a.requireAdmin(http.HandlerFunc(a.toggleUser)))
	mux.Handle("POST /admin/users/{id}/keys/{key_id}/revoke", a.requireAdmin(http.HandlerFunc(a.revokeUserKey)))

	mux.Handle("GET /admin/providers", a.requireAdmin(http.HandlerFunc(a.providersPage)))
	mux.Handle("POST /admin/providers", a.requireAdmin(http.HandlerFunc(a.createProvider)))
	mux.Handle("GET /admin/providers/{id}/edit", a.requireAdmin(http.HandlerFunc(a.editProviderPage)))
	mux.Handle("GET /admin/providers/{id}", a.requireAdmin(http.HandlerFunc(a.providerPage)))
	mux.Handle("POST /admin/providers/{id}", a.requireAdmin(http.HandlerFunc(a.updateProvider)))
	mux.Handle("POST /admin/providers/{id}/delete", a.requireAdmin(http.HandlerFunc(a.deleteProvider)))
	mux.Handle("POST /admin/providers/{id}/toggle", a.requireAdmin(http.HandlerFunc(a.toggleProvider)))
	mux.Handle("GET /admin/providers/{id}/models", a.requireAdmin(http.HandlerFunc(a.providerModelsPage)))
	mux.Handle("POST /admin/providers/{id}/models", a.requireAdmin(http.HandlerFunc(a.createModel)))
	mux.Handle("POST /admin/models/{id}/upstream", a.requireAdmin(http.HandlerFunc(a.setModelUpstream)))
	mux.Handle("POST /admin/models/{id}/allowlist", a.requireAdmin(http.HandlerFunc(a.setModelAllowlist)))
	mux.Handle("POST /admin/models/{id}/headers", a.requireAdmin(http.HandlerFunc(a.setModelExtraHeaders)))
	mux.Handle("POST /admin/models/{id}/reasoning", a.requireAdmin(http.HandlerFunc(a.setModelReasoning)))
	mux.Handle("POST /admin/models/{id}/limits", a.requireAdmin(http.HandlerFunc(a.setModelLimits)))
	mux.Handle("POST /admin/models/{id}/temperature", a.requireAdmin(http.HandlerFunc(a.setModelTemperature)))
	mux.Handle("POST /admin/models/{id}/toggle", a.requireAdmin(http.HandlerFunc(a.toggleModel)))
	mux.Handle("POST /admin/models/{id}/delete", a.requireAdmin(http.HandlerFunc(a.deleteModel)))
	return mux
}

// csrfToken derives the CSRF token for a session from the session token itself.
// Deriving it per process instead would break every open form on restart, since
// sessions outlive the process that created them.
func (a *Admin) csrfToken(sessionToken string) string {
	sum := sha256.Sum256([]byte("goro-csrf:" + sessionToken))
	return hex.EncodeToString(sum[:])
}

// validCSRF reports whether the posted token belongs to this session.
func (a *Admin) validCSRF(r *http.Request, sessionToken string) bool {
	return subtle.ConstantTimeCompare(
		[]byte(r.PostFormValue("csrf_token")), []byte(a.csrfToken(sessionToken))) == 1
}

// mtok formats a per-token price as a per-million-token figure, trimming float
// noise to six significant digits.
func mtok(perToken float64) string {
	return strconv.FormatFloat(perToken*1e6, 'g', 6, 64)
}

// comma groups a count in thousands so long token totals stay readable. It
// takes any so the same helper serves the int and int64 counters in templates.
func comma(v any) string {
	var digits string
	switch n := v.(type) {
	case int:
		digits = strconv.Itoa(n)
	case int64:
		digits = strconv.FormatInt(n, 10)
	default:
		return fmt.Sprint(v)
	}
	sign := ""
	if strings.HasPrefix(digits, "-") {
		sign, digits = "-", digits[1:]
	}
	for i := len(digits) - 3; i > 0; i -= 3 {
		digits = digits[:i] + "," + digits[i:]
	}
	return sign + digits
}

// abbrUnits are the magnitude suffixes abbr walks up.
var abbrUnits = [...]string{"", "K", "M", "B", "T"}

// abbr shortens a large count to one decimal and a magnitude suffix, so 6.3B
// replaces 6300000000. Counts under a thousand and small costs keep their full
// value. It takes any so it serves the int and int64 counters in templates.
func abbr(v any) string {
	var f float64
	switch n := v.(type) {
	case int:
		f = float64(n)
	case int64:
		f = float64(n)
	case float64:
		f = n
	default:
		return fmt.Sprint(v)
	}
	unit := 0
	for math.Abs(f) >= 1000 && unit < len(abbrUnits)-1 {
		f /= 1000
		unit++
	}
	if unit == 0 {
		return formatValue(f)
	}
	s := strconv.FormatFloat(f, 'f', 1, 64)
	return strings.TrimSuffix(s, ".0") + abbrUnits[unit]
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

// render executes a page template with the shared layout data. The page is
// built in memory first: a template error part way through would otherwise send
// a truncated page with a 200 and nothing on screen to say it failed.
func (a *Admin) render(w http.ResponseWriter, status int, name string, data viewData) {
	var page bytes.Buffer
	if err := a.templates.ExecuteTemplate(&page, name, data); err != nil {
		log.Printf("goro: render %s: %v", name, err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = page.WriteTo(w)
}

// cookieName is the session cookie this process issues. Secure mode uses the
// __Host- name, which browsers only accept with Secure, Path=/ and no Domain;
// plain-HTTP development mode cannot satisfy that, so it keeps the bare name.
func (a *Admin) cookieName() string {
	if a.plainHTTP {
		return sessionCookie
	}
	return hostSessionCookie
}

// sessionToken extracts the session token from the request cookie. Only the
// name this process issues is read: accepting the bare name in secure mode
// would let a hostile subdomain toss a Domain-scoped goro_session cookie
// into a victim's browser and fixate their session, which is exactly what
// the __Host- prefix exists to prevent. A mode switch (secure to plain-HTTP
// development or back) therefore signs existing sessions out once.
func (a *Admin) sessionToken(r *http.Request) string {
	c, err := r.Cookie(a.cookieName())
	if err != nil {
		return ""
	}
	return c.Value
}

// requireUser rejects unauthenticated requests and enforces CSRF on mutations.
func (a *Admin) requireUser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := a.sessionToken(r)
		if token == "" {
			// A cookie under the *other* mode's name (a pre-upgrade browser,
			// or a tossed bare cookie in secure mode) is ignored as a
			// credential above, but still expired here so the browser stops
			// sending a cookie this process will never read.
			for _, name := range []string{hostSessionCookie, sessionCookie} {
				if _, err := r.Cookie(name); err == nil {
					a.clearSessionCookie(w, r)
					break
				}
			}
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
				CSRF:  a.csrfToken(a.sessionToken(r)),
				Error: "Administrators only.",
			})
			return
		}
		next.ServeHTTP(w, r)
	}))
}

// setSessionCookie issues the session cookie. It carries MaxAge because a cookie
// without one is a session cookie, which Firefox drops when it restarts; the
// server-side session lives for storage.SessionLifetime, so match that. Expires
// repeats the same deadline for clients that ignore Max-Age; RFC 6265 lets
// Max-Age win where both are understood.
func (a *Admin) setSessionCookie(w http.ResponseWriter, r *http.Request, token string) {
	http.SetCookie(w, &http.Cookie{
		Name:     a.cookieName(),
		Value:    token,
		Path:     "/",
		MaxAge:   int(storage.SessionLifetime / time.Second),
		Expires:  time.Now().Add(storage.SessionLifetime),
		HttpOnly: true,
		Secure:   !a.plainHTTP,
		SameSite: http.SameSiteLaxMode,
	})
}

// clearSessionCookie expires the session cookie. Expires is the signal clients
// that ignore Max-Age read, and they must lose the now-persistent cookie too.
func (a *Admin) clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	// Clear both names so a mode switch cannot leave a live cookie behind.
	for _, name := range []string{hostSessionCookie, sessionCookie} {
		http.SetCookie(w, &http.Cookie{
			Name:     name,
			Value:    "",
			Path:     "/",
			MaxAge:   -1,
			Expires:  time.Unix(1, 0),
			HttpOnly: true,
			Secure:   !a.plainHTTP,
			SameSite: http.SameSiteLaxMode,
		})
	}
}

// saveError turns a failed write into the message the form shows. A duplicate
// name is the user's to fix; anything else is logged and kept vague, because the
// screen cannot tell a full disk from a locked database.
func saveError(err error, taken string) string {
	if errors.Is(err, storage.ErrConflict) {
		return taken
	}
	log.Printf("goro: save: %v", err)
	return "Cannot save. See the server log for the cause."
}

// flashes maps a redirect code to the confirmation shown on the next page. Only
// these fixed strings are ever rendered, so the query string cannot inject text.
var flashes = map[string]string{
	"provider-added":    "Provider added.",
	"provider-updated":  "Provider saved.",
	"provider-toggled":  "Provider updated.",
	"provider-deleted":  "Provider deleted.",
	"model-added":       "Model exposed. Copy the alias into your harness.",
	"model-toggled":     "Model updated.",
	"model-deleted":     "Model removed.",
	"allowlist-saved":   "Provider allowlist saved.",
	"upstream-saved":    "Upstream model saved.",
	"headers-saved":     "Model headers saved.",
	"reasoning-saved":   "Reasoning levels saved.",
	"limits-saved":      "Context limits saved.",
	"temperature-saved": "Temperature saved.",
	"user-added":        "User added.",
	"user-disabled":     "User disabled. Their keys were revoked; their history is kept.",
	"user-enabled":      "User enabled.",
	"models-saved":      "Model access saved.",
	"password-reset":    "Password reset. The user must choose a new one at next sign-in.",
	"key-revoked":       "Key revoked.",
	"password-changed":  "Password updated.",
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
