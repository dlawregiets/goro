package storage

import (
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"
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

}

// TestDisableUserKeepsHistory covers the replacement for deletion: the account,
// its keys and its requests stay on disk, but neither sign-in path works.
func TestDisableUserKeepsHistory(t *testing.T) {
	db := newTestDB(t)
	u, err := db.CreateUser("alice", "hash", "user")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	_, plaintext, err := db.CreateAPIKey(u.ID, "laptop")
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	session, err := db.CreateSession(u.ID)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := db.InsertRequest(Request{TS: time.Now().UTC(), UserID: u.ID, APIKeyID: 1, Status: 200}); err != nil {
		t.Fatalf("InsertRequest: %v", err)
	}

	if err := db.SetUserDisabled(u.ID, true); err != nil {
		t.Fatalf("SetUserDisabled: %v", err)
	}
	got, err := db.UserByID(u.ID)
	if err != nil || !got.Disabled {
		t.Fatalf("disabled user = %+v, %v", got, err)
	}
	// Disabling deletes the key's digest as well as revoking it, so the hash
	// cannot come back to life when the account is enabled again.
	var storedHash sql.NullString
	if err := db.sql.QueryRow(`SELECT key_hash FROM api_keys WHERE user_id = ?`, u.ID).Scan(&storedHash); err != nil {
		t.Fatalf("select key_hash after disable: %v", err)
	}
	if storedHash.Valid {
		t.Fatalf("disabled user's key kept its digest %q", storedHash.String)
	}
	if _, err := db.LookupAPIKey(plaintext); !errors.Is(err, ErrNotFound) {
		t.Fatalf("key after disable: err = %v, want ErrNotFound", err)
	}
	if _, err := db.SessionUser(session); !errors.Is(err, ErrNotFound) {
		t.Fatalf("session after disable: err = %v, want ErrNotFound", err)
	}
	rows, err := db.ListRequests(u.ID, "", time.Time{}, 0, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("requests after disable = %+v, %v", rows, err)
	}

	// Re-enabling does not bring the revoked key back.
	if err := db.SetUserDisabled(u.ID, false); err != nil {
		t.Fatalf("SetUserDisabled false: %v", err)
	}
	if _, err := db.LookupAPIKey(plaintext); !errors.Is(err, ErrNotFound) {
		t.Fatalf("key after enable: err = %v, want ErrNotFound", err)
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

// TestChangePasswordAtomic covers the all-or-nothing contract: the hash, the
// forced-change flag and the session revocation apply together, and an attempt
// armed with a stale old hash (a concurrent change already applied) writes
// nothing at all.
func TestChangePasswordAtomic(t *testing.T) {
	db := newTestDB(t)
	u, err := db.CreateUser("alice", "old-hash", "user")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	doomed, err := db.CreateSession(u.ID)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	// A wrong current hash is rejected whole: no hash update, no flag, no
	// session loss.
	if err := db.ChangePassword(u.ID, "wrong-hash", "new-hash", true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("wrong current hash: err = %v, want ErrNotFound", err)
	}
	after, err := db.UserByID(u.ID)
	if err != nil {
		t.Fatalf("UserByID: %v", err)
	}
	if after.PasswordHash != "old-hash" || after.MustChangePassword {
		t.Fatalf("wrong-hash attempt wrote the password or flag: %+v", after)
	}
	if _, err := db.SessionUser(doomed); err != nil {
		t.Fatalf("wrong-hash attempt revoked sessions: %v", err)
	}

	// The real change updates hash and flag and revokes every session in the
	// same transaction.
	if err := db.ChangePassword(u.ID, "old-hash", "new-hash", true); err != nil {
		t.Fatalf("ChangePassword: %v", err)
	}
	if _, err := db.SessionUser(doomed); !errors.Is(err, ErrNotFound) {
		t.Fatal("session survived its user's password change")
	}
	after, err = db.UserByID(u.ID)
	if err != nil {
		t.Fatalf("UserByID: %v", err)
	}
	if after.PasswordHash != "new-hash" || !after.MustChangePassword {
		t.Fatalf("password change did not apply: %+v", after)
	}
}

// TestResetPasswordRevokesSessions covers the admin and recovery paths: they
// need no old password, but must still replace the hash, set the flag and
// revoke every session in one write.
func TestResetPasswordRevokesSessions(t *testing.T) {
	db := newTestDB(t)
	u, err := db.CreateUser("alice", "old-hash", "user")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	doomed, err := db.CreateSession(u.ID)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	if err := db.ResetPassword(u.ID, "new-hash", true); err != nil {
		t.Fatalf("ResetPassword: %v", err)
	}
	if _, err := db.SessionUser(doomed); !errors.Is(err, ErrNotFound) {
		t.Fatal("session survived its user's password reset")
	}
	after, err := db.UserByID(u.ID)
	if err != nil {
		t.Fatalf("UserByID: %v", err)
	}
	if after.PasswordHash != "new-hash" || !after.MustChangePassword {
		t.Fatalf("reset did not apply: %+v", after)
	}

	// An unknown user is an error, not a silent no-op.
	if err := db.ResetPassword(u.ID+999, "hash-x", true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown user: err = %v, want ErrNotFound", err)
	}
}

// TestResetPasswordRevokesAPIKeys covers the leak a reset exists to close: a
// key minted before the reset must not keep working after it.
func TestResetPasswordRevokesAPIKeys(t *testing.T) {
	db := newTestDB(t)
	user, err := db.CreateUser("alice", "hash", "user")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	_, plain, err := db.CreateAPIKey(user.ID, "laptop")
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	if err := db.ResetPassword(user.ID, "newhash", true); err != nil {
		t.Fatalf("ResetPassword: %v", err)
	}
	if _, err := db.LookupAPIKey(plain); !errors.Is(err, ErrNotFound) {
		t.Fatalf("key after reset: err = %v, want ErrNotFound", err)
	}
	if err := db.RecoverPassword(user.ID, "newhash"); err != nil {
		t.Fatalf("RecoverPassword: %v", err)
	}
	keys, err := db.ListAPIKeys(user.ID)
	if err != nil {
		t.Fatalf("ListAPIKeys: %v", err)
	}
	if len(keys) != 0 {
		t.Fatalf("recovery left %d live keys, want 0", len(keys))
	}
}

// TestCreateUserRejectsCaseVariants pins usernames as unique ignoring case:
// "Admin" must not be creatable next to "admin".
func TestCreateUserRejectsCaseVariants(t *testing.T) {
	db := newTestDB(t)
	if _, err := db.CreateUser("admin", "hash", "admin"); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if _, err := db.CreateUser("Admin", "hash", "user"); !errors.Is(err, ErrConflict) {
		t.Fatalf("case-variant create: err = %v, want ErrConflict", err)
	}
}

// TestLoginFailuresRecordAndClear covers the persistent per-account counter
// behind the sign-in backoff.
func TestLoginFailuresRecordAndClear(t *testing.T) {
	db := newTestDB(t)
	if n, _, err := db.LoginFailures("alice"); err != nil || n != 0 {
		t.Fatalf("fresh counter = %d, %v; want 0", n, err)
	}
	for range 3 {
		if err := db.RecordLoginFailure("alice"); err != nil {
			t.Fatalf("RecordLoginFailure: %v", err)
		}
	}
	n, last, err := db.LoginFailures("alice")
	if err != nil || n != 3 || last.IsZero() {
		t.Fatalf("counter = %d at %v, %v; want 3 with a timestamp", n, last, err)
	}
	if err := db.ClearLoginFailures("alice"); err != nil {
		t.Fatalf("ClearLoginFailures: %v", err)
	}
	if n, _, err := db.LoginFailures("alice"); err != nil || n != 0 {
		t.Fatalf("cleared counter = %d, %v; want 0", n, err)
	}
}

// TestLoginFailureDecayRestartsStaleCounts covers the decay: a failure that
// arrives long after the previous one starts the count at 1 again instead of
// incrementing a stale streak.
func TestLoginFailureDecayRestartsStaleCounts(t *testing.T) {
	db := newTestDB(t)
	for range 5 {
		if err := db.RecordLoginFailure("alice"); err != nil {
			t.Fatalf("RecordLoginFailure: %v", err)
		}
	}
	stale := formatTime(time.Now().UTC().Add(-time.Hour))
	if _, err := db.sql.Exec(`UPDATE login_attempts SET last_at = ?`, stale); err != nil {
		t.Fatalf("backdate failures: %v", err)
	}
	if err := db.RecordLoginFailure("alice"); err != nil {
		t.Fatalf("RecordLoginFailure after decay: %v", err)
	}
	if n, _, err := db.LoginFailures("alice"); err != nil || n != 1 {
		t.Fatalf("decayed counter = %d, %v; want 1", n, err)
	}
}

// TestLoginAttemptsAreCapped covers the row bound: spraying unique usernames
// cannot grow the table past loginAttemptsMaxRows.
func TestLoginAttemptsAreCapped(t *testing.T) {
	db := newTestDB(t)
	now := formatTime(time.Now().UTC())
	for i := range loginAttemptsMaxRows + 5 {
		if _, err := db.sql.Exec(`INSERT INTO login_attempts (username, fails, last_at) VALUES ('spray-' || ?, 1, ?)`, i, now); err != nil {
			t.Fatalf("seed login_attempts %d: %v", i, err)
		}
	}
	if err := db.RecordLoginFailure("alice"); err != nil {
		t.Fatalf("RecordLoginFailure: %v", err)
	}
	var n int
	if err := db.sql.QueryRow(`SELECT COUNT(*) FROM login_attempts`).Scan(&n); err != nil {
		t.Fatalf("count login_attempts: %v", err)
	}
	if n != loginAttemptsMaxRows {
		t.Fatalf("login_attempts rows = %d, want cap %d", n, loginAttemptsMaxRows)
	}
}
