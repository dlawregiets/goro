package storage

import "testing"

// TestUpdateProviderDoesNotResurrectStaleKeys covers the two-tab race: a save
// with a blank key field must leave the stored key alone rather than write back
// the ciphertext the edit form loaded before another tab rotated the key.
func TestUpdateProviderDoesNotResurrectStaleKeys(t *testing.T) {
	db := newTestDB(t)
	old, _ := db.CreateProvider(Provider{
		Name: "Up", Slug: "up", BaseURL: "https://api.example.com", Kind: "openai",
		APIKeyEnc: []byte("old-ciphertext"),
	})

	// Another tab rotates the key directly after this form was loaded.
	rotated := []byte("new-ciphertext")
	if _, err := db.sql.Exec(`UPDATE providers SET api_key_enc = ? WHERE id = ?`, rotated, old.ID); err != nil {
		t.Fatalf("rotate key: %v", err)
	}

	stale := old // what the older tab still holds
	stale.Name = "Renamed"
	stale.APIKeyEnc = nil // blank key field: "keep the stored key"
	if err := db.UpdateProvider(stale); err != nil {
		t.Fatalf("UpdateProvider: %v", err)
	}

	after, err := db.ProviderByID(old.ID)
	if err != nil {
		t.Fatalf("ProviderByID: %v", err)
	}
	if string(after.APIKeyEnc) != string(rotated) {
		t.Fatal("a keep-key save wrote the stale ciphertext back over the rotation")
	}
	if after.Name != "Renamed" {
		t.Fatalf("name = %q, want the edited value", after.Name)
	}
}
