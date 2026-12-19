package storage

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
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

// TestMigrateDropsRevokedKeyHashes covers a v8 database, whose api_keys.key_hash
// was still NOT NULL: the column becomes nullable so a revoked key can lose its
// digest, and rows revoked before the upgrade lose it in the same step.
func TestMigrateDropsRevokedKeyHashes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v8.db")

	old, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open old db: %v", err)
	}
	if _, err := old.Exec(`
		CREATE TABLE users (
			id            INTEGER PRIMARY KEY AUTOINCREMENT,
			username      TEXT NOT NULL UNIQUE,
			password_hash TEXT NOT NULL,
			role          TEXT NOT NULL
		);
		CREATE TABLE api_keys (
			id         INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id    INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
			name       TEXT NOT NULL,
			key_hash   TEXT NOT NULL UNIQUE,
			created_at TEXT NOT NULL,
			revoked_at TEXT
		);
		INSERT INTO users (username, password_hash, role) VALUES ('alice', 'hash', 'user');
		INSERT INTO api_keys (user_id, name, key_hash, created_at)
			VALUES (1, 'live', 'live-digest', '2020-01-01T00:00:00.000000000Z');
		INSERT INTO api_keys (user_id, name, key_hash, created_at, revoked_at)
			VALUES (1, 'gone', 'gone-digest', '2020-01-01T00:00:00.000000000Z',
			        '2020-02-01T00:00:00.000000000Z');
		PRAGMA user_version = 8;`); err != nil {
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

	rows, err := db.sql.Query(`SELECT name, key_hash FROM api_keys`)
	if err != nil {
		t.Fatalf("select hashes: %v", err)
	}
	defer rows.Close()
	hashes := map[string]sql.NullString{}
	for rows.Next() {
		var (
			name string
			hash sql.NullString
		)
		if err := rows.Scan(&name, &hash); err != nil {
			t.Fatalf("scan hash: %v", err)
		}
		hashes[name] = hash
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read hashes: %v", err)
	}
	if got := hashes["live"]; !got.Valid || got.String != "live-digest" {
		t.Fatalf("live key hash = %+v, want its digest kept", got)
	}
	if got := hashes["gone"]; got.Valid {
		t.Fatalf("revoked key kept its digest %q, want NULL", got.String)
	}

	// The v9 rebuild runs after the expires_at migration added the column:
	// the rebuilt table must carry it (and the upgraded process's own
	// ListAPIKeys/CreatAPIKeyExpiring must keep working without a restart).
	if _, _, err := db.CreateAPIKeyExpiring(1, "later", nil); err != nil {
		t.Fatalf("CreateAPIKeyExpiring after v9 rebuild: %v", err)
	}
	keys, err := db.ListAPIKeys(1)
	if err != nil {
		t.Fatalf("ListAPIKeys after v9 rebuild: %v", err)
	}
	if len(keys) != 2 {
		t.Fatalf("ListAPIKeys after rebuild = %d keys, want 2 (live + later)", len(keys))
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

// TestMigrateAddsCacheWriteColumns covers a v10 database: requests predate
// cache-write token accounting and price snapshots predate the cache-write
// price, so the new columns must appear with their zero defaults and accept
// values afterwards.
func TestMigrateAddsCacheWriteColumns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v10.db")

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
			cache_read REAL NOT NULL,
			known            INTEGER NOT NULL DEFAULT 1,
			cache_read_known INTEGER NOT NULL DEFAULT 0
		);
		INSERT INTO price_snapshots (model_id, ts, prompt, completion, cache_read)
			VALUES (1, '2020-01-01T00:00:00.000000000Z', 1e-6, 2e-6, 0.1e-6);
		CREATE TABLE requests (
			id               INTEGER PRIMARY KEY AUTOINCREMENT,
			ts               TEXT NOT NULL,
			user_id          INTEGER NOT NULL,
			api_key_id       INTEGER NOT NULL,
			model_id         INTEGER NOT NULL,
			alias            TEXT NOT NULL,
			upstream_model   TEXT NOT NULL,
			tokens_in        INTEGER NOT NULL DEFAULT 0,
			tokens_out       INTEGER NOT NULL DEFAULT 0,
			tokens_cache_read INTEGER NOT NULL DEFAULT 0,
			cost             REAL,
			latency_ms       INTEGER NOT NULL DEFAULT 0,
			status           INTEGER NOT NULL,
			error            TEXT NOT NULL DEFAULT ''
		);
		PRAGMA user_version = 10;`); err != nil {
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
	legacy, err := db.PricesAt(1, now)
	if err != nil {
		t.Fatalf("PricesAt legacy: %v", err)
	}
	if legacy.CacheWrite != 0 || legacy.CacheWriteKnown {
		t.Fatalf("migrated legacy prices = %+v, want unknown zero cache write", legacy)
	}
	updated := Prices{Prompt: 1e-6, Completion: 2e-6, CacheRead: 0.1e-6, CacheWrite: 1.25e-6,
		Known: true, CacheReadKnown: true, CacheWriteKnown: true}
	if err := db.SavePrices(1, updated); err != nil {
		t.Fatalf("SavePrices on migrated table: %v", err)
	}
	got, err := db.PricesAt(1, now.Add(time.Second))
	if err != nil {
		t.Fatalf("PricesAt migrated: %v", err)
	}
	if got != updated {
		t.Fatalf("migrated prices = %+v, want %+v", got, updated)
	}

	if err := db.InsertRequest(Request{
		TS: now, UserID: 1, ModelID: 1, Alias: "up/m", UpstreamModel: "m",
		TokensIn: 10, TokensCacheRead: 3, TokensCacheWrite: 2, Status: 200,
	}); err != nil {
		t.Fatalf("InsertRequest on migrated table: %v", err)
	}
	rows, err := db.ListRequests(0, "", time.Time{}, 0, 10)
	if err != nil {
		t.Fatalf("ListRequests on migrated table: %v", err)
	}
	if len(rows) != 1 || rows[0].TokensCacheWrite != 2 {
		t.Fatalf("migrated request rows = %+v, want cache write 2", rows)
	}
}

// TestMigrateBackfillsSessionHeader covers a v11 database whose providers only
// had the OpenCode flag: a provider that had it keeps the header it was
// sending, and one without it gets no session header.
func TestMigrateBackfillsSessionHeader(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v11.db")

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
			enabled     INTEGER NOT NULL DEFAULT 1,
			opencode_session INTEGER NOT NULL DEFAULT 0
		);
		INSERT INTO providers (name, slug, base_url, api_key_enc, kind, opencode_session)
			VALUES ('OpenCode', 'opencode', 'https://opencode.ai/zen/v1', x'01', 'openai', 1);
		INSERT INTO providers (name, slug, base_url, api_key_enc, kind, opencode_session)
			VALUES ('Plain', 'plain', 'https://example.com/v1', x'02', 'openai', 0);
		PRAGMA user_version = 11;`); err != nil {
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

	if got, err := db.ProviderByID(1); err != nil || got.SessionHeader != "x-opencode-session" {
		t.Fatalf("opencode provider session header = %q, %v; want x-opencode-session", got.SessionHeader, err)
	}
	if got, err := db.ProviderByID(2); err != nil || got.SessionHeader != "" {
		t.Fatalf("plain provider session header = %q, %v; want none", got.SessionHeader, err)
	}
}

// TestMigrateAddsModelTemperature covers a v12 database, whose models predate
// the temperature column: the legacy model scans with no default, and setting
// one works on the migrated table.
func TestMigrateAddsModelTemperature(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v12.db")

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
		INSERT INTO models (provider_id, upstream_id, alias) VALUES (1, 'm', 'up/model');
		PRAGMA user_version = 12;`); err != nil {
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
	if len(models) != 1 || models[0].Temperature != nil {
		t.Fatalf("migrated models = %+v, want the old row with no temperature", models)
	}
	temp := 0.6
	if err := db.SetModelTemperature(models[0].ID, &temp); err != nil {
		t.Fatalf("SetModelTemperature on migrated row: %v", err)
	}
	got, err := db.ModelByID(models[0].ID)
	if err != nil {
		t.Fatalf("ModelByID: %v", err)
	}
	if got.Temperature == nil || *got.Temperature != 0.6 {
		t.Fatalf("migrated model temperature = %v, want 0.6", got.Temperature)
	}
}

// TestMigrateBackfillsRequestProvider covers a v12 database whose requests had
// no provider snapshot: a request whose model still exists takes its provider
// from the model row, one whose model was already deleted falls back to the
// provider whose slug prefixes the alias, and an unplaceable one stays 0.
func TestMigrateBackfillsRequestProvider(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v12.db")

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
			kind        TEXT NOT NULL CHECK (kind IN ('openai', 'openrouter'))
		);
		INSERT INTO providers (name, slug, base_url, api_key_enc, kind)
			VALUES ('First', 'first', 'https://a.test/v1', x'01', 'openai');
		INSERT INTO providers (name, slug, base_url, api_key_enc, kind)
			VALUES ('Second', 'second', 'https://b.test/v1', x'02', 'openai');
		CREATE TABLE models (
			id          INTEGER PRIMARY KEY AUTOINCREMENT,
			provider_id INTEGER NOT NULL,
			upstream_id TEXT NOT NULL,
			alias       TEXT NOT NULL UNIQUE,
			enabled     INTEGER NOT NULL DEFAULT 1,
			allowlist   TEXT
		);
		INSERT INTO models (provider_id, upstream_id, alias) VALUES (1, 'm', 'first/model');
		CREATE TABLE requests (
			id               INTEGER PRIMARY KEY AUTOINCREMENT,
			ts               TEXT NOT NULL,
			user_id          INTEGER NOT NULL,
			api_key_id       INTEGER NOT NULL,
			model_id         INTEGER NOT NULL,
			alias            TEXT NOT NULL,
			upstream_model   TEXT NOT NULL,
			tokens_in        INTEGER NOT NULL DEFAULT 0,
			tokens_out       INTEGER NOT NULL DEFAULT 0,
			tokens_cache_read INTEGER NOT NULL DEFAULT 0,
			cost             REAL,
			latency_ms       INTEGER NOT NULL DEFAULT 0,
			status           INTEGER NOT NULL,
			error            TEXT NOT NULL DEFAULT ''
		);
		INSERT INTO requests (ts, user_id, api_key_id, model_id, alias, upstream_model, status)
			VALUES ('2026-01-01T00:00:00.000000000Z', 1, 1, 1, 'first/model', 'm', 200);
		INSERT INTO requests (ts, user_id, api_key_id, model_id, alias, upstream_model, status)
			VALUES ('2026-01-01T00:00:00.000000000Z', 1, 1, 999, 'second/gone', 'old', 200);
		INSERT INTO requests (ts, user_id, api_key_id, model_id, alias, upstream_model, status)
			VALUES ('2026-01-01T00:00:00.000000000Z', 1, 1, 999, 'other/gone', 'old', 200);
		PRAGMA user_version = 12;`); err != nil {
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

	rows, err := db.sql.Query(`SELECT alias, provider_id FROM requests ORDER BY id`)
	if err != nil {
		t.Fatalf("query requests: %v", err)
	}
	defer rows.Close()
	want := map[string]int64{"first/model": 1, "second/gone": 2, "other/gone": 0}
	for rows.Next() {
		var alias string
		var providerID int64
		if err := rows.Scan(&alias, &providerID); err != nil {
			t.Fatalf("scan: %v", err)
		}
		if providerID != want[alias] {
			t.Fatalf("request %q provider_id = %d, want %d", alias, providerID, want[alias])
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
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

// TestOpenExistingMissingDatabase covers the api process's entry point: it must
// refuse a database the admin app has not created, and must not create it.
func TestOpenExistingMissingDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "absent.db")

	db, err := OpenExisting(path)
	if err == nil {
		db.Close()
		t.Fatal("OpenExisting accepted a missing database")
	}
	if !strings.Contains(err.Error(), "start the admin app") {
		t.Fatalf("error %q does not name the fix", err)
	}
	if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("OpenExisting created the database file")
	}
}

// TestOpenExistingRejectsOutdatedSchema covers an upgrade the admin app has not
// run yet: the api process checks the schema instead of migrating it.
func TestOpenExistingRejectsOutdatedSchema(t *testing.T) {
	for name, setup := range map[string]string{
		"no tables":      ``,
		"missing column": `CREATE TABLE users (id INTEGER PRIMARY KEY, username TEXT)`,
	} {
		path := filepath.Join(t.TempDir(), "old.db")
		conn, err := sql.Open("sqlite", "file:"+path)
		if err != nil {
			t.Fatalf("%s: open: %v", name, err)
		}
		if _, err := conn.Exec(setup); err != nil {
			t.Fatalf("%s: setup: %v", name, err)
		}
		if err := conn.Close(); err != nil {
			t.Fatalf("%s: close: %v", name, err)
		}

		db, err := OpenExisting(path)
		if err == nil {
			db.Close()
			t.Fatalf("%s: OpenExisting accepted an outdated schema", name)
		}
		if !strings.Contains(err.Error(), "out of date") {
			t.Fatalf("%s: error %q does not say the schema is out of date", name, err)
		}
	}
}

// TestOpenExistingAcceptsProvisionedDatabase covers the split deployment: the
// admin app creates the file, the api process opens it without touching the
// schema.
func TestOpenExistingAcceptsProvisionedDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shared.db")

	owner, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	// The admin app keeps the file open while the api process opens it, which is
	// how a split deployment runs.
	t.Cleanup(func() { owner.Close() })
	if _, err := owner.sql.Exec(
		`INSERT INTO users (username, password_hash, role) VALUES (?, ?, ?)`,
		"admin", "hash", "admin"); err != nil {
		t.Fatalf("seed user: %v", err)
	}

	reader, err := OpenExisting(path)
	if err != nil {
		t.Fatalf("OpenExisting: %v", err)
	}
	defer reader.Close()

	user, err := reader.UserByUsername("admin")
	if err != nil {
		t.Fatalf("UserByUsername: %v", err)
	}
	if user.Role != "admin" {
		t.Fatalf("role = %q, want admin", user.Role)
	}
}
