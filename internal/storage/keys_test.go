package storage

import (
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
	if k.UserID != user.ID || k.Name != "laptop" || k.CreatedAt.IsZero() || k.RevokedAt != nil {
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

	if err := db.RevokeAPIKey(k.ID); err != nil {
		t.Fatalf("RevokeAPIKey: %v", err)
	}
	if _, err := db.LookupAPIKey(plain); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoked key: err = %v, want ErrNotFound", err)
	}
	if _, err := db.LookupAPIKey("goro-bogus"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bogus key: err = %v, want ErrNotFound", err)
	}

	keys, err := db.ListAPIKeys(user.ID)
	if err != nil {
		t.Fatalf("ListAPIKeys: %v", err)
	}
	if len(keys) != 1 || keys[0].RevokedAt == nil {
		t.Fatalf("ListAPIKeys = %+v", keys)
	}
	if all, err := db.ListAPIKeys(0); err != nil || len(all) != 1 {
		t.Fatalf("ListAPIKeys(0) = %v, %v", all, err)
	}
}

// TestDeleteAPIKey covers removal: an unused key goes away, a missing id is
// ErrNotFound, and a key the request history refers to can only be revoked.
func TestDeleteAPIKey(t *testing.T) {
	db := newTestDB(t)
	user, err := db.CreateUser("alice", "hash", "user")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	unused, _, err := db.CreateAPIKey(user.ID, "unused")
	if err != nil {
		t.Fatalf("CreateAPIKey unused: %v", err)
	}
	used, _, err := db.CreateAPIKey(user.ID, "used")
	if err != nil {
		t.Fatalf("CreateAPIKey used: %v", err)
	}
	if err := db.InsertRequest(Request{
		TS: time.Now().UTC(), UserID: user.ID, APIKeyID: used.ID, ModelID: 1,
		Alias: "fast", UpstreamModel: "upstream", Status: 200,
	}); err != nil {
		t.Fatalf("InsertRequest: %v", err)
	}

	keys, err := db.ListAPIKeys(user.ID)
	if err != nil {
		t.Fatalf("ListAPIKeys: %v", err)
	}
	for _, k := range keys {
		if want := k.ID == used.ID; k.InUse != want {
			t.Fatalf("key %q InUse = %v, want %v", k.Name, k.InUse, want)
		}
	}

	if err := db.DeleteAPIKey(used.ID); !errors.Is(err, ErrInUse) {
		t.Fatalf("delete used key: err = %v, want ErrInUse", err)
	}
	if err := db.DeleteAPIKey(unused.ID); err != nil {
		t.Fatalf("delete unused key: %v", err)
	}
	if keys, err := db.ListAPIKeys(user.ID); err != nil || len(keys) != 1 || keys[0].ID != used.ID {
		t.Fatalf("after delete: keys = %v, %v", keys, err)
	}
	if err := db.DeleteAPIKey(unused.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete missing key: err = %v, want ErrNotFound", err)
	}
}
