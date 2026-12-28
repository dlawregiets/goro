package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dlawregiets/goro/internal/admin"
	"github.com/dlawregiets/goro/internal/catalog"
	"github.com/dlawregiets/goro/internal/crypto"
	"github.com/dlawregiets/goro/internal/storage"
)

// itoa formats an id for URL building in tests.
func itoa(id int64) string { return strconv.FormatInt(id, 10) }

func TestLoadConfigRequiresMasterKey(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"unset":       {},
		"empty":       {"GORO_MASTER_KEY": ""},
		"too short":   {"GORO_MASTER_KEY": "abcd"},
		"not encoded": {"GORO_MASTER_KEY": "zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz"},
	} {
		cfg, err := loadConfig(func(k string) string { return env[k] })
		if err == nil {
			t.Fatalf("%s: loadConfig accepted an invalid master key: %+v", name, cfg)
		}
		if !strings.Contains(err.Error(), "GORO_MASTER_KEY") {
			t.Fatalf("%s: error does not name the variable: %v", name, err)
		}
	}
}

func TestMainRefusesBadMasterKey(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "goro.db")

	t.Setenv("GORO_MASTER_KEY", "garbage")
	t.Setenv("GORO_DB", dbPath)

	if code := run(); code == 0 {
		t.Fatal("run() exited 0 with an invalid master key")
	}
	if _, err := os.Stat(dbPath); err == nil {
		t.Fatal("run() created a database despite an invalid master key")
	}
}

func TestLoadConfigDefaults(t *testing.T) {
	key := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	cfg, err := loadConfig(func(k string) string {
		if k == "GORO_MASTER_KEY" {
			return key
		}
		return ""
	})
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.listen != ":8443" {
		t.Fatalf("listen = %q, want :8443", cfg.listen)
	}
	if cfg.dbPath != "goro.db" {
		t.Fatalf("dbPath = %q, want goro.db", cfg.dbPath)
	}
	if cfg.httpLoopback {
		t.Fatal("httpLoopback defaulted to true")
	}
	if cfg.tlsCert != "" || cfg.tlsKey != "" {
		t.Fatalf("TLS files defaulted to %q/%q", cfg.tlsCert, cfg.tlsKey)
	}
	if cfg.modelsDevURL != catalog.DefaultURL {
		t.Fatalf("modelsDevURL = %q, want %q", cfg.modelsDevURL, catalog.DefaultURL)
	}
}

func TestLoadConfigLoopback(t *testing.T) {
	key := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	cfg, err := loadConfig(func(k string) string {
		switch k {
		case "GORO_MASTER_KEY":
			return key
		case "GORO_HTTP_LOOPBACK":
			return "1"
		case "GORO_LISTEN":
			return ":9999"
		}
		return ""
	})
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if !cfg.httpLoopback {
		t.Fatal("httpLoopback not honoured")
	}
	if cfg.listen != "127.0.0.1:9999" {
		t.Fatalf("loopback listen = %q, want a loopback-bound address", cfg.listen)
	}
}

func TestLoadOrCreateCert(t *testing.T) {
	dir := t.TempDir()

	first, err := loadOrCreateCert(dir)
	if err != nil {
		t.Fatalf("loadOrCreateCert: %v", err)
	}
	leaf, err := x509.ParseCertificate(first.Certificate[0])
	if err != nil {
		t.Fatalf("parse certificate: %v", err)
	}
	if err := leaf.VerifyHostname("localhost"); err != nil {
		t.Fatalf("certificate is not valid for localhost: %v", err)
	}
	if err := leaf.VerifyHostname("127.0.0.1"); err != nil {
		t.Fatalf("certificate is not valid for 127.0.0.1: %v", err)
	}

	for _, name := range []string{"cert.pem", "key.pem"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("%s not persisted: %v", name, err)
		}
	}

	// A restart must reuse the same certificate.
	second, err := loadOrCreateCert(dir)
	if err != nil {
		t.Fatalf("second loadOrCreateCert: %v", err)
	}
	secondLeaf, err := x509.ParseCertificate(second.Certificate[0])
	if err != nil {
		t.Fatalf("parse second certificate: %v", err)
	}
	if !leaf.Equal(secondLeaf) {
		t.Fatal("loadOrCreateCert generated a new certificate instead of reusing the persisted one")
	}
}

func TestLoadOrCreateCertRejectsCorruptFiles(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "cert.pem"), []byte("not a certificate"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "key.pem"), []byte("not a key"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := loadOrCreateCert(dir); err == nil {
		t.Fatal("loadOrCreateCert accepted corrupt certificate files")
	}
}

// TestLoadOrCreateCertConcurrent covers the split deployment: the admin and api
// processes start together on one data directory, so every caller must end up
// with the same pair that is on disk.
func TestLoadOrCreateCertConcurrent(t *testing.T) {
	dir := t.TempDir()

	type result struct {
		cert tls.Certificate
		err  error
	}
	const callers = 4
	results := make(chan result, callers)
	for range callers {
		go func() {
			cert, err := loadOrCreateCert(dir)
			results <- result{cert, err}
		}()
	}
	certs := make([]tls.Certificate, 0, callers)
	for i := range callers {
		r := <-results
		if r.err != nil {
			t.Fatalf("caller %d: %v", i, r.err)
		}
		certs = append(certs, r.cert)
	}
	onDisk, err := loadCert(filepath.Join(dir, certFileName), filepath.Join(dir, keyFileName))
	if err != nil {
		t.Fatalf("load persisted pair: %v", err)
	}
	want, err := x509.ParseCertificate(onDisk.Certificate[0])
	if err != nil {
		t.Fatalf("parse persisted certificate: %v", err)
	}
	for i, cert := range certs {
		got, err := x509.ParseCertificate(cert.Certificate[0])
		if err != nil {
			t.Fatalf("caller %d: parse: %v", i, err)
		}
		if !got.Equal(want) {
			t.Fatalf("caller %d serves a certificate that is not the one on disk", i)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, certLockName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lock file left behind: %v", err)
	}
}

// TestEndToEnd drives the real handler tree: bootstrap, login, provider, model,
// key, then a proxied completion.
func TestEndToEnd(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"hi"}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`)
	}))
	defer upstream.Close()

	app, err := newApp(config{
		masterKey: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		dbPath:    filepath.Join(t.TempDir(), "goro.db"),
		listen:    ":0",
		certDir:   t.TempDir(),
		adminPW:   "admin-password-1",
		// Dead port: this test drives the whole app, so the pages it visits
		// must not download the real 6.6 MB snapshot.
		modelsDevURL: "http://127.0.0.1:1/api.json",
	})
	if err != nil {
		t.Fatalf("newApp: %v", err)
	}
	defer app.db.Close()
	if app.cfg.modelsDevURL == catalog.DefaultURL {
		t.Fatal("this test would fetch the real models.dev snapshot")
	}

	srv := httptest.NewTLSServer(app.handler())
	defer srv.Close()
	client := srv.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	// Log in as admin.
	resp, err := client.PostForm(srv.URL+"/login", url.Values{"username": {"admin"}, "password": {"admin-password-1"}})
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("login status = %d, want 303", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); loc != "/account" {
		t.Fatalf("first login redirected to %q, want /account", loc)
	}
	var session *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == "goro_session" || c.Name == "__Host-goro_session" {
			session = c
		}
	}
	if session == nil {
		t.Fatal("no session cookie")
	}

	do := func(req *http.Request) *http.Response {
		t.Helper()
		req.AddCookie(session)
		r, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", req.Method, req.URL.Path, err)
		}
		return r
	}
	csrfFrom := func(path string) string {
		t.Helper()
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+path, nil)
		r := do(req)
		defer r.Body.Close()
		body, _ := io.ReadAll(r.Body)
		idx := strings.Index(string(body), `name="csrf_token" value="`)
		if idx < 0 {
			t.Fatalf("no csrf token on %s: %s", path, body)
		}
		rest := string(body)[idx+len(`name="csrf_token" value="`):]
		return rest[:strings.Index(rest, `"`)]
	}
	post := func(path string, form url.Values) *http.Response {
		t.Helper()
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return do(req)
	}

	// The first sign-in must change the starter password before anything else
	// is reachable.
	token := csrfFrom("/account")
	resp = post("/account/password", url.Values{
		"csrf_token": {token}, "current": {"admin-password-1"},
		"new": {"admin-own-password"}, "confirm": {"admin-own-password"},
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("forced password change status = %d, want 303", resp.StatusCode)
	}
	// The change rotates the session cookie; do uses the latest one.
	for _, c := range resp.Cookies() {
		if c.Name == "goro_session" || c.Name == "__Host-goro_session" {
			session = c
		}
	}

	// Create the provider.
	token = csrfFrom("/admin/providers")
	resp = post("/admin/providers", url.Values{
		"csrf_token": {token}, "name": {"Upstream"}, "slug": {"up"},
		"base_url": {upstream.URL}, "kind": {"openai"}, "api_key": {"sk-up"},
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("create provider status = %d", resp.StatusCode)
	}

	providers, err := app.db.ListProviders()
	if err != nil || len(providers) != 1 {
		t.Fatalf("providers = %v, %v", providers, err)
	}

	// Expose a model.
	token = csrfFrom("/admin/providers/" + itoa(providers[0].ID) + "/models")
	resp = post("/admin/providers/"+itoa(providers[0].ID)+"/models", url.Values{
		"csrf_token": {token}, "upstream_id": {"m"}, "alias": {"up/m"},
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("create model status = %d", resp.StatusCode)
	}

	// Exposing no longer reads the provider's /models: prices now arrive from
	// the periodic models.dev refresh. Seed the snapshot so the audit below
	// still proves a known price is billed.
	model, err := app.db.ModelByAlias("up/m")
	if err != nil {
		t.Fatalf("ModelByAlias: %v", err)
	}
	if err := app.db.SavePrices(model.ID, storage.Prices{Prompt: 1e-6, Completion: 2e-6, Known: true}); err != nil {
		t.Fatalf("SavePrices: %v", err)
	}

	// Issue a client key.
	token = csrfFrom("/keys")
	resp = post("/keys", url.Values{"csrf_token": {token}, "name": {"harness"}})
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	idx := strings.Index(string(body), "goro-")
	if idx < 0 {
		t.Fatalf("no key in response: %s", body)
	}
	plaintext := string(body)[idx:]
	plaintext = plaintext[:strings.IndexAny(plaintext, `"<`)]

	// Call the proxy with the key.
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"up/m","messages":[]}`))
	req.Header.Set("Authorization", "Bearer "+plaintext)
	req.Header.Set("Content-Type", "application/json")
	proxyResp, err := client.Do(req)
	if err != nil {
		t.Fatalf("proxy call: %v", err)
	}
	defer proxyResp.Body.Close()
	if proxyResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(proxyResp.Body)
		t.Fatalf("proxy status = %d; body %s", proxyResp.StatusCode, body)
	}

	requests, err := app.db.ListRequests(0, "", time.Time{}, 0, 10)
	if err != nil {
		t.Fatalf("ListRequests: %v", err)
	}
	if len(requests) != 1 {
		t.Fatalf("audit rows = %d, want 1", len(requests))
	}
	if requests[0].TokensIn != 10 || requests[0].TokensOut != 5 {
		t.Fatalf("audit row = %+v", requests[0])
	}
	if requests[0].Cost == nil {
		t.Fatal("audit row has no cost despite known pricing")
	}
	if requests[0].Alias != "up/m" {
		t.Fatalf("alias = %q", requests[0].Alias)
	}

	// The models endpoint is visible to clients too.
	modelsReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/v1/models", nil)
	modelsReq.Header.Set("Authorization", "Bearer "+plaintext)
	modelsResp, err := client.Do(modelsReq)
	if err != nil {
		t.Fatalf("models: %v", err)
	}
	defer modelsResp.Body.Close()
	modelsBody, _ := io.ReadAll(modelsResp.Body)
	if !strings.Contains(string(modelsBody), `"up/m"`) {
		t.Fatalf("models body = %s", modelsBody)
	}
}

func TestInsecureHTTPFlag(t *testing.T) {
	key := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	// Without the flag, a non-loopback listen stays on TLS.
	cfg, err := loadConfig(func(k string) string {
		switch k {
		case "GORO_MASTER_KEY":
			return key
		case "GORO_LISTEN":
			return "0.0.0.0:9000"
		}
		return ""
	})
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.insecureHTTP {
		t.Fatal("insecureHTTP defaulted to true")
	}
	if cfg.listen != "0.0.0.0:9000" {
		t.Fatalf("listen = %q, want 0.0.0.0:9000", cfg.listen)
	}

	// With the flag, the same listen address is served over plain HTTP.
	cfg, err = loadConfig(func(k string) string {
		switch k {
		case "GORO_MASTER_KEY":
			return key
		case "GORO_LISTEN":
			return "0.0.0.0:9000"
		case "GORO_INSECURE_HTTP":
			return "1"
		}
		return ""
	})
	if err != nil {
		t.Fatalf("loadConfig with GORO_INSECURE_HTTP: %v", err)
	}
	if !cfg.insecureHTTP {
		t.Fatal("GORO_INSECURE_HTTP was not honoured")
	}
	if cfg.listen != "0.0.0.0:9000" {
		t.Fatalf("listen = %q, want the address unchanged", cfg.listen)
	}

	// The two plain-HTTP flags conflict and must not silently pick one.
	if _, err := loadConfig(func(k string) string {
		switch k {
		case "GORO_MASTER_KEY":
			return key
		case "GORO_HTTP_LOOPBACK":
			return "1"
		case "GORO_INSECURE_HTTP":
			return "1"
		}
		return ""
	}); err == nil {
		t.Fatal("loadConfig accepted both GORO_HTTP_LOOPBACK and GORO_INSECURE_HTTP")
	}
}

func TestAdminPasswordIsTrimmed(t *testing.T) {
	key := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	cfg, err := loadConfig(func(k string) string {
		switch k {
		case "GORO_MASTER_KEY":
			return key
		case "GORO_ADMIN_PASSWORD":
			return "  starter-password\n"
		}
		return ""
	})
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.adminPW != "starter-password" {
		t.Fatalf("adminPW = %q, want the value without surrounding whitespace", cfg.adminPW)
	}
}

// TestRunResetPassword covers the recovery command end to end.
func TestRunResetPassword(t *testing.T) {
	dir := t.TempDir()
	key := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	dbPath := filepath.Join(dir, "goro.db")

	t.Setenv("GORO_MASTER_KEY", key)
	t.Setenv("GORO_DB", dbPath)
	t.Setenv("GORO_ADMIN_PASSWORD", "recovered-password")

	// On an empty database the reset bootstraps the admin first, so the command
	// works as a first-start shortcut too.
	if code := runWithArgs([]string{"-reset-password", "admin"}); code != 0 {
		t.Fatalf("reset on an empty database: exit code = %d, want 0", code)
	}

	if code := runWithArgs([]string{"-reset-password", "admin"}); code != 0 {
		t.Fatalf("reset exit code = %d, want 0", code)
	}

	// An unknown name is an error, not a silent no-op.
	if code := runWithArgs([]string{"-reset-password", "nobody"}); code != 1 {
		t.Fatalf("reset of an unknown user: exit code = %d, want 1", code)
	}

	// A recovery run without a name is a usage error.
	if code := runWithArgs([]string{"-reset-password="}); code != 2 {
		t.Fatalf("reset without a name: exit code = %d, want 2", code)
	}

	db, err := storage.Open(dbPath)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	defer db.Close()
	cipher, err := crypto.NewCipher(make([]byte, 32))
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}
	ui := admin.New(db, cipher, false, "http://127.0.0.1:1/api.json", false, false)
	if err := ui.BootstrapAdmin("ignored-on-restart"); err != nil {
		t.Fatalf("BootstrapAdmin: %v", err)
	}
	if err := ui.ResetUserPassword("admin", ""); err == nil {
		t.Fatal("empty password accepted")
	}
	adminUser, err := db.UserByUsername("admin")
	if err != nil {
		t.Fatalf("UserByUsername: %v", err)
	}
	if !adminUser.MustChangePassword {
		t.Fatal("reset did not re-arm the forced change")
	}
}

// TestLoadOrCreateCertRegeneratesWhenKeyIsMissing covers a half-deleted pair: the
// certificate is useless without its key, so the pair is regenerated instead of
// failing startup.
func TestLoadOrCreateCertRegeneratesWhenKeyIsMissing(t *testing.T) {
	dir := t.TempDir()
	if _, err := loadOrCreateCert(dir); err != nil {
		t.Fatalf("first loadOrCreateCert: %v", err)
	}
	certBefore, err := os.ReadFile(filepath.Join(dir, certFileName))
	if err != nil {
		t.Fatalf("read cert: %v", err)
	}
	if err := os.Remove(filepath.Join(dir, keyFileName)); err != nil {
		t.Fatalf("remove key: %v", err)
	}

	if _, err := loadOrCreateCert(dir); err != nil {
		t.Fatalf("loadOrCreateCert with the key missing: %v", err)
	}
	certAfter, err := os.ReadFile(filepath.Join(dir, certFileName))
	if err != nil {
		t.Fatalf("read regenerated cert: %v", err)
	}
	if bytes.Equal(certBefore, certAfter) {
		t.Fatal("certificate not regenerated after its key was deleted")
	}
	if _, err := os.Stat(filepath.Join(dir, keyFileName)); err != nil {
		t.Fatalf("key not regenerated: %v", err)
	}
}

// TestRunResetPasswordInAPIMode covers recovery in api mode: on a fresh
// database it bootstraps the account it resets (as serve mode does), and against
// an outdated one it provisions rather than being refused, because the operator
// asked to recover, not to serve.
func TestRunResetPasswordInAPIMode(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "goro.db")

	t.Setenv("GORO_MASTER_KEY", "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	t.Setenv("GORO_DB", dbPath)
	t.Setenv("GORO_ADMIN_PASSWORD", "recovered-password")

	if code := runWithArgs([]string{"api", "-reset-password", "admin"}); code != 0 {
		t.Fatalf("api reset on a fresh database: exit code = %d, want 0", code)
	}

	// Leave the database one schema version behind, as after a binary upgrade
	// no admin app has started on.
	conn, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if _, err := conn.Exec(`PRAGMA user_version = 6`); err != nil {
		t.Fatalf("downgrade user_version: %v", err)
	}
	if err := conn.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	if code := runWithArgs([]string{"api", "-reset-password", "admin"}); code != 0 {
		t.Fatalf("api reset on an outdated database: exit code = %d, want 0", code)
	}
}

// TestRunWithArgsVersion covers -version, which must answer without any
// configuration or database.
func TestRunWithArgsVersion(t *testing.T) {
	for _, k := range []string{"GORO_MASTER_KEY", "GORO_DB", "GORO_ADMIN_PASSWORD"} {
		t.Setenv(k, "")
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	stdout := os.Stdout
	os.Stdout = w

	code := runWithArgs([]string{"-version"})

	os.Stdout = stdout
	_ = w.Close()
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read stdout: %v", err)
	}
	_ = r.Close()

	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if got := strings.TrimSpace(string(out)); got != "goro "+version {
		t.Fatalf("stdout = %q, want %q", got, "goro "+version)
	}
	if version == "" {
		t.Fatal("version is empty; the linker must stamp it or the default must be set")
	}
}

// TestLoopbackIssuesSecureCookies covers the recommended deployment: goro on
// loopback plain HTTP behind a TLS-terminating proxy. The cookie the browser
// carries must be Secure so it cannot leak over the proxy's plaintext port.
func TestLoopbackIssuesSecureCookies(t *testing.T) {
	dir := t.TempDir()
	cfg := config{
		masterKey:    "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		adminPW:      "loopback-password",
		dbPath:       filepath.Join(dir, "loopback.db"),
		listen:       "127.0.0.1:0",
		httpLoopback: true,
	}
	app, err := newApp(cfg)
	if err != nil {
		t.Fatalf("newApp: %v", err)
	}
	defer app.db.Close()

	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(
		url.Values{"username": {"admin"}, "password": {"loopback-password"}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	app.handler().ServeHTTP(rec, req)
	resp := rec.Result()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("login status = %d, want 303", resp.StatusCode)
	}
	seenHostCookie := false
	for _, c := range resp.Cookies() {
		if c.Name == "__Host-goro_session" {
			seenHostCookie = true
		}
		if (c.Name == "goro_session" || c.Name == "__Host-goro_session") && !c.Secure {
			t.Fatal("loopback mode behind a TLS proxy issued a non-Secure session cookie")
		}
	}
	if !seenHostCookie {
		t.Fatal("loopback mode did not issue the __Host- session cookie")
	}
}

// TestBoundedBodyCapsEveryRequest pins the global body bound: whatever a
// handler below the middleware does, it can never buffer more than the cap.
// (net/http caps urlencoded form parsing itself and never parses multipart
// unsolicited, so existing routes were already bounded incidentally — this
// makes the bound explicit and future-handler-proof.)
func TestBoundedBodyCapsEveryRequest(t *testing.T) {
	payload := strings.Repeat("x", maxBodyBytes+1024)

	var got int64
	bounded := boundedBody(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.Copy(io.Discard, r.Body)
	}))
	bounded.ServeHTTP(httptest.NewRecorder(),
		httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(payload)))
	if got != maxBodyBytes {
		t.Fatalf("handler read %d bytes through the bound, want exactly the %d cap", got, maxBodyBytes)
	}

	// Sanity: without the middleware the same handler would read it all.
	unbounded := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.Copy(io.Discard, r.Body)
	})
	unbounded.ServeHTTP(httptest.NewRecorder(),
		httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(payload)))
	if got != int64(len(payload)) {
		t.Fatalf("sanity check: unbounded handler read %d, want %d", got, len(payload))
	}
}

// TestResolveMode pins the precedence: a subcommand wins over GORO_MODE, and
// neither means the combined serve mode.
func TestResolveMode(t *testing.T) {
	for _, tc := range []struct {
		name, cli, env, want, errContains string
	}{
		{name: "default", want: modeServe},
		{name: "env", env: modeAdmin, want: modeAdmin},
		{name: "cli", cli: modeAPI, want: modeAPI},
		{name: "cli wins", cli: modeAdmin, env: modeAPI, want: modeAdmin},
		{name: "cli beats invalid env", cli: modeAPI, env: "bogus", want: modeAPI},
		{name: "invalid cli", cli: "bogus", errContains: "subcommand"},
		{name: "invalid env", env: "bogus", errContains: "GORO_MODE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveMode(tc.cli, tc.env)
			if tc.errContains != "" {
				if err == nil || !strings.Contains(err.Error(), tc.errContains) {
					t.Fatalf("resolveMode(%q, %q) = %q, %v; want an error naming %q",
						tc.cli, tc.env, got, err, tc.errContains)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveMode(%q, %q): %v", tc.cli, tc.env, err)
			}
			if got != tc.want {
				t.Fatalf("resolveMode(%q, %q) = %q, want %q", tc.cli, tc.env, got, tc.want)
			}
		})
	}
}

// TestSubcommandParsing covers the argument shapes: the mode name may come
// before the flags, an unknown one is rejected, and a stray argument is not
// silently ignored.
func TestSubcommandParsing(t *testing.T) {
	for _, k := range []string{"GORO_MASTER_KEY", "GORO_DB", "GORO_MODE"} {
		t.Setenv(k, "")
	}

	if code := runWithArgs([]string{"bogus"}); code != 2 {
		t.Fatalf("unknown subcommand exit code = %d, want 2", code)
	}
	if code := runWithArgs([]string{"serve", "extra"}); code != 2 {
		t.Fatalf("stray argument exit code = %d, want 2", code)
	}

	// -version answers without any configuration, after the mode name.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	stdout := os.Stdout
	os.Stdout = w
	code := runWithArgs([]string{"api", "-version"})
	os.Stdout = stdout
	_ = w.Close()
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read stdout: %v", err)
	}
	_ = r.Close()

	if code != 0 {
		t.Fatalf("api -version exit code = %d, want 0", code)
	}
	if got := strings.TrimSpace(string(out)); got != "goro "+version {
		t.Fatalf("stdout = %q, want %q", got, "goro "+version)
	}
}

// TestHandlerSurfacePerMode pins which surface each mode answers on: the admin
// mode must not fall through to the API, and the api mode must not serve the UI.
func TestHandlerSurfacePerMode(t *testing.T) {
	for _, tc := range []struct {
		mode     string
		login    int
		v1Models int
	}{
		{mode: modeServe, login: http.StatusOK, v1Models: http.StatusUnauthorized},
		{mode: modeAdmin, login: http.StatusOK, v1Models: http.StatusNotFound},
		{mode: modeAPI, login: http.StatusNotFound, v1Models: http.StatusUnauthorized},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			dbPath := filepath.Join(t.TempDir(), "goro.db")
			cfg := config{
				masterKey:    "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
				dbPath:       dbPath,
				adminPW:      "admin-password-1",
				modelsDevURL: "http://127.0.0.1:1/api.json",
			}

			// The api process only opens a database the admin app provisioned.
			owner, err := newApp(cfg)
			if err != nil {
				t.Fatalf("newApp (serve): %v", err)
			}
			owner.db.Close()

			cfg.mode = tc.mode
			app, err := newApp(cfg)
			if err != nil {
				t.Fatalf("newApp (%s): %v", tc.mode, err)
			}
			defer app.db.Close()

			for _, probe := range []struct {
				path string
				want int
			}{
				{path: "/login", want: tc.login},
				{path: "/v1/models", want: tc.v1Models},
			} {
				rec := httptest.NewRecorder()
				app.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, probe.path, nil))
				if got := rec.Code; got != probe.want {
					t.Fatalf("GET %s = %d, want %d", probe.path, got, probe.want)
				}
			}
		})
	}
}

// TestAPIModeDoesNotBootstrapAdmin pins the other half of the provisioning
// rule: an api process leaves the database exactly as it found it, so a fresh
// file gets no admin account from it.
func TestAPIModeDoesNotBootstrapAdmin(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "fresh.db")
	db, err := storage.Open(dbPath)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	db.Close()

	app, err := newApp(config{
		masterKey:    "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		dbPath:       dbPath,
		adminPW:      "admin-password-1",
		modelsDevURL: "http://127.0.0.1:1/api.json",
		mode:         modeAPI,
	})
	if err != nil {
		t.Fatalf("newApp (api): %v", err)
	}
	defer app.db.Close()

	if _, err := app.db.UserByUsername("admin"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("api mode bootstrapped an admin: UserByUsername err = %v, want ErrNotFound", err)
	}
}

// TestAPIModeRefusesMissingDatabase covers the provisioning rule: an api
// process that finds no database fails instead of creating one.
func TestAPIModeRefusesMissingDatabase(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "absent.db")
	t.Setenv("GORO_MASTER_KEY", "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	t.Setenv("GORO_DB", dbPath)
	t.Setenv("GORO_MODE", "api")

	if code := runWithArgs([]string{"api"}); code == 0 {
		t.Fatal("api mode started without a database")
	}
	if _, err := os.Stat(dbPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("api mode created the database file")
	}
}

// TestSecurityHeaders pins the hardening headers and their conditions:
// HSTS only with an operator-configured certificate (never on the generated
// self-signed one).
func TestSecurityHeaders(t *testing.T) {
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })

	rec := httptest.NewRecorder()
	securityHeaders(inner, config{}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	for _, h := range []string{"Content-Security-Policy", "X-Frame-Options", "X-Content-Type-Options", "Referrer-Policy"} {
		if rec.Header().Get(h) == "" {
			t.Errorf("missing header %s", h)
		}
	}
	if rec.Header().Get("Strict-Transport-Security") != "" {
		t.Error("HSTS set without an operator-configured certificate")
	}

	rec = httptest.NewRecorder()
	securityHeaders(inner, config{tlsCert: "cert.pem"}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if got := rec.Header().Get("Strict-Transport-Security"); got != "max-age=31536000" {
		t.Errorf("HSTS with configured cert = %q, want max-age=31536000 (no includeSubDomains)", got)
	}

	rec = httptest.NewRecorder()
	securityHeaders(inner, config{insecureHTTP: true}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Header().Get("Strict-Transport-Security") != "" {
		t.Error("HSTS set in plain-HTTP mode")
	}
	if rec.Header().Get("Content-Security-Policy") == "" {
		t.Error("CSP missing in plain-HTTP mode")
	}
}

// TestHandlerServesSecurityHeaders pins the wiring: the headers must come
// from app.handler() itself, not just from the middleware in isolation —
// deleting the wrapper in handler() must fail here.
func TestHandlerServesSecurityHeaders(t *testing.T) {
	cfg := config{
		masterKey:    "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		adminPW:      "admin-password-1",
		dbPath:       filepath.Join(t.TempDir(), "headers.db"),
		listen:       "127.0.0.1:0",
		insecureHTTP: true,
	}
	app, err := newApp(cfg)
	if err != nil {
		t.Fatalf("newApp: %v", err)
	}
	defer app.db.Close()

	rec := httptest.NewRecorder()
	app.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/login", nil))
	if rec.Header().Get("Content-Security-Policy") == "" {
		t.Error("app.handler() response lacks Content-Security-Policy")
	}
	if rec.Header().Get("X-Frame-Options") != "DENY" {
		t.Errorf("app.handler() X-Frame-Options = %q, want DENY", rec.Header().Get("X-Frame-Options"))
	}
}

func TestLoadConfigRequestRetention(t *testing.T) {
	key := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	for _, tc := range []struct {
		name string
		val  string
		want int
		err  bool
	}{
		{"unset", "", 0, false},
		{"zero disables", "0", 0, false},
		{"days", "30", 30, false},
		{"max", "36500", 36500, false},
		{"negative", "-1", 0, true},
		{"not a number", "soon", 0, true},
		{"too large", "36501", 0, true},
		{"absurd", "999999999999999999", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := loadConfig(func(k string) string {
				switch k {
				case "GORO_MASTER_KEY":
					return key
				case "GORO_REQUEST_RETENTION_DAYS":
					return tc.val
				}
				return ""
			})
			if tc.err {
				if err == nil || !strings.Contains(err.Error(), "GORO_REQUEST_RETENTION_DAYS") {
					t.Fatalf("err = %v, want an error naming GORO_REQUEST_RETENTION_DAYS", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("loadConfig: %v", err)
			}
			if cfg.requestRetentionDays != tc.want {
				t.Fatalf("requestRetentionDays = %d, want %d", cfg.requestRetentionDays, tc.want)
			}
		})
	}
}

func TestPruneRequests(t *testing.T) {
	db, err := storage.Open(filepath.Join(t.TempDir(), "goro.db"))
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	u, err := db.CreateUser("alice", "hash", "user")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	key, _, err := db.CreateAPIKey(u.ID, "k")
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	p, err := db.CreateProvider(storage.Provider{Name: "p", Slug: "p", BaseURL: "https://example.com", APIKeyEnc: []byte("x"), Kind: "openai"})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}
	m, err := db.CreateModel(p.ID, "up", "p/up", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	old := time.Now().AddDate(0, 0, -40)
	fresh := time.Now().AddDate(0, 0, -5)
	for _, ts := range []time.Time{old, fresh} {
		if err := db.InsertRequest(storage.Request{TS: ts, UserID: u.ID, APIKeyID: key.ID, ModelID: m.ID,
			ProviderID: p.ID, Alias: m.Alias, UpstreamModel: m.UpstreamID, Status: 200}); err != nil {
			t.Fatalf("InsertRequest: %v", err)
		}
	}

	pruneRequests(db, 30)

	got, err := db.ListRequests(0, "", time.Time{}, 0, 10)
	if err != nil {
		t.Fatalf("ListRequests: %v", err)
	}
	if len(got) != 1 || !got[0].TS.Equal(fresh) {
		t.Fatalf("remaining = %+v, want only the 5-day-old row", got)
	}
}
