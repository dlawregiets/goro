package storage

import "testing"

// TestDisabledProviderHidesItsModels covers the provider kill switch: new
// providers are enabled, and disabling one hides its models from the enabled
// list while leaving the full list (and re-enabling) intact.
func TestDisabledProviderHidesItsModels(t *testing.T) {
	db := newTestDB(t)
	p, err := db.CreateProvider(Provider{
		Name: "Up", Slug: "up", BaseURL: "https://api.example.com", Kind: "openai",
		APIKeyEnc: []byte{1},
	})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}
	if !p.Enabled {
		t.Fatal("new provider is disabled, want enabled")
	}
	if _, err := db.CreateModel(p.ID, "m", "up/m", nil); err != nil {
		t.Fatalf("CreateModel: %v", err)
	}

	if models, err := db.ListModels(true); err != nil || len(models) != 1 {
		t.Fatalf("ListModels(true) = %v, %v, want the one model", models, err)
	}
	if got, err := db.ProviderByID(p.ID); err != nil || !got.Enabled {
		t.Fatalf("ProviderByID enabled = %v, %v, want true", got.Enabled, err)
	}
	if listed, err := db.ListProviders(); err != nil || len(listed) != 1 || !listed[0].Enabled {
		t.Fatalf("ListProviders = %v, %v, want one enabled provider", listed, err)
	}

	if err := db.SetProviderEnabled(p.ID, false); err != nil {
		t.Fatalf("SetProviderEnabled: %v", err)
	}
	if models, err := db.ListModels(true); err != nil || len(models) != 0 {
		t.Fatalf("ListModels(true) after disable = %v, %v, want none", models, err)
	}
	if models, err := db.ListModels(false); err != nil || len(models) != 1 {
		t.Fatalf("ListModels(false) after disable = %v, %v, want the model kept", models, err)
	}

	if err := db.ToggleProviderEnabled(p.ID); err != nil {
		t.Fatalf("ToggleProviderEnabled: %v", err)
	}
	if models, err := db.ListModels(true); err != nil || len(models) != 1 {
		t.Fatalf("ListModels(true) after re-enable = %v, %v, want the model back", models, err)
	}
	if err := db.ToggleProviderEnabled(999999); err == nil {
		t.Fatal("ToggleProviderEnabled on a missing provider succeeded, want an error")
	}
}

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

// TestProviderExtraHeaders covers the static header round-trip: create stores
// them, update replaces or clears them, and an empty set stays NULL.
func TestProviderExtraHeaders(t *testing.T) {
	db := newTestDB(t)
	p, err := db.CreateProvider(Provider{
		Name: "Up", Slug: "up", BaseURL: "https://api.example.com", Kind: "openai",
		APIKeyEnc: []byte{1}, ExtraHeaders: map[string]string{"x-cmd-zdr": "1", "x-tenant": "acme"},
	})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}

	got, err := db.ProviderByID(p.ID)
	if err != nil {
		t.Fatalf("ProviderByID: %v", err)
	}
	if len(got.ExtraHeaders) != 2 || got.ExtraHeaders["x-cmd-zdr"] != "1" {
		t.Fatalf("headers = %v, want both stored", got.ExtraHeaders)
	}

	listed, err := db.ListProviders()
	if err != nil {
		t.Fatalf("ListProviders: %v", err)
	}
	if len(listed) != 1 || listed[0].ExtraHeaders["x-tenant"] != "acme" {
		t.Fatalf("listed headers = %v, want both stored", listed)
	}

	p.ExtraHeaders = map[string]string{"x-cmd-zdr": "2"}
	if err := db.UpdateProvider(p); err != nil {
		t.Fatalf("UpdateProvider: %v", err)
	}
	if got, _ := db.ProviderByID(p.ID); len(got.ExtraHeaders) != 1 || got.ExtraHeaders["x-cmd-zdr"] != "2" {
		t.Fatalf("headers after update = %v, want only x-cmd-zdr: 2", got.ExtraHeaders)
	}

	p.ExtraHeaders = nil
	if err := db.UpdateProvider(p); err != nil {
		t.Fatalf("UpdateProvider clear: %v", err)
	}
	if got, _ := db.ProviderByID(p.ID); len(got.ExtraHeaders) != 0 {
		t.Fatalf("headers after clear = %v, want none", got.ExtraHeaders)
	}
}
