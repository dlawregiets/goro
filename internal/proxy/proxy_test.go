package proxy

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/dlawregiets/goro/internal/crypto"
	"github.com/dlawregiets/goro/internal/storage"
)

type fixture struct {
	db  *storage.DB
	p   *Proxy
	srv *httptest.Server
	key string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	db, err := storage.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	keyBytes := make([]byte, 32)
	c, err := crypto.NewCipher(keyBytes)
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}

	user, err := db.CreateUser("alice", "hash", "user")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	_, plain, err := db.CreateAPIKey(user.ID, "test")
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}

	p := New(db, c, false)
	srv := httptest.NewServer(p.Handler())
	t.Cleanup(srv.Close)
	return &fixture{db: db, p: p, srv: srv, key: plain}
}

func (f *fixture) get(t *testing.T, path, bearer string) (*http.Response, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, f.srv.URL+path, nil)
	if err != nil {
		return nil, err
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	return http.DefaultClient.Do(req)
}

func (f *fixture) provider(t *testing.T) storage.Provider {
	t.Helper()
	providers, err := f.db.ListProviders()
	if err != nil {
		t.Fatalf("ListProviders: %v", err)
	}
	if len(providers) > 0 {
		return providers[0]
	}
	p, err := f.db.CreateProvider(storage.Provider{Name: "OpenRouter", Slug: "openrouter", BaseURL: "http://127.0.0.1:1", Kind: "openrouter", APIKeyEnc: []byte{1}})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}
	return p
}

func (f *fixture) addModel(t *testing.T, alias string, enabled bool) storage.Model {
	t.Helper()
	p := f.provider(t)
	m, err := f.db.CreateModel(p.ID, "deepseek/deepseek-chat", alias, nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	if !enabled {
		if err := f.db.SetModelEnabled(m.ID, false); err != nil {
			t.Fatalf("SetModelEnabled: %v", err)
		}
	}
	return m
}

func TestAuthRejectsBadKeys(t *testing.T) {
	f := newFixture(t)

	for name, bearer := range map[string]string{
		"missing": "",
		"invalid": "goro-not-a-real-key",
	} {
		resp, err := f.get(t, "/v1/models", bearer)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s: status = %d, want 401", name, resp.StatusCode)
		}
		var body struct {
			Error struct {
				Message string `json:"message"`
				Type    string `json:"type"`
			} `json:"error"`
		}
		if err := json.UnmarshalRead(resp.Body, &body); err != nil {
			t.Fatalf("%s: decode error body: %v", name, err)
		}
		if body.Error.Message == "" || body.Error.Type == "" {
			t.Fatalf("%s: error body = %+v", name, body.Error)
		}
	}

	// A revoked key must stop working.
	k, plain, err := f.db.CreateAPIKey(1, "temp")
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	if err := f.db.RevokeAPIKey(k.ID); err != nil {
		t.Fatalf("RevokeAPIKey: %v", err)
	}
	resp, err := f.get(t, "/v1/models", plain)
	if err != nil {
		t.Fatalf("revoked: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked key: status = %d, want 401", resp.StatusCode)
	}
}

// TestModelsListHidesDisabledProviders keeps /v1/models to providers that are
// switched on: disabling hides every alias, re-enabling brings them back.
func TestModelsListHidesDisabledProviders(t *testing.T) {
	f := newFixture(t)
	f.addModel(t, "openrouter/deepseek", true)
	p := f.provider(t)
	if err := f.db.SetProviderEnabled(p.ID, false); err != nil {
		t.Fatalf("SetProviderEnabled: %v", err)
	}

	ids := func() []string {
		resp, err := f.get(t, "/v1/models", f.key)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		defer resp.Body.Close()
		var body struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if err := json.UnmarshalRead(resp.Body, &body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		var out []string
		for _, m := range body.Data {
			out = append(out, m.ID)
		}
		return out
	}
	if got := ids(); len(got) != 0 {
		t.Fatalf("models = %v, want none while the provider is disabled", got)
	}
	if err := f.db.SetProviderEnabled(p.ID, true); err != nil {
		t.Fatalf("SetProviderEnabled: %v", err)
	}
	if got := ids(); len(got) != 1 || got[0] != "openrouter/deepseek" {
		t.Fatalf("models = %v, want only openrouter/deepseek after re-enable", got)
	}
}

func TestModelsListsEnabledAliases(t *testing.T) {
	f := newFixture(t)
	f.addModel(t, "openrouter/deepseek", true)
	f.addModel(t, "openrouter/hidden", false)

	resp, err := f.get(t, "/v1/models", f.key)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("Content-Type = %q", ct)
	}

	var body struct {
		Object string `json:"object"`
		Data   []struct {
			ID     string `json:"id"`
			Object string `json:"object"`
		} `json:"data"`
	}
	if err := json.UnmarshalRead(resp.Body, &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Object != "list" {
		t.Fatalf("object = %q, want list", body.Object)
	}
	if len(body.Data) != 1 || body.Data[0].ID != "openrouter/deepseek" || body.Data[0].Object != "model" {
		t.Fatalf("data = %+v, want only openrouter/deepseek", body.Data)
	}
}

// TestModelsReportContextLength covers the context_length field clients use to
// size their context window; a model without one falls back to the client's own
// default, which is why a 1M-token model appeared as 128k.
func TestModelsReportContextLength(t *testing.T) {
	f := newFixture(t)
	known := f.addModel(t, "openrouter/big", true)
	if err := f.db.SetModelLimits(known.ID, 1_048_576, 32768); err != nil {
		t.Fatalf("SetModelLimits: %v", err)
	}
	f.addModel(t, "openrouter/unknown", true)

	resp, err := f.get(t, "/v1/models", f.key)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()

	var body struct {
		Data []struct {
			ID            string `json:"id"`
			ContextLength *int   `json:"context_length"`
			MaxTokens     *int   `json:"max_tokens"`
		} `json:"data"`
	}
	if err := json.UnmarshalRead(resp.Body, &body); err != nil {
		t.Fatalf("decode: %v", err)
	}

	got := map[string]*int{}
	maxTokens := map[string]*int{}
	for _, m := range body.Data {
		got[m.ID] = m.ContextLength
		maxTokens[m.ID] = m.MaxTokens
	}
	if n := got["openrouter/big"]; n == nil || *n != 1_048_576 {
		t.Fatalf("openrouter/big context_length = %v, want 1048576", n)
	}
	if n := maxTokens["openrouter/big"]; n == nil || *n != 32768 {
		t.Fatalf("openrouter/big max_tokens = %v, want 32768", n)
	}
	if n := got["openrouter/unknown"]; n != nil {
		t.Fatalf("openrouter/unknown context_length = %d, want the field omitted", *n)
	}
	if n := maxTokens["openrouter/unknown"]; n != nil {
		t.Fatalf("openrouter/unknown max_tokens = %d, want the field omitted", *n)
	}
}

// TestModelsPublishReasoning covers the reasoning fields a harness reads to
// decide whether to offer a thinking level, and which efforts the upstream
// takes: an effort list with no names is useless, and a false must not be sent.
func TestModelsPublishReasoning(t *testing.T) {
	f := newFixture(t)
	reasoner := f.addModel(t, "openrouter/reasoner", true)
	if err := f.db.SetModelReasoning(reasoner.ID, true, []string{"low", "high"}); err != nil {
		t.Fatalf("SetModelReasoning: %v", err)
	}
	f.addModel(t, "openrouter/plain", true)
	// models.dev's most common shape: a toggle-only reasoner, true with no
	// effort names. The two fields are independent, so the flag travels alone.
	toggle := f.addModel(t, "openrouter/toggle", true)
	if err := f.db.SetModelReasoning(toggle.ID, true, nil); err != nil {
		t.Fatalf("SetModelReasoning: %v", err)
	}

	resp, err := f.get(t, "/v1/models", f.key)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()

	var body struct {
		Data []struct {
			ID               string   `json:"id"`
			Reasoning        *bool    `json:"reasoning"`
			ReasoningEfforts []string `json:"reasoning_efforts"`
		} `json:"data"`
	}
	if err := json.UnmarshalRead(resp.Body, &body); err != nil {
		t.Fatalf("decode: %v", err)
	}

	got := map[string]struct {
		reasoning *bool
		efforts   []string
	}{}
	for _, m := range body.Data {
		got[m.ID] = struct {
			reasoning *bool
			efforts   []string
		}{m.Reasoning, m.ReasoningEfforts}
	}
	if r := got["openrouter/reasoner"]; r.reasoning == nil || !*r.reasoning {
		t.Fatalf("reasoner reasoning = %v, want true", r.reasoning)
	}
	if e := got["openrouter/reasoner"].efforts; !slices.Equal(e, []string{"low", "high"}) {
		t.Fatalf("reasoner efforts = %v, want [low high]", e)
	}
	if p := got["openrouter/plain"]; p.reasoning != nil || len(p.efforts) != 0 {
		t.Fatalf("plain = %+v, want both fields omitted", p)
	}
	if r := got["openrouter/toggle"]; r.reasoning == nil || !*r.reasoning {
		t.Fatalf("toggle reasoning = %v, want true", r.reasoning)
	}
	if e := got["openrouter/toggle"].efforts; len(e) != 0 {
		t.Fatalf("toggle efforts = %v, want the field omitted", e)
	}
}

// TestModelsListHonoursUserGrant keeps /v1/models to what the key owner may
// actually call.
func TestModelsListHonoursUserGrant(t *testing.T) {
	f := newFixture(t)
	f.addModel(t, "openrouter/allowed", true)
	f.addModel(t, "openrouter/hidden", true)
	alice, err := f.db.UserByUsername("alice")
	if err != nil {
		t.Fatalf("UserByUsername: %v", err)
	}
	if err := f.db.SetUserAllowedModels(alice.ID, []string{"openrouter/allowed"}); err != nil {
		t.Fatalf("SetUserAllowedModels: %v", err)
	}

	resp, err := f.get(t, "/v1/models", f.key)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()

	var body struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.UnmarshalRead(resp.Body, &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(body.Data) != 1 || body.Data[0].ID != "openrouter/allowed" {
		t.Fatalf("data = %+v, want only openrouter/allowed", body.Data)
	}
}

// TestModelsListEmptyGrantHidesEverything covers the "no models" setting, which
// must not read as "unrestricted".
func TestModelsListEmptyGrantHidesEverything(t *testing.T) {
	f := newFixture(t)
	f.addModel(t, "openrouter/any", true)
	alice, err := f.db.UserByUsername("alice")
	if err != nil {
		t.Fatalf("UserByUsername: %v", err)
	}
	if err := f.db.SetUserAllowedModels(alice.ID, []string{}); err != nil {
		t.Fatalf("SetUserAllowedModels: %v", err)
	}

	resp, err := f.get(t, "/v1/models", f.key)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()

	var body struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.UnmarshalRead(resp.Body, &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(body.Data) != 0 {
		t.Fatalf("data = %+v, want none", body.Data)
	}
}

// TestAuthFailGuard pins the invalid-key allowance: 30 failures from one IP
// block further attempts, other IPs are unaffected.
func TestAuthFailGuard(t *testing.T) {
	p := &Proxy{}
	if p.authBlocked("203.0.113.1") {
		t.Fatal("fresh IP blocked")
	}
	for range authFailLimit {
		p.recordAuthFail("203.0.113.1")
	}
	if !p.authBlocked("203.0.113.1") {
		t.Fatal("IP at the limit not blocked")
	}
	if p.authBlocked("203.0.113.2") {
		t.Fatal("unrelated IP blocked by another IP's failures")
	}
}

// TestAuthFailGuardIsBounded pins the map cap: spraying distinct source IPs
// must not grow authFails without bound.
func TestAuthFailGuardIsBounded(t *testing.T) {
	p := &Proxy{}
	for i := range authFailMaxKeys + 1000 {
		p.recordAuthFail("10.0." + strconv.Itoa(i/256) + "." + strconv.Itoa(i%256))
	}
	p.authMu.Lock()
	n := len(p.authFails)
	p.authMu.Unlock()
	if n > authFailMaxKeys {
		t.Fatalf("authFails grew to %d entries, want <= %d", n, authFailMaxKeys)
	}
}

// TestAuthThrottleDoesNotBlockValidKey pins the ordering: once an IP has
// burned its invalid-key allowance, bogus keys get 429 but a valid key from
// the same IP still works (a shared/NAT/proxied source address must not let
// an attacker disable the API for everyone else).
func TestAuthThrottleDoesNotBlockValidKey(t *testing.T) {
	f := newFixture(t)
	for range authFailLimit {
		resp, err := f.get(t, "/v1/models", "goro-bogus")
		if err != nil {
			t.Fatalf("bogus key request: %v", err)
		}
		resp.Body.Close()
	}
	resp, err := f.get(t, "/v1/models", "goro-bogus")
	if err != nil {
		t.Fatalf("bogus key request at limit: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("bogus key at limit: status = %d, want 429", resp.StatusCode)
	}
	resp, err = f.get(t, "/v1/models", f.key)
	if err != nil {
		t.Fatalf("valid key request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("valid key from throttled IP: status = %d, want 200", resp.StatusCode)
	}
}

// TestProxyRefusesPrivateProviderAddress pins the SSRF wiring end to end: a
// provider whose base URL is a private literal must fail closed (502) through
// the handler, with the netguard dialer doing the refusing — deleting the
// DialContext wiring in New would turn this into a dial timeout instead.
func TestProxyRefusesPrivateProviderAddress(t *testing.T) {
	f := newFixture(t)
	sealed, err := f.p.cipher.Seal([]byte("sk-test"))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	p, err := f.db.CreateProvider(storage.Provider{
		Name: "Private", Slug: "private", BaseURL: "http://10.0.0.1:9/v1",
		Kind: "openai", APIKeyEnc: sealed,
	})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}
	if _, err := f.db.CreateModel(p.ID, "some-model", "priv/model", nil); err != nil {
		t.Fatalf("CreateModel: %v", err)
	}

	resp, err := f.postAs(t, "/v1/chat/completions", `{"model":"priv/model","messages":[]}`, f.key)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("private provider status = %d, want 502 (fail closed)", resp.StatusCode)
	}
}
