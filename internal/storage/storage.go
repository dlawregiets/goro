// Package storage is the SQLite persistence layer shared by the proxy and
// admin packages.
package storage

import (
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"
)

// timeLayout is fixed-width so timestamp strings sort chronologically in SQL.
// RFC3339Nano drops trailing fractional zeros and therefore does not.
const timeLayout = "2006-01-02T15:04:05.000000000Z"

// formatTime encodes t for storage.
func formatTime(t time.Time) string { return t.UTC().Format(timeLayout) }

// parseTime decodes a stored timestamp.
func parseTime(s string) (time.Time, error) { return time.Parse(timeLayout, s) }

// ErrNotFound is returned when a lookup matches no row.
var ErrNotFound = errors.New("not found")

// ErrConflict is returned when a write breaks a uniqueness rule, so callers can
// tell "that name is taken" from a real failure.
var ErrConflict = errors.New("already exists")

// asConflict labels a driver-level uniqueness error as ErrConflict.
func asConflict(err error) error {
	if err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed") {
		return fmt.Errorf("%w: %w", ErrConflict, err)
	}
	return err
}

//go:embed schema.sql
var schema string

// DB owns the SQLite connection pool.
type DB struct {
	sql *sql.DB

	// loginPrunes counts RecordLoginFailure calls so the login_attempts
	// prune/cap housekeeping runs every 256th write rather than on every
	// unauthenticated failure (see RecordLoginFailure).
	loginPrunes atomic.Uint64
}

// dsnPragmas ride on the DSN so every pooled connection gets them, not just the
// first one.
const dsnPragmas = "_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"

// Open opens (creating if needed) the SQLite database at path and applies the
// schema. It is safe to call repeatedly on the same file. Only the admin app
// calls it: this is the one call that provisions storage.
func Open(path string) (*DB, error) {
	// Create the file owner-only before SQLite opens it, so the database
	// (which holds password hashes and sealed keys) is never briefly
	// world-readable under the process umask.
	if err := ensurePrivateFile(path); err != nil {
		return nil, err
	}
	conn, err := sql.Open("sqlite", "file:"+path+"?"+dsnPragmas)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	if _, err := conn.Exec(schema); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	if err := migrate(conn); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	if err := restrictFiles(path); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return &DB{sql: conn}, nil
}

// OpenExisting opens a database an admin app has already created. It creates no
// file, applies no schema and runs no migration, so an api process can share the
// file with the admin app without racing its provisioning.
func OpenExisting(path string) (*DB, error) {
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("database %s does not exist: start the admin app once to create it", path)
		}
		return nil, fmt.Errorf("stat %s: %w", path, err)
	}
	// mode=rw makes SQLite refuse a path it cannot open for writing instead of
	// creating it, so a typo in GORO_DB cannot leave an empty database behind.
	conn, err := sql.Open("sqlite", "file:"+path+"?mode=rw&"+dsnPragmas)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	if err := checkSchema(conn, path); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := restrictFiles(path); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return &DB{sql: conn}, nil
}

// ensurePrivateFile creates the database file mode 0600 if it does not exist
// yet. An existing file keeps its permissions; restrictFiles tightens it
// after the schema is applied.
func ensurePrivateFile(path string) error {
	if path == ":memory:" {
		return nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	return f.Close()
}

// restrictFiles keeps the database (and its WAL/SHM siblings) private regardless
// of umask. It holds password hashes, sealed provider keys and session digests.
// shortcut: a WAL file first created after this point keeps umask permissions
// until the next open; set a umask in the launcher if that window matters.
func restrictFiles(path string) error {
	for _, f := range []string{path, path + "-wal", path + "-shm"} {
		if err := os.Chmod(f, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("chmod %s: %w", f, err)
		}
	}
	return nil
}

// migrations are the columns added after schema.sql was first written, in the
// order they appeared. after runs once, only when the column was just created,
// for data that has to be rewritten along with it.
var migrations = []struct {
	table, column, alter, after string
}{
	{"users", "must_change_password",
		`ALTER TABLE users ADD COLUMN must_change_password INTEGER NOT NULL DEFAULT 0`, ""},
	{"providers", "enabled",
		`ALTER TABLE providers ADD COLUMN enabled INTEGER NOT NULL DEFAULT 1`, ""},
	{"providers", "opencode_session",
		`ALTER TABLE providers ADD COLUMN opencode_session INTEGER NOT NULL DEFAULT 0`, ""},
	{"providers", "dev_id",
		`ALTER TABLE providers ADD COLUMN dev_id TEXT`, ""},
	{"providers", "extra_headers",
		`ALTER TABLE providers ADD COLUMN extra_headers TEXT`, ""},
	{"models", "extra_headers",
		`ALTER TABLE models ADD COLUMN extra_headers TEXT`, ""},
	{"models", "context_length",
		`ALTER TABLE models ADD COLUMN context_length INTEGER NOT NULL DEFAULT 0`, ""},
	{"models", "max_output_tokens",
		`ALTER TABLE models ADD COLUMN max_output_tokens INTEGER NOT NULL DEFAULT 0`, ""},
	{"users", "allowed_models",
		`ALTER TABLE users ADD COLUMN allowed_models TEXT`, ""},
	{"price_snapshots", "known",
		`ALTER TABLE price_snapshots ADD COLUMN known INTEGER NOT NULL DEFAULT 1`,
		// Rows written before this column existed cannot say whether the
		// upstream published a price, and an all-zero one meant "unknown" back
		// then: keep that meaning instead of turning it into a free model. The
		// next catalog refresh writes a known row once prices are published.
		`UPDATE price_snapshots SET known = 0 WHERE prompt = 0 AND completion = 0 AND cache_read = 0`},
	{"price_snapshots", "cache_read_known",
		`ALTER TABLE price_snapshots ADD COLUMN cache_read_known INTEGER NOT NULL DEFAULT 0`, ""},
	// Schema v7: models record whether they reason and their effort levels.
	{"models", "reasoning",
		`ALTER TABLE models ADD COLUMN reasoning INTEGER NOT NULL DEFAULT 0`, ""},
	{"models", "reasoning_effort",
		`ALTER TABLE models ADD COLUMN reasoning_effort TEXT`, ""},
	{"users", "disabled",
		`ALTER TABLE users ADD COLUMN disabled INTEGER NOT NULL DEFAULT 0`, ""},
	// Schema v10: API keys may expire, and failed sign-ins are counted per
	// account in the database (login_attempts, created by schema.sql).
	{"api_keys", "expires_at",
		`ALTER TABLE api_keys ADD COLUMN expires_at TEXT`, ""},
	// Schema v11: requests record cache-write tokens and price snapshots
	// carry the cache-write price.
	{"price_snapshots", "cache_write",
		`ALTER TABLE price_snapshots ADD COLUMN cache_write REAL NOT NULL DEFAULT 0`, ""},
	{"price_snapshots", "cache_write_known",
		`ALTER TABLE price_snapshots ADD COLUMN cache_write_known INTEGER NOT NULL DEFAULT 0`, ""},
	{"requests", "tokens_cache_write",
		`ALTER TABLE requests ADD COLUMN tokens_cache_write INTEGER NOT NULL DEFAULT 0`, ""},
	// Schema v12: the OpenCode-only session flag becomes an operator-chosen
	// header name any provider can need. Providers that had the flag keep the
	// header they were sending.
	{"providers", "session_header",
		`ALTER TABLE providers ADD COLUMN session_header TEXT NOT NULL DEFAULT ''`,
		`UPDATE providers SET session_header = 'x-opencode-session' WHERE opencode_session = 1`},
	// Schema v13: a model may set a default sampling temperature Goro sends
	// when the client request has none.
	{"models", "temperature",
		`ALTER TABLE models ADD COLUMN temperature REAL`, ""},
	// Schema v14: requests snapshot the provider so a provider's usage history
	// survives its model row being deleted or pointed at another upstream model.
	{"requests", "provider_id",
		`ALTER TABLE requests ADD COLUMN provider_id INTEGER NOT NULL DEFAULT 0`,
		// Rows recorded before the column existed take the provider from their
		// model row while it still exists. A request whose model was already
		// deleted falls back to the provider whose slug prefixes the alias, the
		// shape the expose form gives a new alias; otherwise it stays 0.
		`UPDATE requests SET provider_id = COALESCE(
			(SELECT m.provider_id FROM models m WHERE m.id = requests.model_id),
			(SELECT p.id FROM providers p
			 WHERE substr(requests.alias, 1, length(p.slug) + 1) = p.slug || '/'),
			0)`},
}

// currentSchemaVersion is the newest PRAGMA user_version this build writes, and
// the number OpenExisting compares against to refuse a database the admin app
// has not upgraded yet. Every change to schema.sql — a table, an index, a data
// rewrite, not only a column in migrations above — must bump this and add the
// step that carries an existing database along, or an api process will accept a
// file that is missing what this build expects.
const currentSchemaVersion = 14

// setSchemaVersion writes it. PRAGMA takes no bind parameter, so the number has
// to be part of the SQL text; it is built once from the constant above.
var setSchemaVersion = fmt.Sprintf(`PRAGMA user_version = %d`, currentSchemaVersion)

// migrate brings databases created by an older schema up to date. schema.sql
// only creates missing tables, so columns added later need an explicit step.
func migrate(conn *sql.DB) error {
	for _, m := range migrations {
		has, err := columnExists(conn, m.table, m.column)
		if err != nil {
			return err
		}
		if has {
			continue
		}
		if _, err := conn.Exec(m.alter); err != nil {
			return err
		}
		if m.after != "" {
			if _, err := conn.Exec(m.after); err != nil {
				return err
			}
		}
	}

	// Schema v6: sessions began storing only the token's SHA-256 digest. Rows
	// from before the upgrade hold raw tokens that hash lookup can never
	// resolve, so they are invalidated once here (users sign in again).
	var version int
	if err := conn.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return err
	}
	if version < 6 {
		if _, err := conn.Exec(`DELETE FROM sessions`); err != nil {
			return err
		}
	}
	// Schema v9: a revoked key must not keep its digest. SQLite cannot relax a
	// NOT NULL in place, so the table is rebuilt once and rows revoked before
	// this version lose their hash in the copy.
	if version < 9 {
		var notNull int
		if err := conn.QueryRow(
			`SELECT "notnull" FROM pragma_table_info('api_keys') WHERE name = 'key_hash'`).
			Scan(&notNull); err != nil {
			return fmt.Errorf("read api_keys.key_hash constraint: %w", err)
		}
		if notNull != 0 {
			if err := rebuildAPIKeys(conn); err != nil {
				return err
			}
		}
	}
	if version < currentSchemaVersion {
		if _, err := conn.Exec(setSchemaVersion); err != nil {
			return err
		}
	}
	return nil
}

// rebuildAPIKeys recreates api_keys with a nullable key_hash, keeping ids (the
// usage history points at them) and dropping the digest of every revoked row.
// The copy runs in one transaction: SQLite DDL is transactional, so a failure
// leaves the old table untouched.
func rebuildAPIKeys(conn *sql.DB) error {
	tx, err := conn.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`
		CREATE TABLE api_keys_v9 (
			id         INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id    INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
			name       TEXT NOT NULL,
			key_hash   TEXT UNIQUE,
			created_at TEXT NOT NULL,
			expires_at TEXT,
			revoked_at TEXT
		);
		INSERT INTO api_keys_v9 (id, user_id, name, key_hash, created_at, expires_at, revoked_at)
			SELECT id, user_id, name,
			       CASE WHEN revoked_at IS NULL THEN key_hash END,
			       created_at, expires_at, revoked_at
			FROM api_keys;
		DROP TABLE api_keys;
		ALTER TABLE api_keys_v9 RENAME TO api_keys;`); err != nil {
		return fmt.Errorf("rebuild api_keys: %w", err)
	}
	return tx.Commit()
}

// checkSchema reports whether the database already holds everything migrate
// would add. It only reads, so the api process can refuse a database the admin
// app has not provisioned yet without racing that app's own migration.
func checkSchema(conn *sql.DB, path string) error {
	for _, m := range migrations {
		has, err := columnExists(conn, m.table, m.column)
		if err != nil {
			return fmt.Errorf("check %s.%s: %w", m.table, m.column, err)
		}
		if !has {
			return fmt.Errorf("database %s is out of date (%s.%s is missing): start the admin app once to upgrade it",
				path, m.table, m.column)
		}
	}
	var version int
	if err := conn.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return err
	}
	if version < currentSchemaVersion {
		return fmt.Errorf("database %s is out of date (schema v%d, want v%d): start the admin app once to upgrade it",
			path, version, currentSchemaVersion)
	}
	return nil
}

// columnExists reports whether table has a column, per SQLite's introspection.
func columnExists(conn *sql.DB, table, column string) (bool, error) {
	rows, err := conn.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return false, err
	}
	defer rows.Close()

	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

// Close closes the database.
func (db *DB) Close() error {
	return db.sql.Close()
}
