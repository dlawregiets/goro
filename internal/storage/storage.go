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
}

// Open opens (creating if needed) the SQLite database at path and applies the
// schema. It is safe to call repeatedly on the same file.
//
// Pragmas ride on the DSN so every pooled connection gets them, not just the
// first one.
func Open(path string) (*DB, error) {
	conn, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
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
	// The database holds password hashes, sealed provider keys and session
	// digests: keep it (and its WAL/SHM siblings) private regardless of umask.
	// shortcut: a WAL file first created after this point keeps umask
	// permissions until the next open; set a umask in the launcher if that
	// window matters.
	for _, f := range []string{path, path + "-wal", path + "-shm"} {
		if err := os.Chmod(f, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
			_ = conn.Close()
			return nil, fmt.Errorf("chmod %s: %w", f, err)
		}
	}
	return &DB{sql: conn}, nil
}

// migrate brings databases created by an older schema up to date. schema.sql
// only creates missing tables, so columns added later need an explicit step.
func migrate(conn *sql.DB) error {
	hasColumn, err := columnExists(conn, "users", "must_change_password")
	if err != nil {
		return err
	}
	if !hasColumn {
		if _, err := conn.Exec(
			`ALTER TABLE users ADD COLUMN must_change_password INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	hasEnabled, err := columnExists(conn, "providers", "enabled")
	if err != nil {
		return err
	}
	if !hasEnabled {
		if _, err := conn.Exec(
			`ALTER TABLE providers ADD COLUMN enabled INTEGER NOT NULL DEFAULT 1`); err != nil {
			return err
		}
	}

	hasOpenCode, err := columnExists(conn, "providers", "opencode_session")
	if err != nil {
		return err
	}
	if !hasOpenCode {
		if _, err := conn.Exec(
			`ALTER TABLE providers ADD COLUMN opencode_session INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}

	hasDevID, err := columnExists(conn, "providers", "dev_id")
	if err != nil {
		return err
	}
	if !hasDevID {
		if _, err := conn.Exec(
			`ALTER TABLE providers ADD COLUMN dev_id TEXT`); err != nil {
			return err
		}
	}

	hasHeaders, err := columnExists(conn, "providers", "extra_headers")
	if err != nil {
		return err
	}
	if !hasHeaders {
		if _, err := conn.Exec(
			`ALTER TABLE providers ADD COLUMN extra_headers TEXT`); err != nil {
			return err
		}
	}

	hasModelHeaders, err := columnExists(conn, "models", "extra_headers")
	if err != nil {
		return err
	}
	if !hasModelHeaders {
		if _, err := conn.Exec(
			`ALTER TABLE models ADD COLUMN extra_headers TEXT`); err != nil {
			return err
		}
	}

	hasContext, err := columnExists(conn, "models", "context_length")
	if err != nil {
		return err
	}
	if !hasContext {
		if _, err := conn.Exec(
			`ALTER TABLE models ADD COLUMN context_length INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}

	hasMaxOutput, err := columnExists(conn, "models", "max_output_tokens")
	if err != nil {
		return err
	}
	if !hasMaxOutput {
		if _, err := conn.Exec(
			`ALTER TABLE models ADD COLUMN max_output_tokens INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}

	hasAllowed, err := columnExists(conn, "users", "allowed_models")
	if err != nil {
		return err
	}
	if !hasAllowed {
		if _, err := conn.Exec(
			`ALTER TABLE users ADD COLUMN allowed_models TEXT`); err != nil {
			return err
		}
	}

	hasPriceKnown, err := columnExists(conn, "price_snapshots", "known")
	if err != nil {
		return err
	}
	if !hasPriceKnown {
		if _, err := conn.Exec(
			`ALTER TABLE price_snapshots ADD COLUMN known INTEGER NOT NULL DEFAULT 1`); err != nil {
			return err
		}
		// Rows written before this column existed cannot say whether the
		// upstream published a price, and an all-zero one meant "unknown" back
		// then: keep that meaning instead of turning it into a free model. The
		// next catalog refresh writes a known row once prices are published.
		if _, err := conn.Exec(
			`UPDATE price_snapshots SET known = 0 WHERE prompt = 0 AND completion = 0 AND cache_read = 0`); err != nil {
			return err
		}
	}
	hasCacheKnown, err := columnExists(conn, "price_snapshots", "cache_read_known")
	if err != nil {
		return err
	}
	if !hasCacheKnown {
		if _, err := conn.Exec(
			`ALTER TABLE price_snapshots ADD COLUMN cache_read_known INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}

	// Schema v7: models record whether they reason and their effort levels.
	hasReasoning, err := columnExists(conn, "models", "reasoning")
	if err != nil {
		return err
	}
	if !hasReasoning {
		if _, err := conn.Exec(
			`ALTER TABLE models ADD COLUMN reasoning INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}

	hasReasoningEffort, err := columnExists(conn, "models", "reasoning_effort")
	if err != nil {
		return err
	}
	if !hasReasoningEffort {
		if _, err := conn.Exec(
			`ALTER TABLE models ADD COLUMN reasoning_effort TEXT`); err != nil {
			return err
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
	if version < 7 {
		if _, err := conn.Exec(`PRAGMA user_version = 7`); err != nil {
			return err
		}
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
