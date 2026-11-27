package storage

import (
	"errors"
	"strings"
	"testing"
)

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
