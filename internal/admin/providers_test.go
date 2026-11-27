package admin

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// catalogServer fakes an OpenRouter-shaped upstream: /models plus per-model
// endpoints with prices and throughput.
func catalogServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/models":
			_, _ = io.WriteString(w, `{"data":[
				{"id":"deepseek/deepseek-chat","context_length":163840,
				 "pricing":{"prompt":"0.000000256","completion":"0.000000712","input_cache_read":"0.0000000256"}}
			]}`)
		case strings.HasPrefix(r.URL.Path, "/models/") && strings.HasSuffix(r.URL.Path, "/endpoints"):
			_, _ = io.WriteString(w, `{"data":{"endpoints":[
				{"provider_name":"DeepInfra","tag":"deepinfra/fp4","context_length":163840,
				 "pricing":{"prompt":"0.000000256","completion":"0.000000712"},"throughput_last_30m":42.5},
				{"provider_name":"StreamLake","tag":"streamlake","context_length":128000,
				 "pricing":{"prompt":"0.0000002574","completion":"0.0000010287"},"throughput_last_30m":null}
			]}}`)
		default:
			t.Errorf("unexpected catalog path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// setupProviders logs in as admin and points the catalog at the fake upstream.
func setupProviders(t *testing.T, f *fixture) (*http.Cookie, string) {
	t.Helper()
	if err := f.admin.BootstrapAdmin("pw"); err != nil {
		t.Fatalf("BootstrapAdmin: %v", err)
	}
	session := f.login(t, "admin", "pw")
	return session, f.csrfFromGET(t, "/admin/providers", session)
}

func TestCreateProviderEncryptsKey(t *testing.T) {
	f := newFixture(t)
	upstream := catalogServer(t)
	f.admin.openRouterBase = upstream.URL
	session, token := setupProviders(t, f)

	resp := f.post(t, "/admin/providers", url.Values{
		"csrf_token": {token},
		"name":       {"OpenRouter"},
		"slug":       {"openrouter"},
		"base_url":   {upstream.URL},
		"kind":       {"openrouter"},
		"api_key":    {"sk-or-secret"},
	}, session)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303; body %s", resp.StatusCode, f.body(t, resp))
	}

	providers, err := f.db.ListProviders()
	if err != nil || len(providers) != 1 {
		t.Fatalf("providers = %v, %v", providers, err)
	}
	p := providers[0]
	if string(p.APIKeyEnc) == "sk-or-secret" || strings.Contains(string(p.APIKeyEnc), "sk-or-secret") {
		t.Fatal("provider key stored in plaintext")
	}
	plaintext, err := f.admin.cipher.Open(p.APIKeyEnc)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if string(plaintext) != "sk-or-secret" {
		t.Fatalf("decrypted key = %q", plaintext)
	}
	if p.Kind != "openrouter" || p.Slug != "openrouter" {
		t.Fatalf("provider = %+v", p)
	}
}

func TestCreateProviderValidation(t *testing.T) {
	f := newFixture(t)
	upstream := catalogServer(t)
	session, token := setupProviders(t, f)

	for name, form := range map[string]url.Values{
		"missing name": {"slug": {"x"}, "base_url": {upstream.URL}, "kind": {"openai"}, "api_key": {"k"}},
		"missing slug": {"name": {"X"}, "base_url": {upstream.URL}, "kind": {"openai"}, "api_key": {"k"}},
		"bad kind":     {"name": {"X"}, "slug": {"x"}, "base_url": {upstream.URL}, "kind": {"nope"}, "api_key": {"k"}},
		"bad base url": {"name": {"X"}, "slug": {"x"}, "base_url": {"not a url"}, "kind": {"openai"}, "api_key": {"k"}},
		"missing key":  {"name": {"X"}, "slug": {"x"}, "base_url": {upstream.URL}, "kind": {"openai"}},
	} {
		form.Set("csrf_token", token)
		resp := f.post(t, "/admin/providers", form, session)
		body := f.body(t, resp)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s: status = %d, want 400; body %s", name, resp.StatusCode, body)
		}
	}
	if providers, _ := f.db.ListProviders(); len(providers) != 0 {
		t.Fatalf("providers = %v, want none", providers)
	}
}

func TestModelsPageShowsCatalogAndEndpoints(t *testing.T) {
	f := newFixture(t)
	upstream := catalogServer(t)
	f.admin.openRouterBase = upstream.URL
	session, token := setupProviders(t, f)

	resp := f.post(t, "/admin/providers", url.Values{
		"csrf_token": {token}, "name": {"OpenRouter"}, "slug": {"openrouter"},
		"base_url": {upstream.URL}, "kind": {"openrouter"}, "api_key": {"sk"},
	}, session)
	resp.Body.Close()

	providers, _ := f.db.ListProviders()
	id := itoa(providers[0].ID)

	page := f.body(t, f.get(t, "/admin/providers/"+id+"/models", session))
	if !strings.Contains(page, "deepseek/deepseek-chat") {
		t.Fatalf("models page lacks the upstream model: %s", page)
	}
	// Pricing is shown per million tokens.
	if !strings.Contains(page, "0.256") || !strings.Contains(page, "0.712") {
		t.Fatalf("models page lacks pricing: %s", page)
	}
	if !strings.Contains(page, "163840") {
		t.Fatalf("models page lacks context length: %s", page)
	}
	// The alias input is pre-filled with the provider slug.
	if !strings.Contains(page, `value="openrouter/deepseek-chat"`) {
		t.Fatalf("alias not pre-filled from slug + model tail: %s", page)
	}

	// The OpenRouter provider picker lists upstream providers, prices and TPS.
	picker := f.body(t, f.get(t, "/admin/providers/"+id+"/models?ep=deepseek/deepseek-chat", session))
	for _, want := range []string{"deepinfra", "DeepInfra", "streamlake", "42.5"} {
		if !strings.Contains(picker, want) {
			t.Fatalf("endpoint picker lacks %q: %s", want, picker)
		}
	}
}

func TestCreateModelSavesAliasAndPrices(t *testing.T) {
	f := newFixture(t)
	upstream := catalogServer(t)
	f.admin.openRouterBase = upstream.URL
	session, token := setupProviders(t, f)

	resp := f.post(t, "/admin/providers", url.Values{
		"csrf_token": {token}, "name": {"OpenRouter"}, "slug": {"openrouter"},
		"base_url": {upstream.URL}, "kind": {"openrouter"}, "api_key": {"sk"},
	}, session)
	resp.Body.Close()
	providers, _ := f.db.ListProviders()
	id := itoa(providers[0].ID)

	resp2 := f.post(t, "/admin/providers/"+id+"/models", url.Values{
		"csrf_token":  {token},
		"upstream_id": {"deepseek/deepseek-chat"},
		"alias":       {"openrouter/deepseek"},
		"allowlist":   {"deepinfra", "streamlake"},
	}, session)
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303; body %s", resp2.StatusCode, f.body(t, resp2))
	}

	m, err := f.db.ModelByAlias("openrouter/deepseek")
	if err != nil {
		t.Fatalf("ModelByAlias: %v", err)
	}
	if m.UpstreamID != "deepseek/deepseek-chat" || !m.Enabled {
		t.Fatalf("model = %+v", m)
	}
	if len(m.Allowlist) != 2 || m.Allowlist[0] != "deepinfra" {
		t.Fatalf("allowlist = %v", m.Allowlist)
	}

	prices, err := f.db.PricesAt(m.ID, time.Now().UTC())
	if err != nil {
		t.Fatalf("PricesAt: %v", err)
	}
	if prices.Prompt != 0.000000256 || prices.Completion != 0.000000712 {
		t.Fatalf("prices = %+v, want the catalog snapshot", prices)
	}

	// A duplicate alias is rejected.
	resp3 := f.post(t, "/admin/providers/"+id+"/models", url.Values{
		"csrf_token":  {token},
		"upstream_id": {"deepseek/deepseek-chat"},
		"alias":       {"openrouter/deepseek"},
	}, session)
	defer resp3.Body.Close()
	if resp3.StatusCode != http.StatusBadRequest {
		t.Fatalf("duplicate alias status = %d, want 400", resp3.StatusCode)
	}
}

func TestToggleAndDeleteModel(t *testing.T) {
	f := newFixture(t)
	upstream := catalogServer(t)
	f.admin.openRouterBase = upstream.URL
	session, token := setupProviders(t, f)

	resp := f.post(t, "/admin/providers", url.Values{
		"csrf_token": {token}, "name": {"OpenRouter"}, "slug": {"openrouter"},
		"base_url": {upstream.URL}, "kind": {"openrouter"}, "api_key": {"sk"},
	}, session)
	resp.Body.Close()
	providers, _ := f.db.ListProviders()
	p := providers[0]

	m, err := f.db.CreateModel(p.ID, "deepseek/deepseek-chat", "openrouter/deepseek", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}

	toggle := f.post(t, "/admin/models/"+itoa(m.ID)+"/toggle", url.Values{"csrf_token": {token}}, session)
	toggle.Body.Close()
	if toggle.StatusCode != http.StatusSeeOther {
		t.Fatalf("toggle status = %d, want 303", toggle.StatusCode)
	}
	if got, _ := f.db.ModelByAlias("openrouter/deepseek"); got.Enabled {
		t.Fatal("toggle did not disable the model")
	}

	del := f.post(t, "/admin/models/"+itoa(m.ID)+"/delete", url.Values{"csrf_token": {token}}, session)
	del.Body.Close()
	if del.StatusCode != http.StatusSeeOther {
		t.Fatalf("delete status = %d, want 303", del.StatusCode)
	}
	if _, err := f.db.ModelByAlias("openrouter/deepseek"); err == nil {
		t.Fatal("model still exists after delete")
	}
}

func TestProviderRoutesRejectRegularUsers(t *testing.T) {
	f := newFixture(t)
	upstream := catalogServer(t)
	f.admin.openRouterBase = upstream.URL
	if err := f.admin.BootstrapAdmin("pw"); err != nil {
		t.Fatalf("BootstrapAdmin: %v", err)
	}
	session, token := setupProviders(t, f)

	resp := f.post(t, "/admin/providers", url.Values{
		"csrf_token": {token}, "name": {"OpenRouter"}, "slug": {"openrouter"},
		"base_url": {upstream.URL}, "kind": {"openrouter"}, "api_key": {"sk"},
	}, session)
	resp.Body.Close()
	providers, _ := f.db.ListProviders()
	p := providers[0]
	m, err := f.db.CreateModel(p.ID, "deepseek/deepseek-chat", "openrouter/deepseek", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}

	f.addUser(t, "bob", "pw", "user")
	bobSession := f.login(t, "bob", "pw")
	bobToken := f.csrfFromGET(t, "/", bobSession)

	gets := []string{
		"/admin/providers",
		"/admin/providers/" + itoa(p.ID) + "/models",
	}
	for _, path := range gets {
		resp := f.get(t, path, bobSession)
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("GET %s as user: status = %d, want 403", path, resp.StatusCode)
		}
	}

	posts := map[string]url.Values{
		"/admin/providers":                           {"csrf_token": {bobToken}, "name": {"X"}, "slug": {"x"}, "base_url": {upstream.URL}, "kind": {"openai"}, "api_key": {"k"}},
		"/admin/providers/" + itoa(p.ID) + "/delete": {"csrf_token": {bobToken}},
		"/admin/providers/" + itoa(p.ID) + "/models": {"csrf_token": {bobToken}, "upstream_id": {"m"}, "alias": {"x/y"}},
		"/admin/models/" + itoa(m.ID) + "/toggle":    {"csrf_token": {bobToken}},
		"/admin/models/" + itoa(m.ID) + "/delete":    {"csrf_token": {bobToken}},
	}
	for path, form := range posts {
		resp := f.post(t, path, form, bobSession)
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("POST %s as user: status = %d, want 403", path, resp.StatusCode)
		}
	}
	if _, err := f.db.ModelByAlias("openrouter/deepseek"); err != nil {
		t.Fatalf("regular user deleted the model: %v", err)
	}
	if providers, _ := f.db.ListProviders(); len(providers) != 1 {
		t.Fatalf("providers = %d, want 1 (regular user must not add or delete)", len(providers))
	}
}
