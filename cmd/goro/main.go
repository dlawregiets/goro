// Command goro is the self-hosted LLM API proxy: one OpenAI-compatible endpoint
// backed by admin-configured upstream providers.
package main

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/dlawregiets/goro/internal/admin"
	"github.com/dlawregiets/goro/internal/crypto"
	"github.com/dlawregiets/goro/internal/proxy"
	"github.com/dlawregiets/goro/internal/storage"
)

func main() {
	os.Exit(run())
}

// priceRefreshInterval is how often the background refresher re-reads provider
// catalogs. Short enough that a provider price change cannot stay unnoticed for
// long, long enough to stay off the provider's radar.
const priceRefreshInterval = 12 * time.Hour

// requestRetentionInterval is how often old request rows are pruned when
// GORO_REQUEST_RETENTION_DAYS is set.
const requestRetentionInterval = 24 * time.Hour

// shutdownGracePeriod is how long SIGTERM waits for in-flight streams. Ten
// seconds cut paid generations mid-response; this outlasts any generation a
// harness runs.
const shutdownGracePeriod = 5 * time.Minute

// version is stamped by the release build; a `go install ...@vX.Y.Z` build falls
// back to the module version from its build info, and only a local build shows
// "dev".
var version = "dev"

// The surfaces one binary can serve. serve mounts both, which is what an
// unconfigured start has always done.
const (
	modeServe = "serve"
	modeAdmin = "admin"
	modeAPI   = "api"
)

// resolveMode picks the surface to mount. A subcommand wins over GORO_MODE, and
// neither means the combined serve mode.
func resolveMode(cli, env string) (string, error) {
	mode := cmp.Or(cli, env)
	switch mode {
	case "":
		return modeServe, nil
	case modeServe, modeAdmin, modeAPI:
		return mode, nil
	}
	source := "subcommand"
	if cli == "" {
		source = "GORO_MODE"
	}
	return "", fmt.Errorf("unknown %s %q: use admin, api or serve", source, mode)
}

// splitSubcommand lifts an optional leading mode name off the arguments. It has
// to come before any flag, so `goro api -version` works; a mode word after a
// flag is a stray argument and is rejected.
func splitSubcommand(args []string) (string, []string) {
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		return args[0], args[1:]
	}
	return "", args
}

func init() {
	if version != "dev" {
		return
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		version = bi.Main.Version
	}
}

// run is main without the exit call, so tests can drive it.
func run() int {
	return runWithArgs(os.Args[1:])
}

// runWithArgs wires the application and serves until interrupted. It returns the
// process exit code.
func runWithArgs(args []string) int {
	sub, args := splitSubcommand(args)
	flags := flag.NewFlagSet("goro", flag.ContinueOnError)
	resetUser := flags.String("reset-password", "",
		"reset one user's password to GORO_ADMIN_PASSWORD once, then exit (recovery; name the user)")
	showVersion := flags.Bool("version", false, "print the version and exit")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() > 0 {
		log.Printf("goro: unexpected argument %q", flags.Arg(0))
		return 2
	}
	// A recovery run also provisions storage and creates the first admin, so
	// the recovery flag has to be known before the app is wired.
	resetPassword := false
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "reset-password" {
			resetPassword = true
		}
	})
	if resetPassword && *resetUser == "" {
		log.Printf("goro: -reset-password needs the name of the user to reset")
		return 2
	}

	if *showVersion {
		fmt.Printf("goro %s\n", version)
		return 0
	}

	// An unknown mode name is a usage error, so it is rejected before any
	// configuration is read.
	mode, err := resolveMode(sub, os.Getenv("GORO_MODE"))
	if err != nil {
		log.Printf("goro: %v", err)
		return 2
	}

	cfg, err := loadConfig(os.Getenv)
	if err != nil {
		log.Printf("goro: %v", err)
		return 1
	}
	cfg.mode = mode
	cfg.resetPassword = resetPassword

	app, err := newApp(cfg)
	if err != nil {
		log.Printf("goro: %v", err)
		return 1
	}
	defer app.db.Close()

	if resetPassword {
		if err := app.admin.ResetUserPassword(*resetUser, cfg.adminPW); err != nil {
			log.Printf("goro: %v", err)
			return 1
		}
		return 0
	}

	// Price snapshots used to refresh only when an admin opened a provider's
	// models page; keep them current on their own so historical cost matches
	// what providers actually charge. Only the admin surface owns the refresh:
	// an api-only process prices requests from the snapshots already stored.
	if cfg.mode != modeAPI || cfg.resetPassword {
		refresherCtx, stopRefresher := context.WithCancel(context.Background())
		defer stopRefresher()
		go every(refresherCtx, priceRefreshInterval, func() { app.admin.RefreshPrices(refresherCtx) })
	}

	// Request retention runs in the admin app, which owns the database; an
	// api-only process leaves the file as it found it.
	if cfg.requestRetentionDays > 0 && cfg.mode != modeAPI {
		pruneCtx, stopPrune := context.WithCancel(context.Background())
		defer stopPrune()
		go every(pruneCtx, requestRetentionInterval, func() { pruneRequests(app.db, cfg.requestRetentionDays) })
	}

	srv := &http.Server{
		Addr:              cfg.listen,
		Handler:           app.handler(),
		ReadHeaderTimeout: 10 * time.Second,
		// Bodies are capped (32 MiB for completions, maxBodyBytes globally), so
		// a slow body has no business running longer than this. Idle prevents
		// parked keep-alive connections piling up.
		ReadTimeout: 60 * time.Second,
		IdleTimeout: 120 * time.Second,
		// No WriteTimeout: streamed completions can run for a long time.
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Load the certificate before serving: it is configuration, and a SIGTERM
	// during generation would otherwise exit while the certificate lock is still
	// held, blocking the next start.
	if !cfg.httpLoopback && !cfg.insecureHTTP {
		cert, err := app.tlsConfig()
		if err != nil {
			log.Printf("goro: %v", err)
			return 1
		}
		srv.TLSConfig = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	}

	errCh := make(chan error, 1)
	go func() {
		if cfg.httpLoopback {
			log.Printf("goro: serving plain HTTP on http://%s (loopback only)", cfg.listen)
			errCh <- srv.ListenAndServe()
			return
		}
		if cfg.insecureHTTP {
			log.Printf("goro: WARNING serving plain HTTP on http://%s without TLS (GORO_INSECURE_HTTP=1): API keys and prompts travel unencrypted", cfg.listen)
			errCh <- srv.ListenAndServe()
			return
		}

		log.Printf("goro: serving HTTPS on https://%s", cfg.listen)
		errCh <- srv.ListenAndServeTLS("", "")
	}()

	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("goro: %v", err)
			return 1
		}
	case <-ctx.Done():
		log.Printf("goro: shutting down")
		// Generations run for minutes; give active streams time to finish and
		// write their usage rows. The supervisor's kill timeout is the ceiling.
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownGracePeriod)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			log.Printf("goro: shutdown: %v", err)
			return 1
		}
	}
	return 0
}

// every runs fn now and then once per interval until ctx is done.
func every(ctx context.Context, interval time.Duration, fn func()) {
	fn()
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			fn()
		}
	}
}

// pruneRequests deletes request rows older than days and logs how many went.
func pruneRequests(db *storage.DB, days int) {
	cutoff := time.Now().AddDate(0, 0, -days)
	n, err := db.DeleteRequestsBefore(cutoff)
	if err != nil {
		log.Printf("goro: prune requests: %v", err)
		return
	}
	if n > 0 {
		log.Printf("goro: pruned %d requests older than %s", n, cutoff.UTC().Format(time.RFC3339))
	}
}

// app holds the wired components.
type app struct {
	cfg    config
	db     *storage.DB
	cipher *crypto.Cipher
	admin  *admin.Admin
	proxy  *proxy.Proxy
}

// newApp opens storage, decrypts nothing yet, bootstraps the admin and builds the
// handler tree.
func newApp(cfg config) (*app, error) {
	key, err := crypto.ParseMasterKey(cfg.masterKey)
	if err != nil {
		return nil, fmt.Errorf("%w (GORO_MASTER_KEY)", err)
	}
	cipher, err := crypto.NewCipher(key)
	if err != nil {
		return nil, err
	}

	db, err := openDB(cfg)
	if err != nil {
		return nil, err
	}

	// Loopback mode sits behind a TLS-terminating proxy by design, so its
	// cookies stay Secure; only the explicit GORO_INSECURE_HTTP development
	// opt-in serves plain-HTTP cookies.
	ui := admin.New(db, cipher, cfg.insecureHTTP, cfg.modelsDevURL, cfg.allowPrivateProviders,
		cfg.trustForwardedHost || cfg.httpLoopback)
	// Only the admin app bootstraps the account it is the UI for; an api
	// process must leave the database exactly as it found it. A recovery run is
	// the exception: it needs the account it was asked to reset.
	if cfg.mode != modeAPI || cfg.resetPassword {
		if err := ui.BootstrapAdmin(cfg.adminPW); err != nil {
			db.Close()
			return nil, fmt.Errorf("bootstrap admin: %w", err)
		}
	}

	return &app{cfg: cfg, db: db, cipher: cipher, admin: ui, proxy: proxy.New(db, cipher, cfg.allowPrivateProviders)}, nil
}

// openDB opens storage in the flavour the mode allows. Only the admin app
// provisions a database; the api process opens one it must already find, so two
// processes on one file cannot race each other's schema work. A recovery run is
// the exception: it asked to reset a password, not to serve, so it provisions
// like the admin app instead of failing on a database the api gate would refuse.
func openDB(cfg config) (*storage.DB, error) {
	if cfg.mode == modeAPI && !cfg.resetPassword {
		return storage.OpenExisting(cfg.dbPath)
	}
	return storage.Open(cfg.dbPath)
}

// handler mounts the surfaces the mode serves on one tree.
func (a *app) handler() http.Handler {
	mux := http.NewServeMux()
	switch a.cfg.mode {
	case modeAPI:
		mux.Handle("/v1/", a.proxy.Handler())
	case modeAdmin:
		// The admin tree registers "/", which would otherwise serve the
		// dashboard for /v1/models and answer 405 for a POST. Claiming the
		// prefix with a 404 keeps the API surface off this process.
		mux.Handle("/v1/", http.NotFoundHandler())
		mux.Handle("/", a.admin.Handler())
	default:
		mux.Handle("/v1/", a.proxy.Handler())
		mux.Handle("/", a.admin.Handler())
	}
	return securityHeaders(boundedBody(mux), a.cfg)
}

// contentSecurityPolicy covers the admin UI's own inline script/style blocks;
// frame-ancestors denies framing outright (clickjacking), and form-action
// pins submissions to Goro itself.
const contentSecurityPolicy = "default-src 'self'; script-src 'self' 'unsafe-inline'; " +
	"style-src 'self' 'unsafe-inline'; img-src 'self' data:; base-uri 'self'; " +
	"form-action 'self'; frame-ancestors 'none'"

// securityHeaders sets the browser-facing hardening headers on every
// response, UI and API alike. HSTS is sent only when the operator configured
// a real certificate (GORO_TLS_CERT/KEY): the generated self-signed cert can
// be regenerated (fresh data volume, lost cert.pem), and a browser that has
// pinned HSTS for the host loses its certificate-error bypass — with
// includeSubDomains and a long max-age that would lock the UI away for
// years. Behind a TLS-terminating proxy (loopback mode) the proxy owns HSTS.
func securityHeaders(next http.Handler, cfg config) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", contentSecurityPolicy)
		h.Set("X-Frame-Options", "DENY")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		if cfg.tlsCert != "" {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
		next.ServeHTTP(w, r)
	})
}

// maxBodyBytes bounds every request body, including unauthenticated ones like
// the login form, whose multipart parsing would otherwise spill to unbounded
// temporary files. It sits above the 32 MiB completion cap, which needs a
// byte of slack to detect overage itself.
const maxBodyBytes = 33 << 20

// boundedBody caps the request body before any handler sees it.
func boundedBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
		next.ServeHTTP(w, r)
	})
}

// tlsConfig returns the certificate to serve, using configured files when
// present and the persisted self-signed pair otherwise.
func (a *app) tlsConfig() (tls.Certificate, error) {
	if a.cfg.tlsCert != "" {
		return loadCert(a.cfg.tlsCert, a.cfg.tlsKey)
	}
	if a.cfg.certDir == "" {
		return tls.Certificate{}, errors.New("no certificate directory configured")
	}
	return loadOrCreateCert(a.cfg.certDir)
}
