package storage

import (
	"errors"
	"path/filepath"
	"slices"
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
	if got.ID != user.ID || got.Username != user.Username || got.PasswordHash != user.PasswordHash ||
		got.Role != user.Role || got.MustChangePassword != user.MustChangePassword || got.AllowedModels != nil {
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

func TestUserAllowedModels(t *testing.T) {
	db := newTestDB(t)
	u, err := db.CreateUser("dana", "hash", "user")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	got, err := db.UserByID(u.ID)
	if err != nil || got.AllowedModels != nil {
		t.Fatalf("fresh user = %+v, %v; want nil AllowedModels", got, err)
	}

	if err := db.SetUserAllowedModels(u.ID, []string{"fast", "big"}); err != nil {
		t.Fatalf("SetUserAllowedModels: %v", err)
	}
	if got, _ = db.UserByUsername("dana"); !slices.Equal(got.AllowedModels, []string{"fast", "big"}) {
		t.Fatalf("AllowedModels = %v, want [fast big]", got.AllowedModels)
	}

	// An empty grant list is a real setting, not "unrestricted".
	if err := db.SetUserAllowedModels(u.ID, []string{}); err != nil {
		t.Fatalf("SetUserAllowedModels empty: %v", err)
	}
	if got, _ = db.UserByID(u.ID); got.AllowedModels == nil || len(got.AllowedModels) != 0 {
		t.Fatalf("empty grant = %#v, want non-nil empty", got.AllowedModels)
	}

	users, err := db.ListUsers()
	if err != nil || len(users) != 1 || users[0].AllowedModels == nil {
		t.Fatalf("ListUsers = %+v, %v", users, err)
	}

	token, err := db.CreateSession(u.ID)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if got, err = db.SessionUser(token); err != nil || got.AllowedModels == nil {
		t.Fatalf("SessionUser = %+v, %v", got, err)
	}

	if err := db.SetUserAllowedModels(u.ID, nil); err != nil {
		t.Fatalf("SetUserAllowedModels nil: %v", err)
	}
	if got, _ = db.UserByID(u.ID); got.AllowedModels != nil {
		t.Fatalf("after clearing: %#v, want nil", got.AllowedModels)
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
