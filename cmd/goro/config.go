package main

import (
	"fmt"
	"net"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/dlawregiets/goro/internal/catalog"
	"github.com/dlawregiets/goro/internal/crypto"
)

// maxRequestRetentionDays bounds GORO_REQUEST_RETENTION_DAYS (100 years):
// larger values overflow time.AddDate and can turn the cutoff into a far-future
// date that deletes every audit row.
const maxRequestRetentionDays = 36500

// config is Goro's runtime configuration, read from the environment.
type config struct {
	masterKey    string
	dbPath       string
	listen       string
	tlsCert      string
	tlsKey       string
	certDir      string
	adminPW      string
	httpLoopback bool
	insecureHTTP bool
	// allowPrivateProviders permits provider base URLs on private or
	// reserved addresses (GORO_ALLOW_PRIVATE_PROVIDERS=1, for LAN gateways).
	allowPrivateProviders bool
	// trustForwardedHost honors X-Forwarded-Host in the login CSRF check
	// (GORO_TRUST_FORWARDED_HOST=1, for proxies that rewrite Host). Loopback
	// mode implies it: that mode only exists behind a TLS proxy.
	trustForwardedHost bool
	// requestRetentionDays deletes requests older than this many days
	// (GORO_REQUEST_RETENTION_DAYS); 0 keeps every row.
	requestRetentionDays int
	// mode is the resolved running mode: admin, api or serve. runWithArgs sets
	// it, because a subcommand wins over GORO_MODE.
	mode string
	// resetPassword is set by runWithArgs: a recovery run provisions storage
	// even in api mode, because it is not serving requests.
	resetPassword bool
	// modelsDevURL is the models.dev snapshot the provider picker reads. Tests
	// point it at a dead address so they never download the real one.
	modelsDevURL string
}

// loadConfig reads configuration via getenv, which is os.Getenv in production
// and a map lookup in tests.
func loadConfig(getenv func(string) string) (config, error) {
	cfg := config{
		masterKey: getenv("GORO_MASTER_KEY"),
		dbPath:    getenv("GORO_DB"),
		listen:    getenv("GORO_LISTEN"),
		tlsCert:   getenv("GORO_TLS_CERT"),
		tlsKey:    getenv("GORO_TLS_KEY"),
		// Trimmed so a password pasted from a file or a shell substitution does
		// not carry a stray newline into the hash.
		adminPW:               strings.TrimSpace(getenv("GORO_ADMIN_PASSWORD")),
		httpLoopback:          getenv("GORO_HTTP_LOOPBACK") == "1",
		insecureHTTP:          getenv("GORO_INSECURE_HTTP") == "1",
		allowPrivateProviders: getenv("GORO_ALLOW_PRIVATE_PROVIDERS") == "1",
		trustForwardedHost:    getenv("GORO_TRUST_FORWARDED_HOST") == "1",
	}

	if v := strings.TrimSpace(getenv("GORO_REQUEST_RETENTION_DAYS")); v != "" {
		days, err := strconv.Atoi(v)
		if err != nil || days < 0 || days > maxRequestRetentionDays {
			return config{}, fmt.Errorf("GORO_REQUEST_RETENTION_DAYS: %q is not a number of days between 0 and %d", v, maxRequestRetentionDays)
		}
		cfg.requestRetentionDays = days
	}

	if cfg.masterKey == "" {
		return config{}, fmt.Errorf("GORO_MASTER_KEY is required: 32 bytes as hex or base64")
	}
	// Fail before touching the database if the key cannot be used.
	if _, err := crypto.ParseMasterKey(cfg.masterKey); err != nil {
		return config{}, fmt.Errorf("GORO_MASTER_KEY: %w", err)
	}
	if cfg.dbPath == "" {
		cfg.dbPath = "goro.db"
	}
	if cfg.listen == "" {
		cfg.listen = ":8443"
	}
	if cfg.modelsDevURL == "" {
		cfg.modelsDevURL = catalog.DefaultURL
	}
	cfg.certDir = filepath.Dir(cfg.dbPath)

	if (cfg.tlsCert == "") != (cfg.tlsKey == "") {
		return config{}, fmt.Errorf("GORO_TLS_CERT and GORO_TLS_KEY must be set together")
	}

	if cfg.httpLoopback && cfg.insecureHTTP {
		return config{}, fmt.Errorf("GORO_HTTP_LOOPBACK and GORO_INSECURE_HTTP are mutually exclusive")
	}

	if cfg.httpLoopback {
		// Plain HTTP is only ever bound to loopback, never exposed.
		host, port, err := net.SplitHostPort(cfg.listen)
		if err != nil {
			return config{}, fmt.Errorf("GORO_LISTEN: %w", err)
		}
		if host != "" && host != "127.0.0.1" && host != "localhost" {
			return config{}, fmt.Errorf("GORO_HTTP_LOOPBACK needs a loopback GORO_LISTEN, got %q", cfg.listen)
		}
		cfg.listen = net.JoinHostPort("127.0.0.1", port)
	}

	return cfg, nil
}
