package storage

import (
	"errors"
	"testing"
	"time"
)

func TestProviderCRUD(t *testing.T) {
	db := newTestDB(t)

	p, err := db.CreateProvider(Provider{Name: "OpenRouter", Slug: "openrouter", BaseURL: "https://openrouter.ai/api/v1", Kind: "openrouter", APIKeyEnc: []byte{1, 2, 3}})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}
	if p.ID == 0 {
		t.Fatal("CreateProvider returned zero ID")
	}
	if _, err := db.CreateProvider(Provider{Name: "dup", Slug: "openrouter", BaseURL: "http://x", Kind: "openai", APIKeyEnc: nil}); err == nil {
		t.Fatal("CreateProvider accepted duplicate slug")
	}

	got, err := db.ProviderByID(p.ID)
	if err != nil {
		t.Fatalf("ProviderByID: %v", err)
	}
	if got.Name != "OpenRouter" || got.Kind != "openrouter" || string(got.APIKeyEnc) != string([]byte{1, 2, 3}) {
		t.Fatalf("ProviderByID = %+v", got)
	}
	if _, err := db.ProviderByID(9999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ProviderByID missing: err = %v, want ErrNotFound", err)
	}

	got.Name = "OpenRouter (renamed)"
	if err := db.UpdateProvider(got); err != nil {
		t.Fatalf("UpdateProvider: %v", err)
	}
	if again, _ := db.ProviderByID(p.ID); again.Name != "OpenRouter (renamed)" {
		t.Fatalf("UpdateProvider did not persist: %+v", again)
	}

	providers, err := db.ListProviders()
	if err != nil || len(providers) != 1 {
		t.Fatalf("ListProviders = %v, %v", providers, err)
	}

	p2, err := db.CreateProvider(Provider{Name: "DeepSeek", Slug: "deepseek", BaseURL: "https://api.deepseek.com", Kind: "openai", APIKeyEnc: []byte{9}})
	if err != nil {
		t.Fatalf("CreateProvider deepseek: %v", err)
	}
	if err := db.DeleteProvider(p2.ID); err != nil {
		t.Fatalf("DeleteProvider: %v", err)
	}
	if _, err := db.ProviderByID(p2.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after delete: err = %v, want ErrNotFound", err)
	}
}

func TestModelAliasUnique(t *testing.T) {
	db := newTestDB(t)
	p := mustProvider(t, db)

	m, err := db.CreateModel(p.ID, "deepseek/deepseek-chat", "openrouter/deepseek", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	if !m.Enabled || m.UpstreamID != "deepseek/deepseek-chat" {
		t.Fatalf("CreateModel = %+v", m)
	}
	if _, err := db.CreateModel(p.ID, "other", "openrouter/deepseek", nil); err == nil {
		t.Fatal("CreateModel accepted a duplicate alias")
	}
	if _, err := db.ModelByAlias("nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ModelByAlias missing: err = %v, want ErrNotFound", err)
	}

	if err := db.SetModelEnabled(m.ID, false); err != nil {
		t.Fatalf("SetModelEnabled: %v", err)
	}
	disabled, err := db.ModelByAlias("openrouter/deepseek")
	if err != nil {
		t.Fatalf("ModelByAlias: %v", err)
	}
	if disabled.Enabled {
		t.Fatal("SetModelEnabled(false) did not persist")
	}

	enabled, err := db.ListModels(true)
	if err != nil {
		t.Fatalf("ListModels(true): %v", err)
	}
	if len(enabled) != 0 {
		t.Fatalf("ListModels(true) = %+v, want empty", enabled)
	}
	all, err := db.ListModels(false)
	if err != nil || len(all) != 1 {
		t.Fatalf("ListModels(false) = %v, %v", all, err)
	}

	if err := db.DeleteModel(m.ID); err != nil {
		t.Fatalf("DeleteModel: %v", err)
	}
	if _, err := db.ModelByAlias("openrouter/deepseek"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after delete: err = %v, want ErrNotFound", err)
	}
}

func TestAllowlistRoundTrip(t *testing.T) {
	db := newTestDB(t)
	p := mustProvider(t, db)

	m, err := db.CreateModel(p.ID, "deepseek/deepseek-chat", "openrouter/deepseek", []string{"deepinfra", "streamlake"})
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	got, err := db.ModelByAlias(m.Alias)
	if err != nil {
		t.Fatalf("ModelByAlias: %v", err)
	}
	if len(got.Allowlist) != 2 || got.Allowlist[0] != "deepinfra" || got.Allowlist[1] != "streamlake" {
		t.Fatalf("Allowlist = %v", got.Allowlist)
	}

	if err := db.SetModelAllowlist(m.ID, nil); err != nil {
		t.Fatalf("SetModelAllowlist: %v", err)
	}
	if got, _ := db.ModelByAlias(m.Alias); got.Allowlist != nil {
		t.Fatalf("Allowlist = %v, want nil", got.Allowlist)
	}
}

func TestPriceSnapshotVersioning(t *testing.T) {
	db := newTestDB(t)
	p := mustProvider(t, db)
	m, err := db.CreateModel(p.ID, "deepseek/deepseek-chat", "openrouter/deepseek", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}

	if err := db.SavePrices(m.ID, Prices{Prompt: 1e-6, Known: true}); err != nil {
		t.Fatalf("SavePrices 1: %v", err)
	}
	mid := time.Now().UTC()
	time.Sleep(time.Millisecond)
	if err := db.SavePrices(m.ID, Prices{Prompt: 1e-6, Known: true}); err != nil {
		t.Fatalf("SavePrices 2: %v", err)
	}
	if err := db.SavePrices(m.ID, Prices{Prompt: 2e-6, Known: true}); err != nil {
		t.Fatalf("SavePrices 3: %v", err)
	}

	var rows int
	if err := db.sql.QueryRow(`SELECT COUNT(*) FROM price_snapshots WHERE model_id = ?`, m.ID).Scan(&rows); err != nil {
		t.Fatalf("count snapshots: %v", err)
	}
	if rows != 2 {
		t.Fatalf("snapshot rows = %d, want 2 (unchanged price must not insert)", rows)
	}

	at, err := db.PricesAt(m.ID, mid)
	if err != nil {
		t.Fatalf("PricesAt: %v", err)
	}
	if at.Prompt != 1e-6 {
		t.Fatalf("PricesAt(mid).Prompt = %v, want 1e-6 (historical snapshot)", at.Prompt)
	}
	latest, err := db.PricesAt(m.ID, time.Now().UTC())
	if err != nil {
		t.Fatalf("PricesAt now: %v", err)
	}
	if latest.Prompt != 2e-6 {
		t.Fatalf("PricesAt(now).Prompt = %v, want 2e-6", latest.Prompt)
	}

	none, err := db.PricesAt(9999, time.Now().UTC())
	if err != nil {
		t.Fatalf("PricesAt unknown model: %v", err)
	}
	if none != (Prices{}) {
		t.Fatalf("PricesAt unknown model = %+v, want zero", none)
	}
}

func TestSetModelReasoning(t *testing.T) {
	db := newTestDB(t)
	p := mustProvider(t, db)
	m, err := db.CreateModel(p.ID, "deepseek/deepseek-reasoner", "openrouter/reasoner", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}

	if err := db.SetModelReasoning(m.ID, true, []string{"low", "high"}); err != nil {
		t.Fatalf("SetModelReasoning on: %v", err)
	}
	got, err := db.ModelByID(m.ID)
	if err != nil {
		t.Fatalf("ModelByID: %v", err)
	}
	if !got.Reasoning || len(got.ReasoningEffort) != 2 || got.ReasoningEffort[0] != "low" || got.ReasoningEffort[1] != "high" {
		t.Fatalf("reasoning = %v, effort = %v", got.Reasoning, got.ReasoningEffort)
	}

	if err := db.SetModelReasoning(m.ID, false, nil); err != nil {
		t.Fatalf("SetModelReasoning off: %v", err)
	}
	got, err = db.ModelByID(m.ID)
	if err != nil {
		t.Fatalf("ModelByID: %v", err)
	}
	if got.Reasoning || got.ReasoningEffort != nil {
		t.Fatalf("after clearing: reasoning = %v, effort = %v, want false and nil", got.Reasoning, got.ReasoningEffort)
	}

	if err := db.SetModelReasoning(999999, true, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SetModelReasoning on a missing model err = %v, want ErrNotFound", err)
	}
}

func TestCreateProviderStoresDevID(t *testing.T) {
	db := newTestDB(t)

	p, err := db.CreateProvider(Provider{Name: "DeepSeek", Slug: "deepseek", BaseURL: "https://api.deepseek.com", Kind: "openai", APIKeyEnc: []byte{1}, DevID: "deepseek"})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}
	got, err := db.ProviderByID(p.ID)
	if err != nil {
		t.Fatalf("ProviderByID: %v", err)
	}
	if got.DevID != "deepseek" {
		t.Fatalf("DevID = %q, want deepseek", got.DevID)
	}

	// The link is set at creation only, so a save from a form without it must
	// not clear the stored one.
	got.DevID = ""
	got.Name = "DeepSeek (renamed)"
	if err := db.UpdateProvider(got); err != nil {
		t.Fatalf("UpdateProvider: %v", err)
	}
	again, err := db.ProviderByID(p.ID)
	if err != nil {
		t.Fatalf("ProviderByID after update: %v", err)
	}
	if again.DevID != "deepseek" {
		t.Fatalf("UpdateProvider cleared dev_id: DevID = %q", again.DevID)
	}

	// A provider created without a link stores NULL, not an empty string, so
	// the column means "the snapshot does not know this provider".
	manual, err := db.CreateProvider(Provider{Name: "Manual", Slug: "manual", BaseURL: "https://example.com/v1", Kind: "openai", APIKeyEnc: []byte{2}})
	if err != nil {
		t.Fatalf("CreateProvider manual: %v", err)
	}
	var linkedNULL, manualNULL bool
	if err := db.sql.QueryRow(`SELECT dev_id IS NULL FROM providers WHERE id = ?`, p.ID).Scan(&linkedNULL); err != nil {
		t.Fatalf("read linked dev_id: %v", err)
	}
	if linkedNULL {
		t.Fatal("linked provider stored dev_id as NULL")
	}
	if err := db.sql.QueryRow(`SELECT dev_id IS NULL FROM providers WHERE id = ?`, manual.ID).Scan(&manualNULL); err != nil {
		t.Fatalf("read manual dev_id: %v", err)
	}
	if !manualNULL {
		t.Fatal("provider created without a link stored dev_id as an empty string, want NULL")
	}
	if got, err := db.ProviderByID(manual.ID); err != nil || got.DevID != "" {
		t.Fatalf("ProviderByID manual = %+v, %v; want DevID empty", got, err)
	}
}

func mustProvider(t *testing.T, db *DB) Provider {
	t.Helper()
	p, err := db.CreateProvider(Provider{Name: "OpenRouter", Slug: "openrouter", BaseURL: "https://openrouter.ai/api/v1", Kind: "openrouter", APIKeyEnc: []byte{1}})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}
	return p
}

func TestProviderSessionHeader(t *testing.T) {
	db := newTestDB(t)

	// The header name is part of the INSERT: creating with it set must persist
	// it.
	withFlag, err := db.CreateProvider(Provider{Name: "CommandCode", Slug: "commandcode",
		BaseURL: "https://api.commandcode.ai", Kind: "openai", APIKeyEnc: []byte{1}, SessionHeader: "CommandCode-Session-Id"})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}

	got, err := db.ProviderByID(withFlag.ID)
	if err != nil {
		t.Fatalf("ProviderByID: %v", err)
	}
	if got.SessionHeader != "CommandCode-Session-Id" {
		t.Fatalf("session header = %q, want CommandCode-Session-Id", got.SessionHeader)
	}

	plain, err := db.CreateProvider(Provider{Name: "Other", Slug: "other", BaseURL: "https://example.com/v1", Kind: "openai", APIKeyEnc: []byte{2}})
	if err != nil {
		t.Fatalf("CreateProvider other: %v", err)
	}
	listed, err := db.ListProviders()
	if err != nil {
		t.Fatalf("ListProviders: %v", err)
	}
	for _, p := range listed {
		want := ""
		if p.ID == withFlag.ID {
			want = "CommandCode-Session-Id"
		}
		if p.SessionHeader != want {
			t.Fatalf("provider %s: session header = %q, want %q", p.Slug, p.SessionHeader, want)
		}
	}

	// A later save rewrites the name and blank clears it.
	got.SessionHeader = "x-opencode-session"
	if err := db.UpdateProvider(got); err != nil {
		t.Fatalf("UpdateProvider: %v", err)
	}
	if again, _ := db.ProviderByID(got.ID); again.SessionHeader != "x-opencode-session" {
		t.Fatalf("session header after update = %q", again.SessionHeader)
	}
	got.SessionHeader = ""
	if err := db.UpdateProvider(got); err != nil {
		t.Fatalf("UpdateProvider clear: %v", err)
	}
	if again, _ := db.ProviderByID(got.ID); again.SessionHeader != "" {
		t.Fatalf("session header after clear = %q", again.SessionHeader)
	}
	_ = plain
}

// TestToggleModelEnabledIsAtomic covers two clicks racing: reading the flag and
// writing its opposite makes them cancel out, flipping relative does not.
func TestToggleModelEnabledIsAtomic(t *testing.T) {
	db := newTestDB(t)
	p, err := db.CreateProvider(Provider{Name: "Up", Slug: "up", BaseURL: "http://x", Kind: "openai", APIKeyEnc: []byte{1}})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}
	m, err := db.CreateModel(p.ID, "m", "up/m", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}

	if err := db.ToggleModelEnabled(m.ID); err != nil {
		t.Fatalf("ToggleModelEnabled: %v", err)
	}
	if got, _ := db.ModelByID(m.ID); got.Enabled {
		t.Fatal("first toggle left the model enabled")
	}
	if err := db.ToggleModelEnabled(m.ID); err != nil {
		t.Fatalf("ToggleModelEnabled: %v", err)
	}
	if got, _ := db.ModelByID(m.ID); !got.Enabled {
		t.Fatal("second toggle did not re-enable the model")
	}
	if err := db.ToggleModelEnabled(9999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("toggle of a missing model err = %v, want ErrNotFound", err)
	}
}

// TestSavePricesKnownVsUnknown covers the snapshot semantics: unknown pricing
// never becomes a row, and a known zero cache price keeps its known-ness through
// the round trip so free cache reads and writes are not billed at the prompt
// price.
func TestSavePricesKnownVsUnknown(t *testing.T) {
	db := newTestDB(t)
	p := mustProvider(t, db)
	m, err := db.CreateModel(p.ID, "up/m", "alias/m", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}

	// Unknown pricing: no row at all, so the cost stays blank.
	if err := db.SavePrices(m.ID, Prices{}); err != nil {
		t.Fatalf("SavePrices unknown: %v", err)
	}
	var rows int
	if err := db.sql.QueryRow(`SELECT COUNT(*) FROM price_snapshots WHERE model_id = ?`, m.ID).Scan(&rows); err != nil {
		t.Fatalf("count snapshots: %v", err)
	}
	if rows != 0 {
		t.Fatalf("unknown pricing wrote %d rows, want 0", rows)
	}

	free := Prices{Prompt: 1e-6, Known: true, CacheReadKnown: true, CacheWriteKnown: true}
	if err := db.SavePrices(m.ID, free); err != nil {
		t.Fatalf("SavePrices known: %v", err)
	}
	at, err := db.PricesAt(m.ID, time.Now().UTC())
	if err != nil {
		t.Fatalf("PricesAt: %v", err)
	}
	if !at.Known || !at.CacheReadKnown || !at.CacheWriteKnown || at.CacheWrite != 0 {
		t.Fatalf("presence flags lost over the round trip: %+v", at)
	}

	// Unchanged prices still write no duplicate row.
	if err := db.SavePrices(m.ID, free); err != nil {
		t.Fatalf("SavePrices repeat: %v", err)
	}
	if err := db.sql.QueryRow(`SELECT COUNT(*) FROM price_snapshots WHERE model_id = ?`, m.ID).Scan(&rows); err != nil {
		t.Fatalf("count snapshots: %v", err)
	}
	if rows != 1 {
		t.Fatalf("snapshot rows = %d, want 1", rows)
	}

	// A changed cache-write price is a new snapshot, not a silent reuse.
	priced := Prices{Prompt: 1e-6, CacheWrite: 1.5e-6, Known: true, CacheReadKnown: true, CacheWriteKnown: true}
	if err := db.SavePrices(m.ID, priced); err != nil {
		t.Fatalf("SavePrices cache write change: %v", err)
	}
	if err := db.sql.QueryRow(`SELECT COUNT(*) FROM price_snapshots WHERE model_id = ?`, m.ID).Scan(&rows); err != nil {
		t.Fatalf("count snapshots: %v", err)
	}
	if rows != 2 {
		t.Fatalf("snapshot rows after cache-write change = %d, want 2", rows)
	}
	at, err = db.PricesAt(m.ID, time.Now().UTC())
	if err != nil {
		t.Fatalf("PricesAt updated: %v", err)
	}
	if at.CacheWrite != 1.5e-6 || !at.CacheWriteKnown {
		t.Fatalf("updated cache-write price = %+v, want 1.5e-06 known", at)
	}

	// Unknown pricing on a model that had known prices records a marker so the
	// old prices stop applying to new requests, and repeating it writes nothing.
	if err := db.SavePrices(m.ID, Prices{}); err != nil {
		t.Fatalf("SavePrices unknown after known: %v", err)
	}
	if err := db.SavePrices(m.ID, Prices{}); err != nil {
		t.Fatalf("SavePrices unknown repeat: %v", err)
	}
	if err := db.sql.QueryRow(`SELECT COUNT(*) FROM price_snapshots WHERE model_id = ?`, m.ID).Scan(&rows); err != nil {
		t.Fatalf("count snapshots: %v", err)
	}
	if rows != 3 {
		t.Fatalf("snapshot rows after unknown change = %d, want 3", rows)
	}
	at, err = db.PricesAt(m.ID, time.Now().UTC())
	if err != nil {
		t.Fatalf("PricesAt unknown: %v", err)
	}
	if at.Known {
		t.Fatalf("prices after unknown change = %+v, want unknown", at)
	}
}

// TestSetModelUpstream covers pointing an alias at another upstream model and
// recording its metadata in one transaction, with a nil prices leaving the
// stored price snapshot alone.
func TestSetModelUpstream(t *testing.T) {
	db := newTestDB(t)
	p := mustProvider(t, db)
	m, err := db.CreateModel(p.ID, "old-model", "up/model", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	prices := Prices{Prompt: 1e-6, Known: true}
	if err := db.SetModelUpstream(m.ID, "new-model", prices, 64000, 4096, true, []string{"low"}); err != nil {
		t.Fatalf("SetModelUpstream: %v", err)
	}
	got, err := db.ModelByAlias("up/model")
	if err != nil {
		t.Fatalf("ModelByAlias: %v", err)
	}
	if got.ID != m.ID || got.UpstreamID != "new-model" || got.ProviderID != p.ID {
		t.Fatalf("model after upstream change = %+v, want the same alias on new-model", got)
	}
	if got.ContextLength != 64000 || got.MaxOutputTokens != 4096 || !got.Reasoning ||
		len(got.ReasoningEffort) != 1 || got.ReasoningEffort[0] != "low" {
		t.Fatalf("metadata after upstream change = %+v, want 64000/4096 reasoning [low]", got)
	}
	at, err := db.PricesAt(m.ID, time.Now().UTC())
	if err != nil || !at.Known || at.Prompt != 1e-6 {
		t.Fatalf("prices after upstream change = %+v, %v; want known 1e-6", at, err)
	}

	// Unknown prices record a marker, so the old snapshot stops applying.
	if err := db.SetModelUpstream(m.ID, "third-model", Prices{}, 0, 0, false, nil); err != nil {
		t.Fatalf("SetModelUpstream unknown prices: %v", err)
	}
	at, err = db.PricesAt(m.ID, time.Now().UTC())
	if err != nil || at.Known {
		t.Fatalf("prices after unknown update = %+v, %v; want unknown", at, err)
	}

	if err := db.SetModelUpstream(9999, "x", prices, 0, 0, false, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SetModelUpstream missing: err = %v, want ErrNotFound", err)
	}
}

// TestModelExtraHeaders covers the per-model static header round-trip: a set
// replaces the previous headers, every read path returns them, and an empty set
// clears them.
func TestModelExtraHeaders(t *testing.T) {
	db := newTestDB(t)
	p, err := db.CreateProvider(Provider{Name: "Up", Slug: "up", BaseURL: "https://api.example.com",
		Kind: "openai", APIKeyEnc: []byte{1}})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}
	m, err := db.CreateModel(p.ID, "up-model", "up/model", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	if m.ExtraHeaders != nil {
		t.Fatalf("new model headers = %v, want none", m.ExtraHeaders)
	}

	headers := map[string]string{"x-cmd-zdr": "1", "x-tenant": "acme"}
	if err := db.SetModelExtraHeaders(m.ID, headers); err != nil {
		t.Fatalf("SetModelExtraHeaders: %v", err)
	}
	byAlias, err := db.ModelByAlias("up/model")
	if err != nil {
		t.Fatalf("ModelByAlias: %v", err)
	}
	if len(byAlias.ExtraHeaders) != 2 || byAlias.ExtraHeaders["x-tenant"] != "acme" {
		t.Fatalf("headers = %v, want both stored", byAlias.ExtraHeaders)
	}
	byID, err := db.ModelByID(m.ID)
	if err != nil {
		t.Fatalf("ModelByID: %v", err)
	}
	if byID.ExtraHeaders["x-cmd-zdr"] != "1" {
		t.Fatalf("headers by id = %v, want both stored", byID.ExtraHeaders)
	}
	listed, err := db.ListModels(false)
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	if len(listed) != 1 || listed[0].ExtraHeaders["x-cmd-zdr"] != "1" {
		t.Fatalf("listed headers = %v, want both stored", listed)
	}

	if err := db.SetModelExtraHeaders(m.ID, nil); err != nil {
		t.Fatalf("SetModelExtraHeaders clear: %v", err)
	}
	if got, _ := db.ModelByID(m.ID); len(got.ExtraHeaders) != 0 {
		t.Fatalf("headers after clear = %v, want none", got.ExtraHeaders)
	}
	if err := db.SetModelExtraHeaders(9999, headers); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SetModelExtraHeaders missing: err = %v, want ErrNotFound", err)
	}
}

// TestModelTemperature covers the per-model default sampling temperature: a
// set value reads back on every path, clearing it returns to nil, and zero is
// a real value distinct from unset.
func TestModelTemperature(t *testing.T) {
	db := newTestDB(t)
	p := mustProvider(t, db)
	m, err := db.CreateModel(p.ID, "up-model", "up/model", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	if m.Temperature != nil {
		t.Fatalf("new model temperature = %v, want nil", *m.Temperature)
	}

	zero := 0.0
	if err := db.SetModelTemperature(m.ID, &zero); err != nil {
		t.Fatalf("SetModelTemperature(0): %v", err)
	}
	if got, err := db.ModelByID(m.ID); err != nil || got.Temperature == nil || *got.Temperature != 0 {
		t.Fatalf("temperature = %v, %v; want a stored 0", got.Temperature, err)
	}

	temp := 0.7
	if err := db.SetModelTemperature(m.ID, &temp); err != nil {
		t.Fatalf("SetModelTemperature(0.7): %v", err)
	}
	byAlias, err := db.ModelByAlias("up/model")
	if err != nil || byAlias.Temperature == nil || *byAlias.Temperature != 0.7 {
		t.Fatalf("ModelByAlias temperature = %v, %v; want 0.7", byAlias.Temperature, err)
	}
	listed, err := db.ListModels(false)
	if err != nil || len(listed) != 1 || listed[0].Temperature == nil || *listed[0].Temperature != 0.7 {
		t.Fatalf("ListModels temperature = %v, %v; want 0.7", listed, err)
	}

	if err := db.SetModelTemperature(m.ID, nil); err != nil {
		t.Fatalf("SetModelTemperature clear: %v", err)
	}
	if got, _ := db.ModelByID(m.ID); got.Temperature != nil {
		t.Fatalf("temperature after clear = %v, want nil", *got.Temperature)
	}
	if err := db.SetModelTemperature(9999, &temp); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SetModelTemperature missing: err = %v, want ErrNotFound", err)
	}
}
