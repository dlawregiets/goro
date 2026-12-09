package storage

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// TestSessionExpiry covers the only thing that ends a session besides logging
// out: age.
func TestSessionExpiry(t *testing.T) {
	db := newTestDB(t)
	user, err := db.CreateUser("alice", "hash", "user")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	token, err := db.CreateSession(user.ID)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if _, err := db.SessionUser(token); err != nil {
		t.Fatalf("fresh session rejected: %v", err)
	}

	stale := formatTime(time.Now().UTC().Add(-SessionLifetime - time.Hour))
	if _, err := db.sql.Exec(`UPDATE sessions SET created_at = ? WHERE token = ?`, stale, hashKey(token)); err != nil {
		t.Fatalf("age the session: %v", err)
	}
	if _, err := db.SessionUser(token); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired session err = %v, want ErrNotFound", err)
	}
}

// TestDisabledFlagEndsSessionWithoutSweep covers the session join's disabled
// predicate alone: SetUserDisabled also deletes the session rows, so a flagged
// account that keeps its row is the state a concurrent disable leaves behind.
func TestDisabledFlagEndsSessionWithoutSweep(t *testing.T) {
	db := newTestDB(t)
	user, err := db.CreateUser("alice", "hash", "user")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	token, err := db.CreateSession(user.ID)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if _, err := db.SessionUser(token); err != nil {
		t.Fatalf("fresh session rejected: %v", err)
	}
	if _, err := db.sql.Exec(`UPDATE users SET disabled = 1 WHERE id = ?`, user.ID); err != nil {
		t.Fatalf("flag the account disabled: %v", err)
	}
	if _, err := db.SessionUser(token); !errors.Is(err, ErrNotFound) {
		t.Fatalf("session of a disabled account: err = %v, want ErrNotFound", err)
	}
}

// TestCreateSessionPurgesExpired covers the only cleanup expired sessions get:
// a new login sweeps rows past the lifetime, so the table cannot grow forever.
func TestCreateSessionPurgesExpired(t *testing.T) {
	db := newTestDB(t)
	user, err := db.CreateUser("alice", "hash", "user")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	old, err := db.CreateSession(user.ID)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	stale := formatTime(time.Now().UTC().Add(-SessionLifetime - time.Hour))
	if _, err := db.sql.Exec(`UPDATE sessions SET created_at = ? WHERE token = ?`, stale, hashKey(old)); err != nil {
		t.Fatalf("age the session: %v", err)
	}
	if _, err := db.CreateSession(user.ID); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	var n int
	if err := db.sql.QueryRow(`SELECT COUNT(*) FROM sessions WHERE token = ?`, old).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 0 {
		t.Fatal("expired session row survived a new login")
	}
}

// TestSessionTokenStoredAsHash covers the boundary SECURITY.md promises: a
// database disclosure must not yield usable login sessions, so only the token's
// digest is stored.
func TestSessionTokenStoredAsHash(t *testing.T) {
	db := newTestDB(t)
	user, err := db.CreateUser("alice", "hash", "user")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	token, err := db.CreateSession(user.ID)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	var stored string
	if err := db.sql.QueryRow(`SELECT token FROM sessions LIMIT 1`).Scan(&stored); err != nil {
		t.Fatalf("read stored token: %v", err)
	}
	if stored == token {
		t.Fatal("session token stored in plaintext")
	}
	if len(stored) != 64 { // sha256 hex
		t.Fatalf("stored token %q is not a sha256 hex digest", stored)
	}

	// The lookup still works through the digest, and logout removes by digest.
	if _, err := db.SessionUser(token); err != nil {
		t.Fatalf("SessionUser: %v", err)
	}
	if err := db.DeleteSession(token); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if _, err := db.SessionUser(token); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted session resolved, err = %v", err)
	}
}

// TestMigrateInvalidatesPlaintextSessions covers upgrading a database whose
// sessions table still holds raw tokens: none of those sessions may survive,
// because hash lookup can never resolve them.
func TestMigrateInvalidatesPlaintextSessions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old-sessions.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	user, err := db.CreateUser("alice", "hash", "user")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	// A session row as the pre-hash code wrote it, with the pre-upgrade version.
	if _, err := db.sql.Exec(
		`INSERT INTO sessions (token, user_id, created_at) VALUES (?, ?, ?)`,
		"raw-token", user.ID, formatTime(time.Now().UTC())); err != nil {
		t.Fatalf("plant plaintext session: %v", err)
	}
	if _, err := db.sql.Exec(`PRAGMA user_version = 5`); err != nil {
		t.Fatalf("set old version: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	upgraded, err := Open(path)
	if err != nil {
		t.Fatalf("reopen after upgrade: %v", err)
	}
	defer upgraded.Close()
	if _, err := upgraded.SessionUser("raw-token"); !errors.Is(err, ErrNotFound) {
		t.Fatal("plaintext session survived the upgrade")
	}
	var n int
	if err := upgraded.sql.QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&n); err != nil {
		t.Fatalf("count sessions: %v", err)
	}
	if n != 0 {
		t.Fatalf("sessions = %d, want 0", n)
	}
	var version int
	if err := upgraded.sql.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatalf("read version: %v", err)
	}
	if version != currentSchemaVersion {
		t.Fatalf("user_version = %d, want %d", version, currentSchemaVersion)
	}
}

// TestDeleteUserSessions covers password changes signing other browsers out.
func TestDeleteUserSessions(t *testing.T) {
	db := newTestDB(t)
	user, err := db.CreateUser("alice", "hash", "user")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	other, err := db.CreateUser("bob", "hash", "user")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	alice, _ := db.CreateSession(user.ID)
	bob, _ := db.CreateSession(other.ID)

	if err := db.DeleteUserSessions(user.ID); err != nil {
		t.Fatalf("DeleteUserSessions: %v", err)
	}
	if _, err := db.SessionUser(alice); !errors.Is(err, ErrNotFound) {
		t.Fatalf("alice session survived, err = %v", err)
	}
	if _, err := db.SessionUser(bob); err != nil {
		t.Fatalf("bob session was deleted too: %v", err)
	}
}
