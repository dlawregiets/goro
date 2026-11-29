package storage

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestOpenCreatesSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.db")

	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := db.sql.ExecContext(t.Context(),
		`INSERT INTO users (username, password_hash, role) VALUES (?, ?, ?)`,
		"admin", "hash", "admin"); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopening must be idempotent and keep the row.
	db2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer db2.Close()

	var username string
	if err := db2.sql.QueryRowContext(t.Context(),
		`SELECT username FROM users WHERE role = ?`, "admin").Scan(&username); err != nil {
		t.Fatalf("select user: %v", err)
	}
	if username != "admin" {
		t.Fatalf("username = %q, want admin", username)
	}
}

// TestMigrateAddsModelLimits covers upgrading a database created before models
// recorded their context window and completion cap: schema.sql only creates
// missing tables, so without the ALTERs every model read fails on the old file.
func TestMigrateAddsModelLimits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")

	old, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open old db: %v", err)
	}
	if _, err := old.Exec(`
		CREATE TABLE models (
			id          INTEGER PRIMARY KEY AUTOINCREMENT,
			provider_id INTEGER NOT NULL,
			upstream_id TEXT NOT NULL,
			alias       TEXT NOT NULL UNIQUE,
			enabled     INTEGER NOT NULL DEFAULT 1,
			allowlist   TEXT
		);
		INSERT INTO models (provider_id, upstream_id, alias) VALUES (1, 'deepseek/deepseek-chat', 'old/alias');
		PRAGMA user_version = 2;`); err != nil {
		t.Fatalf("seed old schema: %v", err)
	}
	if err := old.Close(); err != nil {
		t.Fatalf("close old db: %v", err)
	}

	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	models, err := db.ListModels(false)
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	if len(models) != 1 || models[0].Alias != "old/alias" ||
		models[0].ContextLength != 0 || models[0].MaxOutputTokens != 0 {
		t.Fatalf("models = %+v, want the old row with no recorded limits", models)
	}
}

// TestOpenSetsPrivateFileMode covers the local disclosure surface: the database
// holds password hashes, sealed provider keys and session digests, so its file
// permissions must not depend on the ambient umask.
func TestOpenSetsPrivateFileMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "perms.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()
	if _, err := db.sql.Exec(
		`INSERT INTO users (username, password_hash, role) VALUES (?, ?, ?)`,
		"alice", "hash", "user"); err != nil {
		t.Fatalf("seed write: %v", err)
	}

	for _, f := range []string{path, path + "-wal"} {
		info, err := os.Stat(f)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatalf("stat %s: %v", f, err)
		}
		if got := info.Mode().Perm(); got != 0o600 {
			t.Fatalf("%s mode = %v, want 0600", f, got)
		}
	}
}
