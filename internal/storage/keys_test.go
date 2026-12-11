package storage

import (
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"
)

// TestDisabledOwnerKeyIsRejected covers the auth check on its own: the account
// is flagged but its key rows are left in place, which is the state a key
// created during the disable sweep leaves behind.
func TestDisabledOwnerKeyIsRejected(t *testing.T) {
	db := newTestDB(t)
	user, err := db.CreateUser("alice", "hash", "user")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	_, plain, err := db.CreateAPIKey(user.ID, "laptop")
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	if _, err := db.sql.Exec(`UPDATE users SET disabled = 1 WHERE id = ?`, user.ID); err != nil {
		t.Fatalf("flag the account disabled: %v", err)
	}
	if _, err := db.LookupAPIKey(plain); !errors.Is(err, ErrNotFound) {
		t.Fatalf("key of a disabled owner: err = %v, want ErrNotFound", err)
	}
}

// TestCreateAPIKeyRefusesDisabledOwner closes the window instead of only
// rejecting the key when it is used.
func TestCreateAPIKeyRefusesDisabledOwner(t *testing.T) {
	db := newTestDB(t)
	user, err := db.CreateUser("alice", "hash", "user")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if err := db.SetUserDisabled(user.ID, true); err != nil {
		t.Fatalf("SetUserDisabled: %v", err)
	}
	if _, _, err := db.CreateAPIKey(user.ID, "late"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("CreateAPIKey for a disabled owner: err = %v, want ErrNotFound", err)
	}
	var n int
	if err := db.sql.QueryRow(`SELECT count(*) FROM api_keys WHERE user_id = ?`, user.ID).Scan(&n); err != nil {
		t.Fatalf("count keys: %v", err)
	}
	if n != 0 {
		t.Fatalf("keys stored for a disabled owner = %d, want 0", n)
	}
}

func TestAPIKeyLifecycle(t *testing.T) {
	db := newTestDB(t)
	user, err := db.CreateUser("alice", "hash", "user")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	k, plain, err := db.CreateAPIKey(user.ID, "laptop")
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	if !strings.HasPrefix(plain, "goro-") {
		t.Fatalf("plaintext %q lacks goro- prefix", plain)
	}
	if k.UserID != user.ID || k.Name != "laptop" || k.CreatedAt.IsZero() {
		t.Fatalf("CreateAPIKey returned %+v", k)
	}

	var stored string
	if err := db.sql.QueryRow(`SELECT key_hash FROM api_keys WHERE id = ?`, k.ID).Scan(&stored); err != nil {
		t.Fatalf("select key_hash: %v", err)
	}
	if strings.Contains(stored, plain) {
		t.Fatal("database stores the plaintext key")
	}

	got, err := db.LookupAPIKey(plain)
	if err != nil {
		t.Fatalf("LookupAPIKey: %v", err)
	}
	if got.ID != k.ID {
		t.Fatalf("LookupAPIKey ID = %d, want %d", got.ID, k.ID)
	}
	if keys, err := db.ListAPIKeys(user.ID); err != nil || len(keys) != 1 || keys[0].ID != k.ID {
		t.Fatalf("ListAPIKeys = %+v, %v; want the live key", keys, err)
	}

	if err := db.RevokeAPIKey(k.ID); err != nil {
		t.Fatalf("RevokeAPIKey: %v", err)
	}
	if _, err := db.LookupAPIKey(plain); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoked key: err = %v, want ErrNotFound", err)
	}
	if _, err := db.LookupAPIKey("goro-bogus"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bogus key: err = %v, want ErrNotFound", err)
	}

	// The row stays for the usage history, but its digest is gone and the key
	// is hidden from every listing.
	var storedHash sql.NullString
	if err := db.sql.QueryRow(`SELECT key_hash FROM api_keys WHERE id = ?`, k.ID).Scan(&storedHash); err != nil {
		t.Fatalf("select key_hash after revoke: %v", err)
	}
	if storedHash.Valid {
		t.Fatalf("revoked key kept its digest %q", storedHash.String)
	}
	for _, userID := range []int64{user.ID, 0} {
		if keys, err := db.ListAPIKeys(userID); err != nil || len(keys) != 0 {
			t.Fatalf("ListAPIKeys(%d) after revoke = %v, %v; want none", userID, keys, err)
		}
	}
}

// TestExpiredAPIKeyIsRejected covers the optional key expiry: a key whose
// time has passed resolves exactly like a revoked one and no longer lists
// as active, while a live key's expiry still carries through the listing.
func TestExpiredAPIKeyIsRejected(t *testing.T) {
	db := newTestDB(t)
	user, err := db.CreateUser("alice", "hash", "user")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	past := time.Now().Add(-time.Hour)
	_, plain, err := db.CreateAPIKeyExpiring(user.ID, "old", &past)
	if err != nil {
		t.Fatalf("CreateAPIKeyExpiring: %v", err)
	}
	if _, err := db.LookupAPIKey(plain); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired key: err = %v, want ErrNotFound", err)
	}
	future := time.Now().Add(time.Hour)
	_, plain, err = db.CreateAPIKeyExpiring(user.ID, "fresh", &future)
	if err != nil {
		t.Fatalf("CreateAPIKeyExpiring: %v", err)
	}
	if _, err := db.LookupAPIKey(plain); err != nil {
		t.Fatalf("live key rejected: %v", err)
	}
	keys, err := db.ListAPIKeys(user.ID)
	if err != nil {
		t.Fatalf("ListAPIKeys: %v", err)
	}
	if len(keys) != 1 || keys[0].Name != "fresh" || keys[0].ExpiresAt == nil {
		t.Fatalf("listing = %+v, want only the live key with its expiry", keys)
	}

	// The including-expired listing (admin page) carries both, with the dead
	// one marked Expired so it can still be shown and revoked.
	all, err := db.ListAPIKeysIncludingExpired(user.ID)
	if err != nil {
		t.Fatalf("ListAPIKeysIncludingExpired: %v", err)
	}
	byName := make(map[string]APIKey, len(all))
	for _, k := range all {
		byName[k.Name] = k
	}
	if len(all) != 2 || !byName["old"].Expired || byName["fresh"].Expired {
		t.Fatalf("including-expired listing = %+v, want old expired + fresh live", all)
	}
}

// TestMustChangeOwnerKeyIsRejected pins the forced-change gate on the API
// path: a key whose owner still has to change a reset password resolves
// nowhere until they do.
func TestMustChangeOwnerKeyIsRejected(t *testing.T) {
	db := newTestDB(t)
	user, err := db.CreateUser("alice", "hash", "user")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	_, plain, err := db.CreateAPIKey(user.ID, "laptop")
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	if err := db.SetMustChangePassword(user.ID, true); err != nil {
		t.Fatalf("SetMustChangePassword: %v", err)
	}
	if _, err := db.LookupAPIKey(plain); !errors.Is(err, ErrNotFound) {
		t.Fatalf("key of must-change owner: err = %v, want ErrNotFound", err)
	}
}
