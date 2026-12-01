// Command goro is the self-hosted LLM API proxy: one OpenAI-compatible endpoint
// backed by admin-configured upstream providers.
package main

import (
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

// shutdownGracePeriod is how long SIGTERM waits for in-flight streams. Ten
// seconds cut paid generations mid-response; this outlasts any generation a
// harness runs.
const shutdownGracePeriod = 5 * time.Minute

// version is stamped by the release build; a `go install ...@vX.Y.Z` build falls
// back to the module version from its build info, and only a local build shows
// "dev".
var version = "dev"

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
	flags := flag.NewFlagSet("goro", flag.ContinueOnError)
	resetPassword := flags.Bool("reset-admin-password", false,
		"set the admin password to GORO_ADMIN_PASSWORD once, then exit (recovery)")
	showVersion := flags.Bool("version", false, "print the version and exit")
	if err := flags.Parse(args); err != nil {
		return 2
	}

	if *showVersion {
		fmt.Printf("goro %s\n", version)
		return 0
	}

	cfg, err := loadConfig(os.Getenv)
	if err != nil {
		log.Printf("goro: %v", err)
		return 1
	}

	app, err := newApp(cfg)
	if err != nil {
		log.Printf("goro: %v", err)
		return 1
	}
	defer app.db.Close()

	if *resetPassword {
		if err := app.admin.ResetAdminPassword(cfg.adminPW); err != nil {
			log.Printf("goro: %v", err)
			return 1
		}
		return 0
	}

	// Price snapshots used to refresh only when an admin opened a provider's
	// models page; keep them current on their own so historical cost matches
	// what providers actually charge.
	refresherCtx, stopRefresher := context.WithCancel(context.Background())
	defer stopRefresher()
	go func() {
		app.admin.RefreshPrices(refresherCtx)
		tick := time.NewTicker(priceRefreshInterval)
		defer tick.Stop()
		for {
			select {
			case <-refresherCtx.Done():
				return
			case <-tick.C:
				app.admin.RefreshPrices(refresherCtx)
			}
		}
	}()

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

		cert, err := app.tlsConfig()
		if err != nil {
			errCh <- err
			return
		}
		srv.TLSConfig = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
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

	db, err := storage.Open(cfg.dbPath)
	if err != nil {
		return nil, err
	}

	// Loopback mode sits behind a TLS-terminating proxy by design, so its
	// cookies stay Secure; only the explicit GORO_INSECURE_HTTP development
	// opt-in serves plain-HTTP cookies.
	ui := admin.New(db, cipher, cfg.insecureHTTP, cfg.modelsDevURL)
	if err := ui.BootstrapAdmin(cfg.adminPW); err != nil {
		db.Close()
		return nil, fmt.Errorf("bootstrap admin: %w", err)
	}

	return &app{cfg: cfg, db: db, cipher: cipher, admin: ui, proxy: proxy.New(db, cipher)}, nil
}

// handler mounts the client API and the UI on one tree.
func (a *app) handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/v1/", a.proxy.Handler())
	mux.Handle("/", a.admin.Handler())
	return boundedBody(mux)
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
