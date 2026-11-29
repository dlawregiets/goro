package storage

import (
	"errors"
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

	stale := formatTime(time.Now().UTC().Add(-sessionLifetime - time.Hour))
	if _, err := db.sql.Exec(`UPDATE sessions SET created_at = ? WHERE token = ?`, stale, token); err != nil {
		t.Fatalf("age the session: %v", err)
	}
	if _, err := db.SessionUser(token); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired session err = %v, want ErrNotFound", err)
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
	stale := formatTime(time.Now().UTC().Add(-sessionLifetime - time.Hour))
	if _, err := db.sql.Exec(`UPDATE sessions SET created_at = ? WHERE token = ?`, stale, old); err != nil {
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
