CREATE TABLE IF NOT EXISTS users (
	id            INTEGER PRIMARY KEY AUTOINCREMENT,
	username      TEXT NOT NULL UNIQUE,
	password_hash        TEXT NOT NULL,
	role                 TEXT NOT NULL CHECK (role IN ('admin', 'user')),
	disabled             INTEGER NOT NULL DEFAULT 0,
	must_change_password INTEGER NOT NULL DEFAULT 0,
	allowed_models       TEXT
);

CREATE TABLE IF NOT EXISTS providers (
	id          INTEGER PRIMARY KEY AUTOINCREMENT,
	name        TEXT NOT NULL,
	slug        TEXT NOT NULL UNIQUE,
	base_url    TEXT NOT NULL,
	api_key_enc       BLOB NOT NULL,
	kind              TEXT NOT NULL CHECK (kind IN ('openai', 'openrouter')),
	enabled      INTEGER NOT NULL DEFAULT 1,
	opencode_session  INTEGER NOT NULL DEFAULT 0,
	-- session_header is the header name the proxy copies the conversation
	-- session id into; empty when the provider needs none.
	session_header    TEXT NOT NULL DEFAULT '',
	-- extra_headers is a JSON object of static headers sent on every upstream
	-- request; NULL when the provider sets none.
	extra_headers     TEXT,
	-- dev_id links the provider to its models.dev snapshot entry; set at
	-- creation only, NULL for a provider the snapshot does not know.
	dev_id            TEXT
);

CREATE TABLE IF NOT EXISTS models (
	id          INTEGER PRIMARY KEY AUTOINCREMENT,
	provider_id INTEGER NOT NULL REFERENCES providers (id) ON DELETE CASCADE,
	upstream_id TEXT NOT NULL,
	alias       TEXT NOT NULL UNIQUE,
	enabled     INTEGER NOT NULL DEFAULT 1,
	allowlist   TEXT,
	context_length INTEGER NOT NULL DEFAULT 0,
	max_output_tokens INTEGER NOT NULL DEFAULT 0,
	reasoning      INTEGER NOT NULL DEFAULT 0,
	-- reasoning_effort is a JSON array of level names; NULL when the model
	-- has no effort levels.
	reasoning_effort TEXT,
	-- extra_headers is a JSON object of static headers sent on every upstream
	-- request for this model; NULL when it sets none.
	extra_headers      TEXT,
	-- temperature is the default sampling temperature Goro sends when the
	-- client sends none; NULL when unset.
	temperature        REAL
);

CREATE TABLE IF NOT EXISTS price_snapshots (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	model_id   INTEGER NOT NULL REFERENCES models (id) ON DELETE CASCADE,
	ts         TEXT NOT NULL,
	prompt     REAL NOT NULL,
	completion REAL NOT NULL,
	cache_read REAL NOT NULL,
	cache_write REAL NOT NULL DEFAULT 0,
	-- known = the upstream published these prices (an all-zero row is then a
	-- real $0, not unknown pricing); cache_read_known / cache_write_known = the
	-- cache prices specifically, so a free cache is not billed at the prompt
	-- price.
	known             INTEGER NOT NULL DEFAULT 1,
	cache_read_known  INTEGER NOT NULL DEFAULT 0,
	cache_write_known INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_price_snapshots_model ON price_snapshots (model_id, ts);

CREATE TABLE IF NOT EXISTS api_keys (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	user_id    INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
	name       TEXT NOT NULL,
	-- NULL once the key is revoked: its digest is deleted, never kept.
	key_hash   TEXT UNIQUE,
	created_at TEXT NOT NULL,
	-- NULL means the key never expires.
	expires_at TEXT,
	revoked_at TEXT
);

CREATE TABLE IF NOT EXISTS login_attempts (
	-- Consecutive failed sign-ins per submitted username, persisted so the
	-- backoff survives restarts and applies from every source IP. The
	-- username column holds the SHA-256 of the submitted name, never the
	-- name itself: login input is attacker-controlled and unbounded, and
	-- a fixed-size digest keeps a guessing spray from bloating the table.
	username TEXT PRIMARY KEY,
	fails    INTEGER NOT NULL,
	last_at  TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_login_attempts_last_at ON login_attempts (last_at);

CREATE TABLE IF NOT EXISTS requests (
	id               INTEGER PRIMARY KEY AUTOINCREMENT,
	ts               TEXT NOT NULL,
	user_id          INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
	api_key_id       INTEGER NOT NULL,
	model_id         INTEGER NOT NULL,
	-- provider_id is snapshotted so a provider's usage survives the model row
	-- being deleted or moved, the way alias and upstream_model do.
	provider_id      INTEGER NOT NULL DEFAULT 0,
	alias            TEXT NOT NULL,
	upstream_model   TEXT NOT NULL,
	tokens_in        INTEGER NOT NULL DEFAULT 0,
	tokens_out       INTEGER NOT NULL DEFAULT 0,
	tokens_cache_read INTEGER NOT NULL DEFAULT 0,
	tokens_cache_write INTEGER NOT NULL DEFAULT 0,
	cost             REAL,
	latency_ms       INTEGER NOT NULL DEFAULT 0,
	status           INTEGER NOT NULL,
	error            TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_requests_ts ON requests (ts);
CREATE INDEX IF NOT EXISTS idx_requests_user_ts ON requests (user_id, ts);

CREATE TABLE IF NOT EXISTS sessions (
	-- the SHA-256 hex digest of the cookie value, never the token itself
	token      TEXT PRIMARY KEY,
	user_id    INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
	created_at TEXT NOT NULL
);
