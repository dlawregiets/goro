package storage

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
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

	// The new reasoning columns must be writable on the migrated table.
	if err := db.SetModelReasoning(models[0].ID, true, []string{"low"}); err != nil {
		t.Fatalf("SetModelReasoning on migrated row: %v", err)
	}
	got, err := db.ModelByID(models[0].ID)
	if err != nil {
		t.Fatalf("ModelByID: %v", err)
	}
	if !got.Reasoning || len(got.ReasoningEffort) != 1 || got.ReasoningEffort[0] != "low" {
		t.Fatalf("migrated model reasoning = %v, effort = %v", got.Reasoning, got.ReasoningEffort)
	}
}

// TestMigrateAddsReasoningAndDevID covers a v6 database, whose models and
// providers predate the reasoning columns and the models.dev link: the new
// columns must appear with their defaults rather than break existing reads.
func TestMigrateAddsReasoningAndDevID(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v6.db")

	old, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open old db: %v", err)
	}
	if _, err := old.Exec(`
		CREATE TABLE providers (
			id          INTEGER PRIMARY KEY AUTOINCREMENT,
			name        TEXT NOT NULL,
			slug        TEXT NOT NULL UNIQUE,
			base_url    TEXT NOT NULL,
			api_key_enc BLOB NOT NULL,
			kind        TEXT NOT NULL CHECK (kind IN ('openai', 'openrouter')),
			opencode_session INTEGER NOT NULL DEFAULT 0
		);
		CREATE TABLE models (
			id          INTEGER PRIMARY KEY AUTOINCREMENT,
			provider_id INTEGER NOT NULL,
			upstream_id TEXT NOT NULL,
			alias       TEXT NOT NULL UNIQUE,
			enabled     INTEGER NOT NULL DEFAULT 1,
			allowlist   TEXT,
			context_length INTEGER NOT NULL DEFAULT 0,
			max_output_tokens INTEGER NOT NULL DEFAULT 0
		);
		INSERT INTO providers (name, slug, base_url, api_key_enc, kind)
			VALUES ('DeepSeek', 'deepseek', 'https://api.deepseek.com', x'01', 'openai');
		INSERT INTO models (provider_id, upstream_id, alias)
			VALUES (1, 'deepseek-chat', 'deepseek/chat');
		PRAGMA user_version = 6;`); err != nil {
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

	p, err := db.ProviderByID(1)
	if err != nil {
		t.Fatalf("ProviderByID: %v", err)
	}
	if p.DevID != "" {
		t.Fatalf("migrated provider dev_id = %q, want empty for NULL", p.DevID)
	}
	if len(p.ExtraHeaders) != 0 {
		t.Fatalf("migrated provider headers = %v, want none", p.ExtraHeaders)
	}

	models, err := db.ListModels(false)
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	if len(models) != 1 || models[0].Reasoning || models[0].ReasoningEffort != nil {
		t.Fatalf("models = %+v, want reasoning off with no effort levels", models)
	}
	if models[0].ExtraHeaders != nil {
		t.Fatalf("migrated model headers = %v, want none", models[0].ExtraHeaders)
	}
}

// TestMigrateKeepsLegacyZeroPricesUnknown covers the upgrade of a database
// written before price snapshots carried `known`. Back then an all-zero row
// meant "the upstream published no price", so the migration must keep that
// meaning rather than turn the row into a free model: a confident $0.00 that
// SavePrices could never correct, because unknown pricing writes no row.
func TestMigrateKeepsLegacyZeroPricesUnknown(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old-prices.db")

	old, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open old db: %v", err)
	}
	if _, err := old.Exec(`
		CREATE TABLE price_snapshots (
			id         INTEGER PRIMARY KEY AUTOINCREMENT,
			model_id   INTEGER NOT NULL,
			ts         TEXT NOT NULL,
			prompt     REAL NOT NULL,
			completion REAL NOT NULL,
			cache_read REAL NOT NULL
		);
		-- 1: written when the upstream published nothing (all zeros).
		INSERT INTO price_snapshots (model_id, ts, prompt, completion, cache_read)
			VALUES (1, '2020-01-01T00:00:00.000000000Z', 0, 0, 0);
		-- 2: written when the upstream did publish prices.
		INSERT INTO price_snapshots (model_id, ts, prompt, completion, cache_read)
			VALUES (2, '2020-01-01T00:00:00.000000000Z', 1e-6, 2e-6, 0);
		PRAGMA user_version = 5;`); err != nil {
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

	now := time.Now().UTC()
	unpriced, err := db.PricesAt(1, now)
	if err != nil {
		t.Fatalf("PricesAt unpriced: %v", err)
	}
	if unpriced.Known {
		t.Fatalf("legacy all-zero snapshot became known pricing %+v: cost would be a confident $0", unpriced)
	}
	priced, err := db.PricesAt(2, now)
	if err != nil {
		t.Fatalf("PricesAt priced: %v", err)
	}
	if !priced.Known || priced.Prompt != 1e-6 || priced.CacheReadKnown {
		t.Fatalf("published legacy snapshot = %+v, want known prompt price and unknown cache price", priced)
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
