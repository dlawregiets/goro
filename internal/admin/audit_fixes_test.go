package admin

import (
	"bytes"
	"html/template"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

// captureLog redirects the standard logger into a buffer for one test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &buf
}

// TestSessionCookieSecureByDefault covers the deployment the README recommends:
// plain HTTP behind a TLS-terminating proxy. The cookie must still be Secure.
func TestSessionCookieSecureByDefault(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "admin-password-1")
	session := f.login(t, "admin", "admin-password-1")
	if !session.Secure {
		t.Fatal("session cookie lacks Secure; behind a TLS proxy it would travel over plain HTTP")
	}
}

// TestSessionCookiePlainHTTPMode covers the explicit opt-out: an operator who
// chose GORO_INSECURE_HTTP needs a cookie the browser sends over plain HTTP.
func TestSessionCookiePlainHTTPMode(t *testing.T) {
	f := newFixture(t)
	a := New(f.db, f.admin.cipher, true, "http://127.0.0.1:1/api.json", false, true)
	rec := httptest.NewRecorder()
	a.setSessionCookie(rec, httptest.NewRequest(http.MethodPost, "/login", nil), "tok")
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Secure {
		t.Fatalf("cookies = %+v, want one non-Secure cookie in plain-HTTP mode", cookies)
	}
}

// TestLoginGuardDelaysAndResets pins the brute-force brake: repeated failures
// from one IP stall the next attempt, success clears it, old failures expire.
func TestLoginGuardDelaysAndResets(t *testing.T) {
	var g loginGuard
	const key = "1.2.3.4|alice"
	// enter/leave must pair even for the read-only checks, so every probe here
	// is settled: true clears nothing, false counts as a failure.
	if d := g.enter(key); d != 0 {
		t.Fatalf("fresh guard delay = %v, want 0", d)
	}
	g.leave(key, true)
	g.enter(key)
	g.leave(key, false)
	g.enter(key)
	g.leave(key, false)
	if d := g.enter(key); d != 2*time.Second {
		t.Fatalf("delay after 2 failures = %v, want 2s", d)
	}
	g.leave(key, false)
	for range 20 {
		g.enter(key)
		g.leave(key, false)
	}
	if d := g.enter(key); d != 8*time.Second {
		t.Fatalf("delay after 22 failures = %v, want the 8s cap", d)
	}
	g.leave(key, false)
	g.enter(key)
	g.leave(key, true)
	if d := g.enter(key); d != 0 {
		t.Fatalf("delay after success = %v, want 0", d)
	}
	g.leave(key, true)
	g.enter(key)
	g.leave(key, false)
	g.mu.Lock()
	f := g.fails[key]
	f.last = time.Now().Add(-loginFailWindow - time.Minute)
	g.fails[key] = f
	g.mu.Unlock()
	if d := g.enter(key); d != 0 {
		t.Fatalf("delay after the window passed = %v, want 0", d)
	}
}

// TestLoginSlowsAfterFailure drives the guard through the real handler:
// failures slow down subsequent *failures*, while a correct password is
// never delayed by an attacker's failures (the delay is paid after a failed
// comparison, not before it).
func TestLoginSlowsAfterFailure(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "admin-password-1")

	// Baseline first: bcrypt alone can exceed a second on a slow -race CI
	// runner, so "no lockout delay" must be measured against an unthrottled
	// correct login on the same machine, not an absolute bound.
	loginTime := func() time.Duration {
		start := time.Now()
		f.login(t, "admin", "admin-password-1")
		return time.Since(start)
	}
	baseline := loginTime()

	wrong := func() {
		resp, err := f.client().PostForm(f.srv.URL+"/login", url.Values{"username": {"admin"}, "password": {"wrong"}})
		if err != nil {
			t.Fatalf("login: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("wrong password status = %d, want 401", resp.StatusCode)
		}
	}
	wrong()

	start := time.Now()
	wrong()
	if elapsed := time.Since(start); elapsed < time.Second {
		t.Fatalf("second failure took %v, want at least 1s of throttle", elapsed)
	}

	// A throttle delay on the correct attempt would be >= 2s (two failures
	// recorded); baseline+1s separates that from machine noise.
	if elapsed := loginTime(); elapsed > baseline+time.Second {
		t.Fatalf("correct password took %v vs baseline %v despite the failures, want no lockout delay", elapsed, baseline)
	}
}

// TestRenderLogsTemplateErrors pins the log line a broken page leaves behind:
// headers are already sent, so the log is the only trace an operator gets.
func TestRenderLogsTemplateErrors(t *testing.T) {
	f := newFixture(t)
	buf := captureLog(t)
	rec := httptest.NewRecorder()
	f.admin.render(rec, http.StatusOK, "keys.html", viewData{Data: "not keysData"})
	if !strings.Contains(buf.String(), "render") {
		t.Fatalf("template failure logged %q, want a render error line", buf.String())
	}
}

// TestBootstrapGeneratedPasswordLog covers the first-start log: a generated
// password must not be announced as coming from GORO_ADMIN_PASSWORD.
func TestBootstrapGeneratedPasswordLog(t *testing.T) {
	f := newFixture(t)
	buf := captureLog(t)
	if err := f.admin.BootstrapAdmin(""); err != nil {
		t.Fatalf("BootstrapAdmin: %v", err)
	}
	if strings.Contains(buf.String(), "GORO_ADMIN_PASSWORD") {
		t.Fatalf("generated password claimed to come from GORO_ADMIN_PASSWORD: %q", buf.String())
	}
	if !strings.Contains(buf.String(), "first-start admin password:") {
		t.Fatalf("generated password not logged: %q", buf.String())
	}
}

// TestRenderFailureIsLoud covers a template that errors part way through: the
// page must not go out truncated with a 200, which hides the fault from both the
// reader and the response status.
func TestRenderFailureIsLoud(t *testing.T) {
	f := newFixture(t)
	f.admin.templates = template.Must(template.New("broken").Parse(`{{.Data.Missing.Field}}`))
	logged := captureLog(t)

	rec := httptest.NewRecorder()
	f.admin.render(rec, http.StatusOK, "broken", viewData{})

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "{{") || rec.Body.Len() == 0 {
		t.Fatalf("body = %q, want the short error, not a partial page", rec.Body.String())
	}
	if !strings.Contains(logged.String(), "render broken") {
		t.Fatalf("log = %q, want the template error", logged.String())
	}
}
