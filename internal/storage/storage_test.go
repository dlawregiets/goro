package storage

import (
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
