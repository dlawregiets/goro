package storage

import (
	"errors"
	"path/filepath"
	"testing"
)

func newTestDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestUserCRUD(t *testing.T) {
	db := newTestDB(t)

	admin, err := db.CreateUser("admin", "hash-admin", "admin")
	if err != nil {
		t.Fatalf("CreateUser admin: %v", err)
	}
	if admin.ID == 0 || admin.Role != "admin" {
		t.Fatalf("CreateUser returned %+v", admin)
	}
	user, err := db.CreateUser("alice", "hash-alice", "user")
	if err != nil {
		t.Fatalf("CreateUser alice: %v", err)
	}

	got, err := db.UserByUsername("alice")
	if err != nil {
		t.Fatalf("UserByUsername: %v", err)
	}
	if got != user {
		t.Fatalf("UserByUsername = %+v, want %+v", got, user)
	}

	if _, err := db.UserByUsername("nobody"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("UserByUsername unknown: err = %v, want ErrNotFound", err)
	}

	if _, err := db.CreateUser("alice", "x", "user"); err == nil {
		t.Fatal("CreateUser accepted a duplicate username")
	}

	users, err := db.ListUsers()
	if err != nil {
		t.Fatalf("ListUsers: %v", err)
	}
	if len(users) != 2 {
		t.Fatalf("ListUsers len = %d, want 2", len(users))
	}

	if err := db.DeleteUser(user.ID); err != nil {
		t.Fatalf("DeleteUser: %v", err)
	}
	if _, err := db.UserByUsername("alice"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after delete: err = %v, want ErrNotFound", err)
	}
}

// TestDuplicateUserIsAConflict covers the distinction the UI needs: a taken
// username is the caller's problem, any other write error is not.
func TestDuplicateUserIsAConflict(t *testing.T) {
	db := newTestDB(t)
	if _, err := db.CreateUser("alice", "hash", "user"); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	_, err := db.CreateUser("alice", "hash", "user")
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate username err = %v, want ErrConflict", err)
	}
}
