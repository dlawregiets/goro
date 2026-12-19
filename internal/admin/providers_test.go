package admin

import (
	"context"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dlawregiets/goro/internal/catalog"
	"github.com/dlawregiets/goro/internal/storage"
)

// storagePrices builds a price snapshot with only the prompt price set.
func storagePrices(prompt float64) storage.Prices {
	return storage.Prices{Prompt: prompt, Known: true}
}

// devSnapshot is a models.dev api.json fixture: the two providers goro can
// proxy, one on a native SDK that the snapshot filters out, and two the Task-1
// filter lets through but the provider form cannot store (a relative api base
// URL and an id with a space).
const devSnapshot = `{
  "openrouter": {"id":"openrouter","name":"OpenRouter","api":"https://openrouter.ai/api/v1",
    "npm":"@openrouter/ai-sdk-provider",
    "models":{
      "z-ai/glm-4.6":{"id":"z-ai/glm-4.6","reasoning":true,"temperature":true,
        "reasoning_options":[{"type":"effort","values":["low","medium","high"]}],
        "limit":{"context":200000,"output":131072},
        "cost":{"input":0.6,"output":2.2}},
      "z-ai/glm-4.5":{"id":"z-ai/glm-4.5","reasoning":true,"temperature":false,
        "reasoning_options":[{"type":"toggle"}],
        "limit":{"context":100000,"output":65536},
        "cost":{"input":0.3,"output":1.1}}
    }},
  "deepseek": {"id":"deepseek","name":"DeepSeek","api":"https://api.deepseek.com/",
    "npm":"@ai-sdk/openai-compatible",
    "models":{
      "deepseek-chat":{"id":"deepseek-chat","limit":{"context":128000,"output":8192},
        "cost":{"input":0.28,"output":0.42}}
    }},
  "native": {"id":"native","name":"Native","api":"https://example.test/v1",
    "npm":"@ai-sdk/anthropic",
    "models":{"claude":{"id":"claude","limit":{"context":1000,"output":100}}}},
  "spaced": {"id":"bad slug","name":"Bad Slug","api":"https://example.test/v1",
    "npm":"@ai-sdk/openai-compatible","models":{}},
  "relapi": {"id":"relapi","name":"Rel API","api":"api.rel.test",
    "npm":"@ai-sdk/openai-compatible","models":{}}
}`

// devServer fakes both upstreams the admin reads: the models.dev snapshot at
// /api.json and OpenRouter-shaped per-model endpoints with prices and
// throughput.
func devServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api.json":
			_, _ = io.WriteString(w, devSnapshot)
		case r.URL.Path == "/models":
			_, _ = io.WriteString(w, `{"data":[{"id":"own/model","context_length":4096,
				"pricing":{"prompt":"0.000001","completion":"0.000002"}}]}`)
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

// setupProviders logs in as admin and points both catalogs at the fake
// upstream: the OpenRouter API base and the models.dev snapshot, which is
// loaded synchronously so the picker never races its background refresh.
func setupProviders(t *testing.T, f *fixture, upstream *httptest.Server) (*http.Cookie, string) {
	t.Helper()
	f.bootstrapAdmin(t, "pw-long-enough")
	f.admin.openRouterBase = upstream.URL
	f.admin.dev = catalog.NewDevSource(upstream.URL + "/api.json")
	if err := f.admin.dev.Refresh(t.Context()); err != nil {
		t.Fatalf("load the fake models.dev snapshot: %v", err)
	}
	session := f.login(t, "admin", "pw-long-enough")
	return session, f.csrfFromGET(t, "/admin/providers", session)
}

func TestCreateProviderEncryptsKey(t *testing.T) {
	f := newFixture(t)
	upstream := devServer(t)
	session, token := setupProviders(t, f, upstream)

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

// TestCreateProviderFromModelsDev covers the picker path: name, slug, base URL
// and kind all come from the snapshot, and the link is recorded.
func TestCreateProviderFromModelsDev(t *testing.T) {
	f := newFixture(t)
	upstream := devServer(t)
	session, token := setupProviders(t, f, upstream)

	resp := f.post(t, "/admin/providers", url.Values{
		"csrf_token": {token}, "dev_id": {"deepseek"}, "api_key": {"sk-ds"},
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
	if p.Name != "DeepSeek" || p.Slug != "deepseek" || p.BaseURL != "https://api.deepseek.com" ||
		p.Kind != "openai" || p.DevID != "deepseek" {
		t.Fatalf("provider = %+v, want the DeepSeek entry of the snapshot", p)
	}
	if strings.Contains(string(p.APIKeyEnc), "sk-ds") {
		t.Fatal("provider key stored in plaintext")
	}
	plaintext, err := f.admin.cipher.Open(p.APIKeyEnc)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if string(plaintext) != "sk-ds" {
		t.Fatalf("decrypted key = %q", plaintext)
	}
}

// TestCreateProviderFromModelsDevRejectsUnknownAndDuplicate covers a picker id
// that is not in the snapshot, the whitespace the browser may post, and the
// slug collision a second picker create hits.
func TestCreateProviderFromModelsDevRejectsUnknownAndDuplicate(t *testing.T) {
	f := newFixture(t)
	upstream := devServer(t)
	session, token := setupProviders(t, f, upstream)

	resp := f.post(t, "/admin/providers", url.Values{
		"csrf_token": {token}, "dev_id": {"missing"}, "api_key": {"sk"},
	}, session)
	body := f.body(t, resp)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "Unknown models.dev provider.") {
		t.Fatalf("unknown dev_id: status = %d, body %s", resp.StatusCode, body)
	}
	if providers, _ := f.db.ListProviders(); len(providers) != 0 {
		t.Fatalf("providers = %v, want none", providers)
	}

	resp = f.post(t, "/admin/providers", url.Values{
		"csrf_token": {token}, "dev_id": {" deepseek "}, "api_key": {"sk"},
	}, session)
	body = f.body(t, resp)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("padded dev_id: status = %d, want 303; body %s", resp.StatusCode, body)
	}
	if providers, _ := f.db.ListProviders(); len(providers) != 1 || providers[0].DevID != "deepseek" {
		t.Fatalf("providers = %v, want the trimmed deepseek row", providers)
	}

	resp = f.post(t, "/admin/providers", url.Values{
		"csrf_token": {token}, "dev_id": {"deepseek"}, "api_key": {"sk"},
	}, session)
	body = f.body(t, resp)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "That slug is already in use.") {
		t.Fatalf("duplicate dev_id: status = %d, body %s", resp.StatusCode, body)
	}
}

// TestProvidersPageOffersModelsDevPicker covers the picker's markup: a datalist
// of the providers goro can proxy, labelled with the destination the sealed key
// would be sent to, without the ones the snapshot filters out. The datalist is
// what completes the field without JavaScript; the page script adds the
// type-ahead list on top, and TestProvidersPickerScript covers what it does.
func TestProvidersPageOffersModelsDevPicker(t *testing.T) {
	f := newFixture(t)
	upstream := devServer(t)
	session, _ := setupProviders(t, f, upstream)

	page := f.body(t, f.get(t, "/admin/providers", session))
	for _, want := range []string{
		`name="dev_id"`,
		`list="devproviders"`,
		`id="dev-providers"`,
		`<option value="deepseek">DeepSeek · https://api.deepseek.com/</option>`,
		`<option value="openrouter">OpenRouter · https://openrouter.ai/api/v1</option>`,
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("providers page lacks %q: %s", want, page)
		}
	}
	if strings.Contains(page, `value="native"`) {
		t.Fatalf("picker offers a provider on a native SDK: %s", page)
	}
}

// TestProvidersPickerScript runs the picker script against a DOM stub in node:
// the filter, pick, Enter, keyboard and hover paths have no other harness.
func TestProvidersPickerScript(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("node is not installed, so the picker script is not run: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, node, "picker_script_test.mjs").CombinedOutput()
	if err != nil {
		t.Fatalf("picker script: %v\n%s", err, out)
	}
}

// TestCreateProviderFromModelsDevRejectsUnusableEntry covers the snapshot
// entries that pass the Task-1 filter but not the provider form's validation.
func TestCreateProviderFromModelsDevRejectsUnusableEntry(t *testing.T) {
	f := newFixture(t)
	upstream := devServer(t)
	session, token := setupProviders(t, f, upstream)

	for devID, reason := range map[string]string{
		"bad slug": "The slug cannot contain spaces or slashes.",
		"relapi":   "The base URL must be absolute",
	} {
		resp := f.post(t, "/admin/providers", url.Values{
			"csrf_token": {token}, "dev_id": {devID}, "api_key": {"sk"},
		}, session)
		body := f.body(t, resp)
		if resp.StatusCode != http.StatusBadRequest ||
			!strings.Contains(body, "That models.dev entry cannot be used. "+reason) {
			t.Fatalf("dev_id %q: status = %d, body %s", devID, resp.StatusCode, body)
		}
	}
	if providers, _ := f.db.ListProviders(); len(providers) != 0 {
		t.Fatalf("providers = %v, want none", providers)
	}
}

func TestCreateProviderValidation(t *testing.T) {
	f := newFixture(t)
	upstream := devServer(t)
	session, token := setupProviders(t, f, upstream)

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
	upstream := devServer(t)
	session, token := setupProviders(t, f, upstream)

	resp := f.post(t, "/admin/providers", url.Values{
		"csrf_token": {token}, "dev_id": {"openrouter"}, "api_key": {"sk"},
	}, session)
	resp.Body.Close()

	providers, _ := f.db.ListProviders()
	id := itoa(providers[0].ID)

	page := f.body(t, f.get(t, "/admin/providers/"+id+"/models", session))
	for _, want := range []string{
		"z-ai/glm-4.6",
		"0.6", "2.2", // pricing per million tokens
		"200000", "131072", // context and output cap
		"reasoning (low, medium, high)",
		"<span>Reasoning</span>reasoning</div>", // a toggle-only model still says it reasons
		"<span>Temperature</span>supported</div>",
		"<span>Temperature</span>not supported</div>",
		`value="openrouter/glm-4.6"`,
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("models page lacks %q: %s", want, page)
		}
	}
	if strings.Contains(page, "Cannot reach the provider's model list") {
		t.Fatalf("models page still blames the provider's API: %s", page)
	}

	// The OpenRouter provider picker lists upstream providers, prices and TPS.
	picker := f.body(t, f.get(t, "/admin/providers/"+id+"/models?ep=z-ai/glm-4.6", session))
	for _, want := range []string{"deepinfra", "DeepInfra", "streamlake", "42.5"} {
		if !strings.Contains(picker, want) {
			t.Fatalf("endpoint picker lacks %q: %s", want, picker)
		}
	}
}

func TestCreateModelSavesAliasAndPrices(t *testing.T) {
	f := newFixture(t)
	upstream := devServer(t)
	session, token := setupProviders(t, f, upstream)

	resp := f.post(t, "/admin/providers", url.Values{
		"csrf_token": {token}, "dev_id": {"openrouter"}, "api_key": {"sk"},
	}, session)
	resp.Body.Close()
	providers, _ := f.db.ListProviders()
	id := itoa(providers[0].ID)

	resp2 := f.post(t, "/admin/providers/"+id+"/models", url.Values{
		"csrf_token":  {token},
		"upstream_id": {"z-ai/glm-4.6"},
		"alias":       {"openrouter/glm-4.6"},
		"allowlist":   {"deepinfra", "streamlake"},
	}, session)
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303; body %s", resp2.StatusCode, f.body(t, resp2))
	}

	m, err := f.db.ModelByAlias("openrouter/glm-4.6")
	if err != nil {
		t.Fatalf("ModelByAlias: %v", err)
	}
	if m.UpstreamID != "z-ai/glm-4.6" || !m.Enabled {
		t.Fatalf("model = %+v", m)
	}
	if len(m.Allowlist) != 2 || m.Allowlist[0] != "deepinfra" {
		t.Fatalf("allowlist = %v", m.Allowlist)
	}

	prices, err := f.db.PricesAt(m.ID, time.Now().UTC())
	if err != nil {
		t.Fatalf("PricesAt: %v", err)
	}
	if prices.Prompt != 0.6/1e6 || prices.Completion != 2.2/1e6 {
		t.Fatalf("prices = %+v, want the snapshot's per-token prices", prices)
	}
	if m.ContextLength != 200000 || m.MaxOutputTokens != 131072 {
		t.Fatalf("limits = %d/%d, want 200000/131072 from the snapshot", m.ContextLength, m.MaxOutputTokens)
	}
	if !m.Reasoning || len(m.ReasoningEffort) != 3 ||
		m.ReasoningEffort[0] != "low" || m.ReasoningEffort[1] != "medium" || m.ReasoningEffort[2] != "high" {
		t.Fatalf("reasoning = %v, effort = %v", m.Reasoning, m.ReasoningEffort)
	}

	// Re-rendering the page refreshes limits and reasoning from the snapshot.
	if err := f.db.SetModelLimits(m.ID, 0, 0); err != nil {
		t.Fatalf("SetModelLimits: %v", err)
	}
	if err := f.db.SetModelReasoning(m.ID, false, nil); err != nil {
		t.Fatalf("SetModelReasoning: %v", err)
	}
	f.body(t, f.get(t, "/admin/providers/"+id+"/models", session))
	if m, err = f.db.ModelByAlias("openrouter/glm-4.6"); err != nil {
		t.Fatalf("ModelByAlias: %v", err)
	}
	if m.ContextLength != 200000 || m.MaxOutputTokens != 131072 {
		t.Fatalf("limits after refresh = %d/%d, want 200000/131072", m.ContextLength, m.MaxOutputTokens)
	}
	if !m.Reasoning || len(m.ReasoningEffort) != 3 {
		t.Fatalf("reasoning after refresh = %v, effort = %v", m.Reasoning, m.ReasoningEffort)
	}

	// A duplicate alias is rejected.
	resp3 := f.post(t, "/admin/providers/"+id+"/models", url.Values{
		"csrf_token":  {token},
		"upstream_id": {"z-ai/glm-4.6"},
		"alias":       {"openrouter/glm-4.6"},
	}, session)
	defer resp3.Body.Close()
	if resp3.StatusCode != http.StatusBadRequest {
		t.Fatalf("duplicate alias status = %d, want 400", resp3.StatusCode)
	}
}

// TestModelsPageExplainsUnlinkedProvider covers providers the snapshot cannot
// describe: one created by the manual form, and one whose dev_id the snapshot
// has since dropped. Both explain the empty list and keep the typed-ID form.
func TestModelsPageExplainsUnlinkedProvider(t *testing.T) {
	f := newFixture(t)
	upstream := devServer(t)
	session, token := setupProviders(t, f, upstream)

	resp := f.post(t, "/admin/providers", url.Values{
		"csrf_token": {token}, "name": {"Own"}, "slug": {"own"},
		"base_url": {upstream.URL}, "kind": {"openai"}, "api_key": {"sk"},
	}, session)
	resp.Body.Close()
	providers, _ := f.db.ListProviders()
	manual := providers[0]

	sealed, err := f.admin.cipher.Seal([]byte("sk"))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	gone, err := f.db.CreateProvider(storage.Provider{
		Name: "Gone", Slug: "gone", BaseURL: upstream.URL, Kind: "openai",
		DevID: "gone", APIKeyEnc: sealed,
	})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}

	// A view never waits on the provider: it starts the fetch and asks for a
	// reload, so the list renders on the next one.
	f.body(t, f.get(t, "/admin/providers/"+itoa(manual.ID)+"/models", session))
	f.waitForManualList(t, manual.ID)
	manualPage := f.body(t, f.get(t, "/admin/providers/"+itoa(manual.ID)+"/models", session))
	for _, want := range []string{"own/model", "4096", "1 / 2 per Mtok", `name="upstream_id"`} {
		if !strings.Contains(manualPage, want) {
			t.Fatalf("manual models page lacks %q: %s", want, manualPage)
		}
	}
	for _, unwanted := range []string{"not linked to models.dev", "Cannot reach the provider's model list", "Cannot decrypt the provider API key"} {
		if strings.Contains(manualPage, unwanted) {
			t.Fatalf("manual models page shows %q: %s", unwanted, manualPage)
		}
	}

	gonePage := f.body(t, f.get(t, "/admin/providers/"+itoa(gone.ID)+"/models", session))
	for _, want := range []string{"not linked to models.dev", "expose an upstream model by its ID", `class="muted">` + notLinkedMsg} {
		if !strings.Contains(gonePage, want) {
			t.Fatalf("models page for %q lacks %q: %s", gone.Slug, want, gonePage)
		}
	}
	for _, unwanted := range []string{"Cannot reach the provider's model list", "Cannot decrypt the provider API key", `class="error">` + notLinkedMsg} {
		if strings.Contains(gonePage, unwanted) {
			t.Fatalf("models page for %q shows %q: %s", gone.Slug, unwanted, gonePage)
		}
	}
}

// TestManualProviderFetchesModelsWithItsKey covers the manual provider path:
// the models page reads the provider's own /models endpoint with the stored
// API key, lists what it returns, and saves the listed prices and limits when
// one is exposed. A bad key shows the error and keeps the typed-ID form.
func TestManualProviderFetchesModelsWithItsKey(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api.json":
			_, _ = io.WriteString(w, devSnapshot)
		case "/models":
			if r.Header.Get("Authorization") != "Bearer sk-right" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"error":{"message":"bad key"}}`)
				return
			}
			_, _ = io.WriteString(w, `{"data":[{"id":"own/model","context_length":4096,
				"pricing":{"prompt":"0.000001","completion":"0.000002"}}]}`)
		default:
			t.Errorf("unexpected catalog path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	f := newFixture(t)
	session, token := setupProviders(t, f, srv)

	for _, form := range []url.Values{
		{"name": {"Own"}, "slug": {"own"}, "base_url": {srv.URL}, "kind": {"openai"}, "api_key": {"sk-right"}},
		{"name": {"Wrong"}, "slug": {"wrong"}, "base_url": {srv.URL}, "kind": {"openai"}, "api_key": {"sk-wrong"}},
	} {
		form.Set("csrf_token", token)
		resp := f.post(t, "/admin/providers", form, session)
		resp.Body.Close()
		if resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("create provider %v: status = %d, want 303", form["slug"], resp.StatusCode)
		}
	}
	providers, _ := f.db.ListProviders()
	bySlug := make(map[string]storage.Provider, len(providers))
	for _, p := range providers {
		bySlug[p.Slug] = p
	}
	own, wrong := bySlug["own"], bySlug["wrong"]

	// A view never waits on the provider, so the first one asks for a reload.
	f.body(t, f.get(t, "/admin/providers/"+itoa(own.ID)+"/models", session))
	f.waitForManualList(t, own.ID)
	page := f.body(t, f.get(t, "/admin/providers/"+itoa(own.ID)+"/models", session))
	for _, want := range []string{"own/model", "4096", "1 / 2 per Mtok", `name="upstream_id"`} {
		if !strings.Contains(page, want) {
			t.Fatalf("manual models page lacks %q: %s", want, page)
		}
	}

	expose := "/admin/providers/" + itoa(own.ID) + "/models"
	resp := f.post(t, expose, url.Values{
		"csrf_token": {token}, "upstream_id": {"own/model"}, "alias": {"own/alias"},
		"reasoning_effort": {"low"},
	}, session)
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("expose status = %d, want 303", resp.StatusCode)
	}
	m, err := f.db.ModelByAlias("own/alias")
	if err != nil {
		t.Fatalf("ModelByAlias: %v", err)
	}
	prices, err := f.db.PricesAt(m.ID, time.Now().UTC())
	if err != nil {
		t.Fatalf("PricesAt: %v", err)
	}
	if prices.Prompt != 1e-6 || prices.Completion != 2e-6 || !prices.Known {
		t.Fatalf("prices = %+v, want the /models snapshot", prices)
	}
	if m.ContextLength != 4096 || !m.Reasoning || len(m.ReasoningEffort) != 1 || m.ReasoningEffort[0] != "low" {
		t.Fatalf("model = %+v, want limits from /models and reasoning from the form", m)
	}

	// The failure shows on the view after the fetch that recorded it.
	f.body(t, f.get(t, "/admin/providers/"+itoa(wrong.ID)+"/models", session))
	f.waitForManualList(t, wrong.ID)
	badPage := f.body(t, f.get(t, "/admin/providers/"+itoa(wrong.ID)+"/models", session))
	for _, want := range []string{"Cannot reach the provider", "401", `name="upstream_id"`} {
		if !strings.Contains(badPage, want) {
			t.Fatalf("failing manual models page lacks %q: %s", want, badPage)
		}
	}
	if strings.Contains(badPage, "No models listed for this provider") {
		t.Fatalf("failing manual models page claims the list is empty: %s", badPage)
	}
}

// TestModelsPageExplainsColdSnapshot covers a first visit before the snapshot
// downloaded: the page asks for a reload and keeps the typed-ID form, instead of
// blaming the API key for the empty list.
func TestModelsPageExplainsColdSnapshot(t *testing.T) {
	f := newFixture(t)
	upstream := devServer(t)
	session, token := setupProviders(t, f, upstream)

	resp := f.post(t, "/admin/providers", url.Values{
		"csrf_token": {token}, "dev_id": {"deepseek"}, "api_key": {"sk"},
	}, session)
	resp.Body.Close()
	providers, _ := f.db.ListProviders()

	// A source that never loaded, as just after a restart.
	f.admin.dev = catalog.NewDevSource("http://127.0.0.1:1/api.json")

	page := f.body(t, f.get(t, "/admin/providers/"+itoa(providers[0].ID)+"/models", session))
	for _, want := range []string{
		notLoadedMsg,
		`class="muted">` + notLoadedMsg,
		`name="upstream_id"`,
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("models page lacks %q: %s", want, page)
		}
	}
	for _, unwanted := range []string{"not linked to models.dev", "Cannot reach the provider's model list", "Cannot decrypt the provider API key", "No models listed for this provider", `class="error">` + notLoadedMsg} {
		if strings.Contains(page, unwanted) {
			t.Fatalf("models page shows %q: %s", unwanted, page)
		}
	}
}

// TestExposeTypedUpstreamID covers the escape hatch: an ID the snapshot lacks
// is accepted unchanged and saves no prices. Both paths reach the miss — a
// provider the snapshot cannot describe, and one linked to a provider whose
// models do not include the typed ID.
func TestExposeTypedUpstreamID(t *testing.T) {
	f := newFixture(t)
	upstream := devServer(t)
	session, token := setupProviders(t, f, upstream)

	for _, form := range []url.Values{
		{"name": {"Own"}, "slug": {"own"}, "base_url": {upstream.URL}, "kind": {"openai"}, "api_key": {"sk"}},
		{"dev_id": {"deepseek"}, "api_key": {"sk"}},
	} {
		form.Set("csrf_token", token)
		resp := f.post(t, "/admin/providers", form, session)
		resp.Body.Close()
		if resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("create provider %v: status = %d, want 303", form, resp.StatusCode)
		}
	}
	providers, _ := f.db.ListProviders()
	if len(providers) != 2 {
		t.Fatalf("providers = %v, want the manual and the linked one", providers)
	}

	for _, p := range providers {
		alias := p.Slug + "/custom"
		resp := f.post(t, "/admin/providers/"+itoa(p.ID)+"/models", url.Values{
			"csrf_token":  {token},
			"upstream_id": {"z-ai/glm-4.6:free"},
			"alias":       {alias},
		}, session)
		body := f.body(t, resp)
		resp.Body.Close()
		if resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("expose for %q: status = %d, want 303; body %s", p.Slug, resp.StatusCode, body)
		}

		m, err := f.db.ModelByAlias(alias)
		if err != nil {
			t.Fatalf("ModelByAlias(%q): %v", alias, err)
		}
		if m.UpstreamID != "z-ai/glm-4.6:free" {
			t.Fatalf("upstream id for %q = %q, want it unchanged", p.Slug, m.UpstreamID)
		}
		prices, err := f.db.PricesAt(m.ID, time.Now().UTC())
		if err != nil {
			t.Fatalf("PricesAt(%q): %v", alias, err)
		}
		if prices != (storage.Prices{}) {
			t.Fatalf("prices for %q = %+v, want unknown for a typed ID", alias, prices)
		}
		if m.Reasoning || m.ReasoningEffort != nil || m.ContextLength != 0 || m.MaxOutputTokens != 0 {
			t.Fatalf("typed ID for %q saved snapshot metadata: %+v", p.Slug, m)
		}
	}
}

func TestToggleProvider(t *testing.T) {
	f := newFixture(t)
	upstream := devServer(t)
	session, token := setupProviders(t, f, upstream)

	resp := f.post(t, "/admin/providers", url.Values{
		"csrf_token": {token}, "name": {"OpenRouter"}, "slug": {"openrouter"},
		"base_url": {upstream.URL}, "kind": {"openrouter"}, "api_key": {"sk"},
	}, session)
	resp.Body.Close()
	providers, _ := f.db.ListProviders()
	p := providers[0]
	if !p.Enabled {
		t.Fatal("new provider is disabled, want enabled")
	}

	toggle := f.post(t, "/admin/providers/"+itoa(p.ID)+"/toggle", url.Values{"csrf_token": {token}}, session)
	toggle.Body.Close()
	if toggle.StatusCode != http.StatusSeeOther {
		t.Fatalf("toggle status = %d, want 303", toggle.StatusCode)
	}
	if got, _ := f.db.ProviderByID(p.ID); got.Enabled {
		t.Fatal("toggle did not disable the provider")
	}

	toggle = f.post(t, "/admin/providers/"+itoa(p.ID)+"/toggle", url.Values{"csrf_token": {token}}, session)
	toggle.Body.Close()
	if toggle.StatusCode != http.StatusSeeOther {
		t.Fatalf("second toggle status = %d, want 303", toggle.StatusCode)
	}
	if got, _ := f.db.ProviderByID(p.ID); !got.Enabled {
		t.Fatal("second toggle did not re-enable the provider")
	}

	unknown := f.post(t, "/admin/providers/999999/toggle", url.Values{"csrf_token": {token}}, session)
	unknown.Body.Close()
	if unknown.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown provider toggle status = %d, want 404", unknown.StatusCode)
	}
}

func TestToggleAndDeleteModel(t *testing.T) {
	f := newFixture(t)
	upstream := devServer(t)
	session, token := setupProviders(t, f, upstream)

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
	upstream := devServer(t)
	f.bootstrapAdmin(t, "pw-long-enough")
	session, token := setupProviders(t, f, upstream)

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

	f.addUser(t, "bob", "pw-long-enough", "user")
	bobSession := f.login(t, "bob", "pw-long-enough")
	bobToken := f.csrfFromGET(t, "/", bobSession)

	gets := []string{
		"/admin/providers",
		"/admin/providers/" + itoa(p.ID),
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
		"/admin/providers/" + itoa(p.ID) + "/toggle": {"csrf_token": {bobToken}},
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

// TestEditProviderRotatesKey proves a provider's key and base URL can change
// without losing its models or price snapshots.
func TestEditProviderRotatesKey(t *testing.T) {
	f := newFixture(t)
	upstream := devServer(t)
	session, token := setupProviders(t, f, upstream)

	resp := f.post(t, "/admin/providers", url.Values{
		"csrf_token": {token}, "name": {"OpenRouter"}, "slug": {"openrouter"},
		"base_url": {upstream.URL}, "kind": {"openrouter"}, "api_key": {"sk-old"},
	}, session)
	resp.Body.Close()
	providers, _ := f.db.ListProviders()
	p := providers[0]

	m, err := f.db.CreateModel(p.ID, "deepseek/deepseek-chat", "openrouter/deepseek", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	if err := f.db.SavePrices(m.ID, storagePrices(0.000001)); err != nil {
		t.Fatalf("SavePrices: %v", err)
	}

	editPage := f.body(t, f.get(t, "/admin/providers/"+itoa(p.ID)+"/edit", session))
	if !strings.Contains(editPage, "OpenRouter") || !strings.Contains(editPage, `action="/admin/providers/`+itoa(p.ID)+`"`) {
		t.Fatalf("edit page is missing the provider form: %s", editPage)
	}

	resp2 := f.post(t, "/admin/providers/"+itoa(p.ID), url.Values{
		"csrf_token": {token}, "name": {"OpenRouter EU"}, "slug": {"openrouter"},
		"base_url": {upstream.URL}, "kind": {"openrouter"}, "api_key": {"sk-new"},
	}, session)
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusSeeOther {
		t.Fatalf("edit status = %d, want 303; body %s", resp2.StatusCode, f.body(t, resp2))
	}

	updated, err := f.db.ProviderByID(p.ID)
	if err != nil {
		t.Fatalf("ProviderByID: %v", err)
	}
	if updated.Name != "OpenRouter EU" {
		t.Fatalf("name = %q, want the edited value", updated.Name)
	}
	plaintext, err := f.admin.cipher.Open(updated.APIKeyEnc)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if string(plaintext) != "sk-new" {
		t.Fatalf("key = %q, want the rotated key", plaintext)
	}

	// Models and prices survive the edit.
	if _, err := f.db.ModelByAlias("openrouter/deepseek"); err != nil {
		t.Fatalf("model lost on edit: %v", err)
	}
	if prices, _ := f.db.PricesAt(m.ID, time.Now().UTC()); prices.Prompt == 0 {
		t.Fatal("price snapshot lost on edit")
	}
}

// TestEditProviderKeepsKeyWhenBlank proves an empty key field leaves the stored
// key untouched.
func TestEditProviderKeepsKeyWhenBlank(t *testing.T) {
	f := newFixture(t)
	upstream := devServer(t)
	session, token := setupProviders(t, f, upstream)

	resp := f.post(t, "/admin/providers", url.Values{
		"csrf_token": {token}, "name": {"Up"}, "slug": {"up"},
		"base_url": {upstream.URL}, "kind": {"openai"}, "api_key": {"sk-keep"},
	}, session)
	resp.Body.Close()
	providers, _ := f.db.ListProviders()
	p := providers[0]

	resp2 := f.post(t, "/admin/providers/"+itoa(p.ID), url.Values{
		"csrf_token": {token}, "name": {"Up 2"}, "slug": {"up"},
		"base_url": {upstream.URL}, "kind": {"openai"}, "api_key": {""},
	}, session)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusSeeOther {
		t.Fatalf("edit status = %d, want 303", resp2.StatusCode)
	}

	updated, _ := f.db.ProviderByID(p.ID)
	plaintext, err := f.admin.cipher.Open(updated.APIKeyEnc)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if string(plaintext) != "sk-keep" {
		t.Fatalf("key = %q, want the original key kept", plaintext)
	}
}

// TestSetModelAllowlistFromUI covers changing an exposed model's provider
// allowlist without deleting the alias.
func TestSetModelAllowlistFromUI(t *testing.T) {
	f := newFixture(t)
	upstream := devServer(t)
	session, token := setupProviders(t, f, upstream)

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

	resp2 := f.post(t, "/admin/models/"+itoa(m.ID)+"/allowlist", url.Values{
		"csrf_token": {token}, "allowlist": {"deepinfra"},
	}, session)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusSeeOther {
		t.Fatalf("allowlist status = %d, want 303", resp2.StatusCode)
	}

	got, err := f.db.ModelByAlias("openrouter/deepseek")
	if err != nil {
		t.Fatalf("ModelByAlias: %v", err)
	}
	if len(got.Allowlist) != 1 || got.Allowlist[0] != "deepinfra" {
		t.Fatalf("allowlist = %v, want [deepinfra]", got.Allowlist)
	}
}

// TestSetModelAllowlistAcceptsCommaSeparated covers the single text field the
// models page renders.
func TestSetModelAllowlistAcceptsCommaSeparated(t *testing.T) {
	f := newFixture(t)
	upstream := devServer(t)
	session, token := setupProviders(t, f, upstream)

	resp := f.post(t, "/admin/providers", url.Values{
		"csrf_token": {token}, "name": {"OpenRouter"}, "slug": {"openrouter"},
		"base_url": {upstream.URL}, "kind": {"openrouter"}, "api_key": {"sk"},
	}, session)
	resp.Body.Close()
	providers, _ := f.db.ListProviders()
	m, err := f.db.CreateModel(providers[0].ID, "deepseek/deepseek-chat", "openrouter/deepseek", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}

	resp2 := f.post(t, "/admin/models/"+itoa(m.ID)+"/allowlist", url.Values{
		"csrf_token": {token}, "allowlist": {" deepinfra, streamlake,"},
	}, session)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303", resp2.StatusCode)
	}

	got, _ := f.db.ModelByAlias("openrouter/deepseek")
	if len(got.Allowlist) != 2 || got.Allowlist[0] != "deepinfra" || got.Allowlist[1] != "streamlake" {
		t.Fatalf("allowlist = %v, want [deepinfra streamlake]", got.Allowlist)
	}
}

// priceySnapshot serves a models.dev snapshot with an overridden prompt price.
// withLimits=false drops the limit block, which a snapshot entry may omit.
func priceySnapshot(t *testing.T, prompt float64, withLimits bool) *httptest.Server {
	t.Helper()
	limit := `"limit":{"context":200000,"output":131072},`
	if !withLimits {
		limit = ""
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api.json" {
			t.Errorf("unexpected catalog path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"openrouter":{"id":"openrouter","name":"OpenRouter",
			"api":"https://openrouter.ai/api/v1","npm":"@openrouter/ai-sdk-provider",
			"models":{"z-ai/glm-4.6":{"id":"z-ai/glm-4.6",`+limit+`
				"cost":{"input":`+strconv.FormatFloat(prompt, 'g', -1, 64)+`,"output":2.2}}}}}`)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// seedProvider stores a provider with a sealed placeholder key, bypassing the
// form: the refresher tests only care about what the database holds.
func seedProvider(t *testing.T, f *fixture, p storage.Provider) storage.Provider {
	t.Helper()
	sealed, err := f.admin.cipher.Seal([]byte("sk"))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	p.APIKeyEnc = sealed
	got, err := f.db.CreateProvider(p)
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}
	return got
}

// seedExposed stores an exposed model with a price snapshot, a token window and
// reasoning, which is what a refresh must leave alone when it has no better
// figure to offer.
func seedExposed(t *testing.T, f *fixture, providerID int64, upstreamID, alias string) storage.Model {
	t.Helper()
	m, err := f.db.CreateModel(providerID, upstreamID, alias, nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	if err := f.db.SavePrices(m.ID, storagePrices(3e-6)); err != nil {
		t.Fatalf("SavePrices: %v", err)
	}
	if err := f.db.SetModelLimits(m.ID, 64000, 4096); err != nil {
		t.Fatalf("SetModelLimits: %v", err)
	}
	if err := f.db.SetModelReasoning(m.ID, true, []string{"low"}); err != nil {
		t.Fatalf("SetModelReasoning: %v", err)
	}
	return m
}

// assertStoredMetadata checks the seeded price, window and reasoning of a model
// survived a refresh.
func assertStoredMetadata(t *testing.T, f *fixture, modelID int64, alias string) {
	t.Helper()
	prices, err := f.db.PricesAt(modelID, time.Now().UTC())
	if err != nil {
		t.Fatalf("PricesAt: %v", err)
	}
	if prices.Prompt != 3e-6 || !prices.Known {
		t.Fatalf("prices for %s = %+v, want the stored 3e-06", alias, prices)
	}
	m, err := f.db.ModelByID(modelID)
	if err != nil {
		t.Fatalf("ModelByID: %v", err)
	}
	if m.ContextLength != 64000 || m.MaxOutputTokens != 4096 {
		t.Fatalf("limits for %s = %d/%d, want the stored 64000/4096", alias, m.ContextLength, m.MaxOutputTokens)
	}
	if !m.Reasoning || len(m.ReasoningEffort) != 1 || m.ReasoningEffort[0] != "low" {
		t.Fatalf("reasoning for %s = %v, effort = %v", alias, m.Reasoning, m.ReasoningEffort)
	}
}

// TestProviderSessionHeaderField covers creating and editing a provider with a
// session header name, the header Goro copies the conversation id into.
func TestProviderSessionHeaderField(t *testing.T) {
	f := newFixture(t)
	upstream := devServer(t)
	session, token := setupProviders(t, f, upstream)

	resp := f.post(t, "/admin/providers", url.Values{
		"csrf_token": {token}, "name": {"CommandCode"}, "slug": {"commandcode"},
		"base_url": {upstream.URL}, "kind": {"openai"}, "api_key": {"sk-cc"},
		"session_header": {"CommandCode-Session-Id"},
	}, session)
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("create status = %d, want 303", resp.StatusCode)
	}

	providers, err := f.db.ListProviders()
	if err != nil || len(providers) != 1 {
		t.Fatalf("providers = %v, %v", providers, err)
	}
	p := providers[0]
	if p.SessionHeader != "CommandCode-Session-Id" {
		t.Fatalf("session header = %q, want CommandCode-Session-Id", p.SessionHeader)
	}

	// The edit page shows the name, and clearing it persists.
	page := f.body(t, f.get(t, "/admin/providers/"+itoa(p.ID)+"/edit", session))
	if !strings.Contains(page, `name="session_header"`) ||
		!strings.Contains(page, `value="CommandCode-Session-Id"`) {
		t.Fatalf("edit page lacks the session header field: %s", page)
	}
	detail := f.body(t, f.get(t, "/admin/providers/"+itoa(p.ID), session))
	if !strings.Contains(detail, "CommandCode-Session-Id") {
		t.Fatalf("provider page does not show the session header: %s", detail)
	}

	resp2 := f.post(t, "/admin/providers/"+itoa(p.ID), url.Values{
		"csrf_token": {token}, "name": {"CommandCode"}, "slug": {"commandcode"},
		"base_url": {upstream.URL}, "kind": {"openai"},
	}, session)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusSeeOther {
		t.Fatalf("edit status = %d, want 303", resp2.StatusCode)
	}
	if got, _ := f.db.ProviderByID(p.ID); got.SessionHeader != "" {
		t.Fatalf("blank field left session header %q", got.SessionHeader)
	}

	// A name Goro sets itself, an invalid name, and an extra header row that
	// repeats the session header are all refused.
	bad := []url.Values{
		{"csrf_token": {token}, "name": {"CommandCode"}, "slug": {"commandcode"},
			"base_url": {upstream.URL}, "kind": {"openai"}, "session_header": {"Authorization"}},
		{"csrf_token": {token}, "name": {"CommandCode"}, "slug": {"commandcode"},
			"base_url": {upstream.URL}, "kind": {"openai"}, "session_header": {"not a header"}},
		{"csrf_token": {token}, "name": {"CommandCode"}, "slug": {"commandcode"},
			"base_url": {upstream.URL}, "kind": {"openai"}, "session_header": {"CommandCode-Session-Id"},
			"header_name": {"commandcode-session-id"}, "header_value": {"static"}},
	}
	for i, form := range bad {
		resp := f.post(t, "/admin/providers/"+itoa(p.ID), form, session)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("bad form %d status = %d, want 400", i, resp.StatusCode)
		}
	}
}

// TestSetModelAllowlistRedirectFlash covers the confirmation shown after saving
// an allowlist: it used the "model-deleted" code, so the page claimed a delete.
func TestSetModelAllowlistRedirectFlash(t *testing.T) {
	f := newFixture(t)
	upstream := devServer(t)
	session, token := setupProviders(t, f, upstream)

	resp := f.post(t, "/admin/providers", url.Values{
		"csrf_token": {token}, "name": {"OpenRouter"}, "slug": {"openrouter"},
		"base_url": {upstream.URL}, "kind": {"openrouter"}, "api_key": {"sk"},
	}, session)
	resp.Body.Close()
	providers, _ := f.db.ListProviders()
	m, err := f.db.CreateModel(providers[0].ID, "deepseek/deepseek-chat", "openrouter/deepseek", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}

	resp2 := f.post(t, "/admin/models/"+itoa(m.ID)+"/allowlist", url.Values{
		"csrf_token": {token}, "allowlist": {"deepinfra"},
	}, session)
	resp2.Body.Close()
	if got, want := resp2.Header.Get("Location"), "/admin/providers/"+itoa(providers[0].ID)+"/models?ok=allowlist-saved"; got != want {
		t.Fatalf("Location = %q, want %q", got, want)
	}
}

// TestRefreshPricesUsesSnapshot covers the background refresher: a linked
// provider's exposed model takes its prices, limits and reasoning from the
// snapshot without an admin opening the models page, and a price change appends
// a snapshot row while the old price still holds for earlier requests.
func TestRefreshPricesUsesSnapshot(t *testing.T) {
	f := newFixture(t)
	upstream := devServer(t)
	setupProviders(t, f, upstream)

	p := seedProvider(t, f, storage.Provider{
		Name: "OpenRouter", Slug: "or", BaseURL: upstream.URL, Kind: "openrouter", DevID: "openrouter",
	})
	m, err := f.db.CreateModel(p.ID, "z-ai/glm-4.6", "or/glm", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	// A stale price, no limits, no reasoning: the model was exposed before
	// anyone opened the models page.
	if err := f.db.SavePrices(m.ID, storage.Prices{Prompt: 9e-6, Known: true}); err != nil {
		t.Fatalf("SavePrices stale: %v", err)
	}

	// Nobody opens the models page; the refresher does the work.
	f.admin.RefreshPrices(t.Context())

	at, err := f.db.PricesAt(m.ID, time.Now().UTC())
	if err != nil {
		t.Fatalf("PricesAt: %v", err)
	}
	if at.Prompt != 0.6/1e6 || at.Completion != 2.2/1e6 || !at.Known || at.CacheReadKnown {
		t.Fatalf("prices after refresh = %+v, want the snapshot's", at)
	}
	got, err := f.db.ModelByAlias("or/glm")
	if err != nil {
		t.Fatalf("ModelByAlias: %v", err)
	}
	if got.ContextLength != 200000 || got.MaxOutputTokens != 131072 {
		t.Fatalf("limits after refresh = %d/%d, want 200000/131072", got.ContextLength, got.MaxOutputTokens)
	}
	if !got.Reasoning || len(got.ReasoningEffort) != 3 {
		t.Fatalf("reasoning after refresh = %v, effort = %v", got.Reasoning, got.ReasoningEffort)
	}

	// The snapshot raises its price, then the refresher runs again. Reading the
	// history through PricesAt proves the change wrote a new row and left the
	// old one in force; that unchanged prices add none is pinned by storage's
	// TestSavePricesKnownVsUnknown, which can count rows this package cannot.
	beforeChange := time.Now().UTC()
	time.Sleep(2 * time.Millisecond)
	f.admin.dev = catalog.NewDevSource(priceySnapshot(t, 1.2, true).URL + "/api.json")
	f.admin.RefreshPrices(t.Context())

	old, err := f.db.PricesAt(m.ID, beforeChange)
	if err != nil {
		t.Fatalf("PricesAt(before): %v", err)
	}
	if old.Prompt != 0.6/1e6 {
		t.Fatalf("historical price = %v, want the original 6e-07", old.Prompt)
	}
	now, err := f.db.PricesAt(m.ID, time.Now().UTC())
	if err != nil {
		t.Fatalf("PricesAt(after): %v", err)
	}
	if now.Prompt != 1.2/1e6 {
		t.Fatalf("current price = %v, want the refreshed 1.2e-06", now.Prompt)
	}
}

// TestRefreshPricesSkipsUnlinkedProviders covers a provider with no models.dev
// link: the refresher leaves its stored metadata alone instead of failing.
func TestRefreshPricesSkipsUnlinkedProviders(t *testing.T) {
	f := newFixture(t)
	upstream := devServer(t)
	setupProviders(t, f, upstream)

	p := seedProvider(t, f, storage.Provider{
		Name: "Own", Slug: "own", BaseURL: upstream.URL, Kind: "openai",
	})
	m := seedExposed(t, f, p.ID, "own/model", "own/model")

	f.admin.RefreshPrices(t.Context())

	assertStoredMetadata(t, f, m.ID, "own/model")
}

// TestRefreshPricesSurvivesSnapshotFailure covers an unreachable models.dev:
// the refresher logs and returns, and the stored metadata stands.
func TestRefreshPricesSurvivesSnapshotFailure(t *testing.T) {
	f := newFixture(t)
	upstream := devServer(t)
	setupProviders(t, f, upstream)

	p := seedProvider(t, f, storage.Provider{
		Name: "OpenRouter", Slug: "or", BaseURL: upstream.URL, Kind: "openrouter", DevID: "openrouter",
	})
	m := seedExposed(t, f, p.ID, "z-ai/glm-4.6", "or/glm")

	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closed.Close()
	f.admin.dev = catalog.NewDevSource(closed.URL + "/api.json")

	f.admin.RefreshPrices(t.Context())

	assertStoredMetadata(t, f, m.ID, "or/glm")
}

// TestRefreshPricesKeepsDroppedModel covers an alias whose upstream id the
// snapshot does not list: exact-ID matching skips it, so its stored metadata
// survives with no blanked columns.
func TestRefreshPricesKeepsDroppedModel(t *testing.T) {
	f := newFixture(t)
	upstream := devServer(t)
	setupProviders(t, f, upstream)

	p := seedProvider(t, f, storage.Provider{
		Name: "OpenRouter", Slug: "or", BaseURL: upstream.URL, Kind: "openrouter", DevID: "openrouter",
	})
	m := seedExposed(t, f, p.ID, "z-ai/glm-4.6:free", "or/glm-free")

	f.admin.RefreshPrices(t.Context())

	assertStoredMetadata(t, f, m.ID, "or/glm-free")
}

// TestRefreshPricesKeepsLimitsWhenSnapshotOmitsThem covers a snapshot entry
// without a limit block: models.dev then reports no window, which must not
// erase one goro already knows.
func TestRefreshPricesKeepsLimitsWhenSnapshotOmitsThem(t *testing.T) {
	f := newFixture(t)
	upstream := devServer(t)
	setupProviders(t, f, upstream)

	p := seedProvider(t, f, storage.Provider{
		Name: "OpenRouter", Slug: "or", BaseURL: upstream.URL, Kind: "openrouter", DevID: "openrouter",
	})
	m := seedExposed(t, f, p.ID, "z-ai/glm-4.6", "or/glm")

	f.admin.dev = catalog.NewDevSource(priceySnapshot(t, 0.6, false).URL + "/api.json")
	f.admin.RefreshPrices(t.Context())

	// The price still refreshes, so the entry was found and matched.
	prices, err := f.db.PricesAt(m.ID, time.Now().UTC())
	if err != nil {
		t.Fatalf("PricesAt: %v", err)
	}
	if prices.Prompt != 0.6/1e6 {
		t.Fatalf("price = %v, want the snapshot's 6e-07", prices.Prompt)
	}
	got, err := f.db.ModelByID(m.ID)
	if err != nil {
		t.Fatalf("ModelByID: %v", err)
	}
	if got.ContextLength != 64000 || got.MaxOutputTokens != 4096 {
		t.Fatalf("limits = %d/%d, want the stored 64000/4096", got.ContextLength, got.MaxOutputTokens)
	}
}

// TestRefreshPricesKeepsTheOtherLimit covers a snapshot entry reporting only one
// of the two figures: the stored figure for the other must survive, because
// /v1/models omits a zero cap and clients then fall back to their own default.
func TestRefreshPricesKeepsTheOtherLimit(t *testing.T) {
	for name, tc := range map[string]struct {
		contextLength, maxOutput int
		wantContext, wantOutput  int
	}{
		"context only": {contextLength: 200000, wantContext: 200000, wantOutput: 4096},
		"output only":  {maxOutput: 131072, wantContext: 64000, wantOutput: 131072},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			upstream := devServer(t)
			setupProviders(t, f, upstream)

			p := seedProvider(t, f, storage.Provider{
				Name: "OpenRouter", Slug: "or", BaseURL: upstream.URL, Kind: "openrouter", DevID: "openrouter",
			})
			m := seedExposed(t, f, p.ID, "z-ai/glm-4.6", "or/glm")

			f.admin.dev = catalog.NewDevSource(oneSidedLimitSnapshot(t, tc.contextLength, tc.maxOutput).URL + "/api.json")
			f.admin.RefreshPrices(t.Context())

			got, err := f.db.ModelByID(m.ID)
			if err != nil {
				t.Fatalf("ModelByID: %v", err)
			}
			if got.ContextLength != tc.wantContext || got.MaxOutputTokens != tc.wantOutput {
				t.Fatalf("limits = %d/%d, want %d/%d", got.ContextLength, got.MaxOutputTokens, tc.wantContext, tc.wantOutput)
			}
		})
	}
}

// oneSidedLimitSnapshot serves a snapshot entry whose limit block carries only
// one of the two figures, as models.dev does for some models.
func oneSidedLimitSnapshot(t *testing.T, contextLength, maxOutput int) *httptest.Server {
	t.Helper()
	limit := `"limit":{"context":` + strconv.Itoa(contextLength) + `}`
	if maxOutput != 0 {
		limit = `"limit":{"output":` + strconv.Itoa(maxOutput) + `}`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api.json" {
			t.Errorf("unexpected catalog path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"openrouter":{"id":"openrouter","name":"OpenRouter",
			"api":"https://openrouter.ai/api/v1","npm":"@openrouter/ai-sdk-provider",
			"models":{"z-ai/glm-4.6":{"id":"z-ai/glm-4.6",`+limit+`,
				"cost":{"input":0.6,"output":2.2}}}}}`)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestCreateProviderRequiresHTTPSFromTheSnapshot covers the picker path being
// fed by a third party: a cleartext base URL from the snapshot would receive the
// sealed key over plain HTTP, so it is rejected. The manual form keeps accepting
// http:// for a local gateway.
func TestCreateProviderRequiresHTTPSFromTheSnapshot(t *testing.T) {
	f := newFixture(t)
	upstream := devServer(t)
	session, token := setupProviders(t, f, upstream)

	f.admin.dev = catalog.NewDevSource(cleartextSnapshot(t).URL + "/api.json")
	if err := f.admin.dev.Refresh(t.Context()); err != nil {
		t.Fatalf("load the cleartext snapshot: %v", err)
	}

	resp := f.post(t, "/admin/providers", url.Values{
		"csrf_token": {token}, "dev_id": {"cleartext"}, "api_key": {"sk"},
	}, session)
	body := f.body(t, resp)
	if resp.StatusCode != http.StatusBadRequest ||
		!strings.Contains(body, "That models.dev entry cannot be used. The base URL must use https.") {
		t.Fatalf("cleartext snapshot entry: status = %d, body %s", resp.StatusCode, body)
	}

	resp = f.post(t, "/admin/providers", url.Values{
		"csrf_token": {token}, "name": {"Local"}, "slug": {"local"},
		"base_url": {"http://127.0.0.1:8080/v1"}, "kind": {"openai"}, "api_key": {"sk"},
	}, session)
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("manual cleartext base URL: status = %d, want 303", resp.StatusCode)
	}
}

// cleartextSnapshot serves one snapshot provider whose api base URL is plain
// HTTP.
func cleartextSnapshot(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api.json" {
			t.Errorf("unexpected catalog path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"cleartext":{"id":"cleartext","name":"Cleartext",
			"api":"http://plain.test/v1","npm":"@ai-sdk/openai-compatible","models":{}}}`)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestProviderExtraHeaders covers the edit form's name/value rows: static
// headers are saved on the provider save, shown again, refused when they would
// override Goro's own, and cleared when every row is removed.
func TestProviderExtraHeaders(t *testing.T) {
	f := newFixture(t)
	upstream := devServer(t)
	session, token := setupProviders(t, f, upstream)

	resp := f.post(t, "/admin/providers", url.Values{
		"csrf_token": {token}, "name": {"Gateway"}, "slug": {"gateway"},
		"base_url": {upstream.URL}, "kind": {"openai"}, "api_key": {"sk-gw"},
	}, session)
	resp.Body.Close()
	providers, err := f.db.ListProviders()
	if err != nil || len(providers) != 1 {
		t.Fatalf("providers = %v, %v", providers, err)
	}
	p := providers[0]
	edit := "/admin/providers/" + itoa(p.ID)

	form := url.Values{
		"csrf_token": {token}, "name": {"Gateway"}, "slug": {"gateway"},
		"base_url": {upstream.URL}, "kind": {"openai"},
		"header_name":  {"x-cmd-zdr", "x-tenant", ""},
		"header_value": {"1", "acme", ""},
	}
	resp = f.post(t, edit, form, session)
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("edit status = %d, want 303", resp.StatusCode)
	}
	got, err := f.db.ProviderByID(p.ID)
	if err != nil {
		t.Fatalf("ProviderByID: %v", err)
	}
	if len(got.ExtraHeaders) != 2 || got.ExtraHeaders["x-cmd-zdr"] != "1" || got.ExtraHeaders["x-tenant"] != "acme" {
		t.Fatalf("headers = %v, want both saved", got.ExtraHeaders)
	}

	page := f.body(t, f.get(t, edit+"/edit", session))
	// Each saved header comes back as a filled row, not just placeholder text.
	for _, want := range []string{`name="header_name" value="x-cmd-zdr"`, `name="header_value" value="acme"`} {
		if !strings.Contains(page, want) {
			t.Fatalf("edit page does not show %s: %s", want, page)
		}
	}

	// Goro sets these itself, so a static value must not replace them.
	resp = f.post(t, edit, url.Values{
		"csrf_token": {token}, "name": {"Gateway"}, "slug": {"gateway"},
		"base_url": {upstream.URL}, "kind": {"openai"},
		"header_name":  {"authorization"},
		"header_value": {"Bearer sk-other"},
	}, session)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("reserved header status = %d, want 400", resp.StatusCode)
	}
	if got, _ := f.db.ProviderByID(p.ID); len(got.ExtraHeaders) != 2 {
		t.Fatalf("rejected save changed headers: %v", got.ExtraHeaders)
	}

	// A name with a space is refused too.
	resp = f.post(t, edit, url.Values{
		"csrf_token": {token}, "name": {"Gateway"}, "slug": {"gateway"},
		"base_url": {upstream.URL}, "kind": {"openai"},
		"header_name":  {"not a header"},
		"header_value": {"value"},
	}, session)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("malformed header status = %d, want 400", resp.StatusCode)
	}

	// Removing every row clears them.
	resp = f.post(t, edit, url.Values{
		"csrf_token": {token}, "name": {"Gateway"}, "slug": {"gateway"},
		"base_url": {upstream.URL}, "kind": {"openai"},
	}, session)
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("clear status = %d, want 303", resp.StatusCode)
	}
	if got, _ := f.db.ProviderByID(p.ID); len(got.ExtraHeaders) != 0 {
		t.Fatalf("headers after clearing = %v, want none", got.ExtraHeaders)
	}
}

// TestParseExtraHeaders covers the row parser edges: a leftover blank row, a
// duplicate name in another case, and arrays that do not line up.
func TestParseExtraHeaders(t *testing.T) {
	headers, msg := parseExtraHeaders([]string{"x-cmd-zdr", ""}, []string{"1", ""}, "")
	if msg != "" || headers["x-cmd-zdr"] != "1" {
		t.Fatalf("headers = %v, msg = %q; want the pair form to fill in", headers, msg)
	}
	headers, msg = parseExtraHeaders([]string{"x-a", ""}, []string{"1", ""}, "")
	if msg != "" || len(headers) != 1 {
		t.Fatalf("headers = %v, msg = %q; want the blank row dropped", headers, msg)
	}
	if _, msg = parseExtraHeaders([]string{"x-a", "X-A"}, []string{"1", "2"}, ""); msg == "" {
		t.Fatal("duplicate header names in different case accepted")
	}
	if _, msg = parseExtraHeaders([]string{"x-a"}, []string{}, ""); msg == "" {
		t.Fatal("mismatched row arrays accepted")
	}
	if _, msg = parseExtraHeaders([]string{"CommandCode-Session-Id"}, []string{"static"}, "CommandCode-Session-Id"); msg == "" {
		t.Fatal("extra header matching the session header accepted")
	}
}

// TestModelExtraHeaders covers a model's own static headers: the row's form
// saves them, the page shows them back, Goro's own headers are refused, and
// removing every row clears them.
func TestModelExtraHeaders(t *testing.T) {
	f := newFixture(t)
	upstream := devServer(t)
	session, token := setupProviders(t, f, upstream)

	p, err := f.db.CreateProvider(storage.Provider{Name: "Gateway", Slug: "gateway",
		BaseURL: upstream.URL, Kind: "openai", APIKeyEnc: []byte{1}})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}
	m, err := f.db.CreateModel(p.ID, "gw-model", "gateway/model", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	page := f.body(t, f.get(t, "/admin/providers/"+itoa(p.ID)+"/models", session))
	if !strings.Contains(page, "/admin/models/"+itoa(m.ID)+"/headers") {
		t.Fatalf("models page does not offer the headers form: %s", page)
	}

	resp := f.post(t, "/admin/models/"+itoa(m.ID)+"/headers", url.Values{
		"csrf_token":   {token},
		"header_name":  {"x-cmd-zdr", "x-tenant", ""},
		"header_value": {"1", "acme", ""},
	}, session)
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("headers status = %d, want 303", resp.StatusCode)
	}
	got, err := f.db.ModelByID(m.ID)
	if err != nil {
		t.Fatalf("ModelByID: %v", err)
	}
	if len(got.ExtraHeaders) != 2 || got.ExtraHeaders["x-cmd-zdr"] != "1" || got.ExtraHeaders["x-tenant"] != "acme" {
		t.Fatalf("headers = %v, want both saved", got.ExtraHeaders)
	}

	page = f.body(t, f.get(t, "/admin/providers/"+itoa(p.ID)+"/models", session))
	for _, want := range []string{`name="header_name" value="x-cmd-zdr"`, `name="header_value" value="acme"`} {
		if !strings.Contains(page, want) {
			t.Fatalf("models page does not show %s: %s", want, page)
		}
	}

	// Goro sets these itself, so a model must not replace them.
	resp = f.post(t, "/admin/models/"+itoa(m.ID)+"/headers", url.Values{
		"csrf_token":   {token},
		"header_name":  {"authorization"},
		"header_value": {"Bearer sk-other"},
	}, session)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("reserved header status = %d, want 400", resp.StatusCode)
	}
	if got, _ := f.db.ModelByID(m.ID); len(got.ExtraHeaders) != 2 {
		t.Fatalf("rejected save changed headers: %v", got.ExtraHeaders)
	}

	// Removing every row clears them.
	resp = f.post(t, "/admin/models/"+itoa(m.ID)+"/headers", url.Values{
		"csrf_token": {token},
	}, session)
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("clear status = %d, want 303", resp.StatusCode)
	}
	if got, _ := f.db.ModelByID(m.ID); len(got.ExtraHeaders) != 0 {
		t.Fatalf("headers after clearing = %v, want none", got.ExtraHeaders)
	}
}

// TestManualModelReasoning covers setting and editing reasoning levels for
// manually added models: set on the typed-ID expose form, edited from the
// exposed row, cleared again. A catalog model keeps the snapshot's levels
// and offers no edit form, even when exposed through the typed form.
func TestManualModelReasoning(t *testing.T) {
	f := newFixture(t)
	upstream := devServer(t)
	session, token := setupProviders(t, f, upstream)

	p, err := f.db.CreateProvider(storage.Provider{Name: "Gateway", Slug: "gateway",
		BaseURL: upstream.URL, Kind: "openai", APIKeyEnc: []byte{1}})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}
	expose := "/admin/providers/" + itoa(p.ID) + "/models"

	// A level with a space is not a token a harness can send back, so the
	// exposure is refused without creating the alias.
	resp := f.post(t, expose, url.Values{
		"csrf_token": {token}, "upstream_id": {"gw-model"}, "alias": {"gateway/bad"},
		"reasoning_effort": {"very high"},
	}, session)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid level status = %d, want 400", resp.StatusCode)
	}
	if _, err := f.db.ModelByAlias("gateway/bad"); err == nil {
		t.Fatal("refused exposure still created the alias")
	}

	resp = f.post(t, expose, url.Values{
		"csrf_token": {token}, "upstream_id": {"gw-model"}, "alias": {"gateway/model"},
		"reasoning": {"1"}, "reasoning_effort": {"low, medium,high, low"},
	}, session)
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("expose status = %d, want 303", resp.StatusCode)
	}
	m, err := f.db.ModelByAlias("gateway/model")
	if err != nil {
		t.Fatalf("ModelByAlias: %v", err)
	}
	if !m.Reasoning || len(m.ReasoningEffort) != 3 ||
		m.ReasoningEffort[0] != "low" || m.ReasoningEffort[1] != "medium" || m.ReasoningEffort[2] != "high" {
		t.Fatalf("reasoning = %v, effort = %v, want true and [low medium high]", m.Reasoning, m.ReasoningEffort)
	}

	page := f.body(t, f.get(t, expose, session))
	for _, want := range []string{
		`action="/admin/models/` + itoa(m.ID) + `/reasoning"`,
		`name="reasoning_effort" type="text" size="28" placeholder="low, medium, high" value="low,medium,high,"`,
		`id="typed_reasoning_effort"`,
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("models page lacks %q: %s", want, page)
		}
	}

	// Editing with levels alone implies reasoning and replaces the old ones.
	resp = f.post(t, "/admin/models/"+itoa(m.ID)+"/reasoning", url.Values{
		"csrf_token": {token}, "reasoning_effort": {"xhigh"},
	}, session)
	resp.Body.Close()
	if got, want := resp.Header.Get("Location"), expose+"?ok=reasoning-saved"; got != want {
		t.Fatalf("reasoning redirect = %q, want %q", got, want)
	}
	if got, err := f.db.ModelByID(m.ID); err != nil || !got.Reasoning || len(got.ReasoningEffort) != 1 || got.ReasoningEffort[0] != "xhigh" {
		t.Fatalf("reasoning after edit = %v, %v; want true [xhigh]", got.ReasoningEffort, err)
	}

	// The checkbox alone is a toggle: reasoning with no levels.
	resp = f.post(t, "/admin/models/"+itoa(m.ID)+"/reasoning", url.Values{
		"csrf_token": {token}, "reasoning": {"1"},
	}, session)
	resp.Body.Close()
	if got, _ := f.db.ModelByID(m.ID); !got.Reasoning || len(got.ReasoningEffort) != 0 {
		t.Fatalf("toggle reasoning = %v, %v; want true and no levels", got.Reasoning, got.ReasoningEffort)
	}

	// An invalid level is refused and leaves the stored values alone.
	resp = f.post(t, "/admin/models/"+itoa(m.ID)+"/reasoning", url.Values{
		"csrf_token": {token}, "reasoning_effort": {"very high"},
	}, session)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid edit status = %d, want 400", resp.StatusCode)
	}
	if got, _ := f.db.ModelByID(m.ID); !got.Reasoning || len(got.ReasoningEffort) != 0 {
		t.Fatalf("rejected edit changed reasoning = %v, %v", got.Reasoning, got.ReasoningEffort)
	}

	// Clearing both fields removes reasoning.
	resp = f.post(t, "/admin/models/"+itoa(m.ID)+"/reasoning", url.Values{
		"csrf_token": {token},
	}, session)
	resp.Body.Close()
	if got, _ := f.db.ModelByID(m.ID); got.Reasoning || got.ReasoningEffort != nil {
		t.Fatalf("reasoning after clearing = %v, %v; want false and nil", got.Reasoning, got.ReasoningEffort)
	}

	// On a linked provider the catalog still wins on the typed form, and its
	// models get no edit form; a typed ID the snapshot lacks is manual there
	// too and does get one.
	resp = f.post(t, "/admin/providers", url.Values{
		"csrf_token": {token}, "dev_id": {"openrouter"}, "api_key": {"sk"},
	}, session)
	resp.Body.Close()
	providers, _ := f.db.ListProviders()
	linked := providers[len(providers)-1]
	linkedExpose := "/admin/providers/" + itoa(linked.ID) + "/models"
	for _, form := range []url.Values{
		{"csrf_token": {token}, "upstream_id": {"z-ai/glm-4.6"}, "alias": {"or/glm"}, "reasoning_effort": {"bogus"}},
		{"csrf_token": {token}, "upstream_id": {"gw-model"}, "alias": {"or/custom"}, "reasoning_effort": {"low"}},
	} {
		resp = f.post(t, linkedExpose, form, session)
		resp.Body.Close()
		if resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("linked expose %v: status = %d, want 303", form["alias"], resp.StatusCode)
		}
	}
	cat, err := f.db.ModelByAlias("or/glm")
	if err != nil {
		t.Fatalf("ModelByAlias or/glm: %v", err)
	}
	if !cat.Reasoning || len(cat.ReasoningEffort) != 3 || cat.ReasoningEffort[1] != "medium" {
		t.Fatalf("catalog reasoning = %v, %v; want the snapshot's levels, not the form's", cat.Reasoning, cat.ReasoningEffort)
	}
	custom, err := f.db.ModelByAlias("or/custom")
	if err != nil {
		t.Fatalf("ModelByAlias or/custom: %v", err)
	}
	if !custom.Reasoning || len(custom.ReasoningEffort) != 1 || custom.ReasoningEffort[0] != "low" {
		t.Fatalf("manual reasoning on linked provider = %v, %v; want true [low]", custom.Reasoning, custom.ReasoningEffort)
	}
	page = f.body(t, f.get(t, linkedExpose, session))
	if strings.Contains(page, "/admin/models/"+itoa(cat.ID)+"/reasoning") {
		t.Fatalf("catalog model offers a reasoning edit form: %s", page)
	}
	if !strings.Contains(page, "/admin/models/"+itoa(custom.ID)+"/reasoning") {
		t.Fatalf("manual model on linked provider lacks the reasoning form: %s", page)
	}
}

// TestModelTemperature covers setting, showing, clearing and refusing the
// per-model default sampling temperature on the models page.
func TestModelTemperature(t *testing.T) {
	f := newFixture(t)
	upstream := devServer(t)
	session, token := setupProviders(t, f, upstream)

	p, err := f.db.CreateProvider(storage.Provider{Name: "Gateway", Slug: "gateway",
		BaseURL: upstream.URL, Kind: "openai", APIKeyEnc: []byte{1}})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}
	m, err := f.db.CreateModel(p.ID, "gw-model", "gateway/model", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	expose := "/admin/providers/" + itoa(p.ID) + "/models"

	resp := f.post(t, "/admin/models/"+itoa(m.ID)+"/temperature", url.Values{
		"csrf_token": {token}, "temperature": {"0.7"},
	}, session)
	resp.Body.Close()
	if got, want := resp.Header.Get("Location"), expose+"?ok=temperature-saved"; got != want {
		t.Fatalf("temperature redirect = %q, want %q", got, want)
	}
	if got, _ := f.db.ModelByID(m.ID); got.Temperature == nil || *got.Temperature != 0.7 {
		t.Fatalf("temperature = %v, want 0.7", got.Temperature)
	}
	page := f.body(t, f.get(t, expose, session))
	for _, want := range []string{
		`action="/admin/models/` + itoa(m.ID) + `/temperature"`,
		`name="temperature" type="number" min="0" max="2" step="any" size="8" placeholder="client's choice" value="0.7"`,
		`<span>Temperature</span>—</div>`, // not from models.dev: the admin decides
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("models page lacks %q: %s", want, page)
		}
	}
	if strings.Contains(page, "not supported") {
		t.Fatalf("manual provider page claims a temperature is unsupported: %s", page)
	}

	// An out-of-range or non-numeric value is refused and leaves the stored
	// temperature alone.
	for _, bad := range []string{"-0.1", "2.5", "NaN", "hot"} {
		resp = f.post(t, "/admin/models/"+itoa(m.ID)+"/temperature", url.Values{
			"csrf_token": {token}, "temperature": {bad},
		}, session)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("invalid temperature %q status = %d, want 400", bad, resp.StatusCode)
		}
		if got, _ := f.db.ModelByID(m.ID); got.Temperature == nil || *got.Temperature != 0.7 {
			t.Fatalf("rejected temperature %q changed stored value to %v", bad, got.Temperature)
		}
	}

	// Blank clears it.
	resp = f.post(t, "/admin/models/"+itoa(m.ID)+"/temperature", url.Values{
		"csrf_token": {token},
	}, session)
	resp.Body.Close()
	if got, _ := f.db.ModelByID(m.ID); got.Temperature != nil {
		t.Fatalf("temperature after clear = %v, want nil", *got.Temperature)
	}

	// On a models.dev provider the snapshot says whether the model supports a
	// temperature: the supported model offers the form, the unsupported one
	// does not.
	resp = f.post(t, "/admin/providers", url.Values{
		"csrf_token": {token}, "dev_id": {"openrouter"}, "api_key": {"sk"},
	}, session)
	resp.Body.Close()
	providers, _ := f.db.ListProviders()
	linked := providers[len(providers)-1]
	linkedExpose := "/admin/providers/" + itoa(linked.ID) + "/models"
	for _, form := range []url.Values{
		{"csrf_token": {token}, "upstream_id": {"z-ai/glm-4.6"}, "alias": {"or/yes"}},
		{"csrf_token": {token}, "upstream_id": {"z-ai/glm-4.5"}, "alias": {"or/no"}},
	} {
		resp = f.post(t, linkedExpose, form, session)
		resp.Body.Close()
		if resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("linked expose %v: status = %d, want 303", form["alias"], resp.StatusCode)
		}
	}
	yes, err := f.db.ModelByAlias("or/yes")
	if err != nil {
		t.Fatalf("ModelByAlias or/yes: %v", err)
	}
	no, err := f.db.ModelByAlias("or/no")
	if err != nil {
		t.Fatalf("ModelByAlias or/no: %v", err)
	}
	page = f.body(t, f.get(t, linkedExpose, session))
	if !strings.Contains(page, `action="/admin/models/`+itoa(yes.ID)+`/temperature"`) {
		t.Fatalf("supported catalog model lacks the temperature form: %s", page)
	}
	if strings.Contains(page, `action="/admin/models/`+itoa(no.ID)+`/temperature"`) {
		t.Fatalf("unsupported catalog model offers the temperature form: %s", page)
	}

	// A stored temperature on a model the snapshot calls unsupported stays
	// editable so the admin can clear it; with no stored value the form stays
	// hidden.
	resp = f.post(t, "/admin/models/"+itoa(no.ID)+"/temperature", url.Values{
		"csrf_token": {token}, "temperature": {"0.4"},
	}, session)
	resp.Body.Close()
	page = f.body(t, f.get(t, linkedExpose, session))
	if !strings.Contains(page, `action="/admin/models/`+itoa(no.ID)+`/temperature"`) {
		t.Fatalf("unsupported model with a stored temperature hides the form: %s", page)
	}
	resp = f.post(t, "/admin/models/"+itoa(no.ID)+"/temperature", url.Values{
		"csrf_token": {token},
	}, session)
	resp.Body.Close()
	if got, _ := f.db.ModelByID(no.ID); got.Temperature != nil {
		t.Fatalf("temperature on unsupported model after clear = %v, want nil", *got.Temperature)
	}
	page = f.body(t, f.get(t, linkedExpose, session))
	if strings.Contains(page, `action="/admin/models/`+itoa(no.ID)+`/temperature"`) {
		t.Fatalf("unsupported model with no temperature still offers the form: %s", page)
	}
}

// TestChangeModelUpstream covers pointing an alias at a different upstream
// model from its row: the alias stays, the new model's prices, limits and
// reasoning replace the old ones (unknown clears them), the save flashes a
// confirmation, and an empty ID is refused.
func TestChangeModelUpstream(t *testing.T) {
	f := newFixture(t)
	upstream := devServer(t)
	session, token := setupProviders(t, f, upstream)

	p := seedProvider(t, f, storage.Provider{Name: "Gateway", Slug: "gateway",
		BaseURL: upstream.URL, Kind: "openai"})
	m, err := f.db.CreateModel(p.ID, "gw-model", "gateway/model", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	if err := f.db.SavePrices(m.ID, storage.Prices{Prompt: 5e-6, Completion: 6e-6, Known: true}); err != nil {
		t.Fatalf("SavePrices: %v", err)
	}
	if err := f.db.SetModelLimits(m.ID, 64000, 4096); err != nil {
		t.Fatalf("SetModelLimits: %v", err)
	}
	if err := f.db.SetModelReasoning(m.ID, true, []string{"low"}); err != nil {
		t.Fatalf("SetModelReasoning: %v", err)
	}
	expose := "/admin/providers/" + itoa(p.ID) + "/models"
	f.body(t, f.get(t, expose, session))
	f.waitForManualList(t, p.ID)

	// Switching to a model the provider's list knows replaces the old prices,
	// limits and reasoning with the listed ones.
	resp := f.post(t, "/admin/models/"+itoa(m.ID)+"/upstream", url.Values{
		"csrf_token": {token}, "upstream_id": {" own/model "},
	}, session)
	resp.Body.Close()
	if got, want := resp.Header.Get("Location"), expose+"?ok=upstream-saved"; got != want {
		t.Fatalf("upstream redirect = %q, want %q", got, want)
	}
	if body := f.body(t, f.get(t, expose+"?ok=upstream-saved", session)); !strings.Contains(body, "Upstream model saved.") {
		t.Fatalf("models page lacks the upstream save flash: %s", body)
	}
	got, err := f.db.ModelByAlias("gateway/model")
	if err != nil {
		t.Fatalf("ModelByAlias: %v", err)
	}
	if got.ID != m.ID || got.UpstreamID != "own/model" {
		t.Fatalf("model after upstream change = %+v, want the same alias on own/model", got)
	}
	prices, err := f.db.PricesAt(m.ID, time.Now().UTC())
	if err != nil {
		t.Fatalf("PricesAt: %v", err)
	}
	if !prices.Known || prices.Prompt != 1e-6 || prices.Completion != 2e-6 {
		t.Fatalf("prices after upstream change = %+v, want the listed 1e-6/2e-6", prices)
	}
	// A manual provider keeps reasoning and non-zero limits the admin set.
	if got.ContextLength != 64000 || got.MaxOutputTokens != 4096 {
		t.Fatalf("limits after upstream change = %d/%d, want the admin's 64000/4096 kept", got.ContextLength, got.MaxOutputTokens)
	}
	if !got.Reasoning || len(got.ReasoningEffort) != 1 || got.ReasoningEffort[0] != "low" {
		t.Fatalf("reasoning after upstream change = %v, %v; want the admin's [low] kept", got.Reasoning, got.ReasoningEffort)
	}
	page := f.body(t, f.get(t, expose, session))
	for _, want := range []string{
		`action="/admin/models/` + itoa(m.ID) + `/upstream"`,
		`name="upstream_id" type="text" size="32" value="own/model"`,
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("models page lacks %q: %s", want, page)
		}
	}

	// Switching to an ID neither source knows clears prices, limits and
	// reasoning instead of billing the new upstream at the old model's prices.
	resp = f.post(t, "/admin/models/"+itoa(m.ID)+"/upstream", url.Values{
		"csrf_token": {token}, "upstream_id": {"gw-model-2"},
	}, session)
	resp.Body.Close()
	got, err = f.db.ModelByID(m.ID)
	if err != nil {
		t.Fatalf("ModelByID: %v", err)
	}
	if got.UpstreamID != "gw-model-2" || got.ContextLength != 64000 || got.MaxOutputTokens != 4096 || !got.Reasoning {
		t.Fatalf("model after unknown upstream change = %+v, want the admin's limits and reasoning kept", got)
	}
	prices, err = f.db.PricesAt(m.ID, time.Now().UTC())
	if err != nil {
		t.Fatalf("PricesAt after unknown change: %v", err)
	}
	if prices.Known {
		t.Fatalf("prices after unknown change = %+v, want unknown, not the old prices", prices)
	}

	// An empty ID is refused and leaves the stored upstream model alone.
	resp = f.post(t, "/admin/models/"+itoa(m.ID)+"/upstream", url.Values{
		"csrf_token": {token}, "upstream_id": {" "},
	}, session)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("empty upstream status = %d, want 400", resp.StatusCode)
	}
	if got, _ := f.db.ModelByID(m.ID); got.UpstreamID != "gw-model-2" {
		t.Fatalf("rejected edit changed upstream model to %q", got.UpstreamID)
	}
}

// TestChangeModelUpstreamBeforeManualList covers a manual provider whose
// /models list has not loaded yet: re-submitting the current ID is a no-op
// that keeps the stored prices, while a real change keeps the stored metadata
// and clears the old prices before the page view refreshes them.
func TestChangeModelUpstreamBeforeManualList(t *testing.T) {
	f := newFixture(t)
	upstream := devServer(t)
	session, token := setupProviders(t, f, upstream)

	p := seedProvider(t, f, storage.Provider{Name: "Gateway", Slug: "gateway",
		BaseURL: upstream.URL, Kind: "openai"})
	m, err := f.db.CreateModel(p.ID, "gw-model", "gateway/model", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	if err := f.db.SavePrices(m.ID, storage.Prices{Prompt: 5e-6, Known: true}); err != nil {
		t.Fatalf("SavePrices: %v", err)
	}
	if err := f.db.SetModelLimits(m.ID, 64000, 4096); err != nil {
		t.Fatalf("SetModelLimits: %v", err)
	}
	if err := f.db.SetModelReasoning(m.ID, true, []string{"low"}); err != nil {
		t.Fatalf("SetModelReasoning: %v", err)
	}

	// Re-submitting the prefilled current ID before the list loads must not
	// touch the stored prices or metadata.
	resp := f.post(t, "/admin/models/"+itoa(m.ID)+"/upstream", url.Values{
		"csrf_token": {token}, "upstream_id": {"gw-model"},
	}, session)
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("unchanged upstream status = %d, want 303", resp.StatusCode)
	}
	prices, err := f.db.PricesAt(m.ID, time.Now().UTC())
	if err != nil || !prices.Known || prices.Prompt != 5e-6 {
		t.Fatalf("prices after resubmitting the same ID = %+v, %v; want the stored snapshot kept", prices, err)
	}
	if got, _ := f.db.ModelByID(m.ID); got.ContextLength != 64000 || !got.Reasoning {
		t.Fatalf("model after resubmitting the same ID = %+v, want metadata kept", got)
	}

	resp = f.post(t, "/admin/models/"+itoa(m.ID)+"/upstream", url.Values{
		"csrf_token": {token}, "upstream_id": {"gw-model-2"},
	}, session)
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("upstream status = %d, want 303", resp.StatusCode)
	}
	got, err := f.db.ModelByID(m.ID)
	if err != nil {
		t.Fatalf("ModelByID: %v", err)
	}
	if got.UpstreamID != "gw-model-2" || got.ContextLength != 64000 || got.MaxOutputTokens != 4096 ||
		!got.Reasoning || len(got.ReasoningEffort) != 1 {
		t.Fatalf("model before manual list = %+v, want metadata kept until the list loads", got)
	}
	prices, err = f.db.PricesAt(m.ID, time.Now().UTC())
	if err != nil || prices.Known {
		t.Fatalf("prices before manual list = %+v, %v; want unknown, not the old model's", prices, err)
	}

	// Once the list loads, an ID it does not list leaves the prices unknown:
	// refreshManualPrices skips it and the old snapshot never comes back.
	expose := "/admin/providers/" + itoa(p.ID) + "/models"
	f.body(t, f.get(t, expose, session))
	f.waitForManualList(t, p.ID)
	f.body(t, f.get(t, expose, session))
	prices, err = f.db.PricesAt(m.ID, time.Now().UTC())
	if err != nil || prices.Known {
		t.Fatalf("prices after manual list = %+v, %v; want still unknown", prices, err)
	}
}

// TestChangeModelUpstreamCatalog covers a models.dev provider: changing the
// upstream ID brings in the new snapshot entry's prices, limits and reasoning,
// and an ID the snapshot lacks clears them so the old model's figures do not
// apply to the new upstream.
func TestChangeModelUpstreamCatalog(t *testing.T) {
	f := newFixture(t)
	upstream := devServer(t)
	session, token := setupProviders(t, f, upstream)

	p := seedProvider(t, f, storage.Provider{Name: "OpenRouter", Slug: "openrouter",
		BaseURL: upstream.URL, Kind: "openrouter", DevID: "openrouter"})
	m, err := f.db.CreateModel(p.ID, "z-ai/glm-4.6", "or/glm", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	if err := f.db.SavePrices(m.ID, storage.Prices{Prompt: 0.6 / 1e6, Completion: 2.2 / 1e6, Known: true}); err != nil {
		t.Fatalf("SavePrices: %v", err)
	}

	resp := f.post(t, "/admin/models/"+itoa(m.ID)+"/upstream", url.Values{
		"csrf_token": {token}, "upstream_id": {"z-ai/glm-4.5"},
	}, session)
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("upstream status = %d, want 303", resp.StatusCode)
	}
	got, err := f.db.ModelByID(m.ID)
	if err != nil {
		t.Fatalf("ModelByID: %v", err)
	}
	if got.UpstreamID != "z-ai/glm-4.5" || got.ContextLength != 100000 || got.MaxOutputTokens != 65536 || !got.Reasoning {
		t.Fatalf("catalog model after upstream change = %+v, want glm-4.5's limits and reasoning", got)
	}
	prices, err := f.db.PricesAt(m.ID, time.Now().UTC())
	if err != nil || !prices.Known || prices.Prompt != 0.3/1e6 || prices.Completion != 1.1/1e6 {
		t.Fatalf("prices after catalog change = %+v, %v; want glm-4.5's 0.3/1.1", prices, err)
	}

	resp = f.post(t, "/admin/models/"+itoa(m.ID)+"/upstream", url.Values{
		"csrf_token": {token}, "upstream_id": {"gw-model"},
	}, session)
	resp.Body.Close()
	got, err = f.db.ModelByID(m.ID)
	if err != nil {
		t.Fatalf("ModelByID: %v", err)
	}
	if got.UpstreamID != "gw-model" || got.ContextLength != 0 || got.MaxOutputTokens != 0 || got.Reasoning {
		t.Fatalf("catalog model after unknown upstream = %+v, want cleared limits and reasoning", got)
	}
	prices, err = f.db.PricesAt(m.ID, time.Now().UTC())
	if err != nil || prices.Known {
		t.Fatalf("prices after unknown catalog upstream = %+v, %v; want unknown", prices, err)
	}
}

// TestManualModelLimits covers setting and editing the context window and
// output cap for manually added models: set on the typed-ID expose form,
// edited from the exposed row, cleared again. A catalog model keeps the
// snapshot's limits and offers no edit form, even when exposed through the
// typed form.
func TestManualModelLimits(t *testing.T) {
	f := newFixture(t)
	upstream := devServer(t)
	session, token := setupProviders(t, f, upstream)

	p, err := f.db.CreateProvider(storage.Provider{Name: "Gateway", Slug: "gateway",
		BaseURL: upstream.URL, Kind: "openai", APIKeyEnc: []byte{1}})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}
	expose := "/admin/providers/" + itoa(p.ID) + "/models"

	// A figure that is not a whole token count is refused without creating
	// the alias.
	for _, bad := range []url.Values{
		{"context_length": {"lots"}},
		{"max_output_tokens": {"-1"}},
	} {
		form := url.Values{
			"csrf_token": {token}, "upstream_id": {"gw-model"}, "alias": {"gateway/bad"},
		}
		maps.Copy(form, bad)
		resp := f.post(t, expose, form, session)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("invalid limits %v status = %d, want 400", bad, resp.StatusCode)
		}
		if _, err := f.db.ModelByAlias("gateway/bad"); err == nil {
			t.Fatal("refused exposure still created the alias")
		}
	}

	resp := f.post(t, expose, url.Values{
		"csrf_token": {token}, "upstream_id": {"gw-model"}, "alias": {"gateway/model"},
		"context_length": {"128000"}, "max_output_tokens": {"8192"},
	}, session)
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("expose status = %d, want 303", resp.StatusCode)
	}
	m, err := f.db.ModelByAlias("gateway/model")
	if err != nil {
		t.Fatalf("ModelByAlias: %v", err)
	}
	if m.ContextLength != 128000 || m.MaxOutputTokens != 8192 {
		t.Fatalf("limits = %d/%d, want 128000/8192", m.ContextLength, m.MaxOutputTokens)
	}

	page := f.body(t, f.get(t, expose, session))
	for _, want := range []string{
		`action="/admin/models/` + itoa(m.ID) + `/limits"`,
		`name="context_length" type="number" min="0" step="1" size="12" placeholder="unknown" value="128000"`,
		`name="max_output_tokens" type="number" min="0" step="1" size="12" placeholder="unknown" value="8192"`,
		`id="typed_context_length"`,
		`id="typed_max_output_tokens"`,
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("models page lacks %q: %s", want, page)
		}
	}

	// Editing replaces both figures.
	resp = f.post(t, "/admin/models/"+itoa(m.ID)+"/limits", url.Values{
		"csrf_token": {token}, "context_length": {"262144"}, "max_output_tokens": {"16384"},
	}, session)
	resp.Body.Close()
	if got, want := resp.Header.Get("Location"), expose+"?ok=limits-saved"; got != want {
		t.Fatalf("limits redirect = %q, want %q", got, want)
	}
	if got, err := f.db.ModelByID(m.ID); err != nil || got.ContextLength != 262144 || got.MaxOutputTokens != 16384 {
		t.Fatalf("limits after edit = %d/%d, %v; want 262144/16384", got.ContextLength, got.MaxOutputTokens, err)
	}

	// An invalid edit is refused and leaves the stored values alone.
	resp = f.post(t, "/admin/models/"+itoa(m.ID)+"/limits", url.Values{
		"csrf_token": {token}, "context_length": {"1.5"},
	}, session)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid edit status = %d, want 400", resp.StatusCode)
	}
	if got, _ := f.db.ModelByID(m.ID); got.ContextLength != 262144 || got.MaxOutputTokens != 16384 {
		t.Fatalf("rejected edit changed limits = %d/%d", got.ContextLength, got.MaxOutputTokens)
	}

	// Clearing both fields makes them unknown again.
	resp = f.post(t, "/admin/models/"+itoa(m.ID)+"/limits", url.Values{
		"csrf_token": {token},
	}, session)
	resp.Body.Close()
	if got, _ := f.db.ModelByID(m.ID); got.ContextLength != 0 || got.MaxOutputTokens != 0 {
		t.Fatalf("limits after clearing = %d/%d, want 0/0", got.ContextLength, got.MaxOutputTokens)
	}

	// On a linked provider the catalog still wins on the typed form, and its
	// models get no edit form; a typed ID the snapshot lacks is manual there
	// too and does get one.
	resp = f.post(t, "/admin/providers", url.Values{
		"csrf_token": {token}, "dev_id": {"openrouter"}, "api_key": {"sk"},
	}, session)
	resp.Body.Close()
	providers, _ := f.db.ListProviders()
	linked := providers[len(providers)-1]
	linkedExpose := "/admin/providers/" + itoa(linked.ID) + "/models"
	for _, form := range []url.Values{
		{"csrf_token": {token}, "upstream_id": {"z-ai/glm-4.6"}, "alias": {"or/glm"},
			"context_length": {"1000"}, "max_output_tokens": {"1000"}},
		{"csrf_token": {token}, "upstream_id": {"gw-model"}, "alias": {"or/custom"},
			"context_length": {"32000"}, "max_output_tokens": {"2048"}},
	} {
		resp = f.post(t, linkedExpose, form, session)
		resp.Body.Close()
		if resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("linked expose %v: status = %d, want 303", form["alias"], resp.StatusCode)
		}
	}
	cat, err := f.db.ModelByAlias("or/glm")
	if err != nil {
		t.Fatalf("ModelByAlias or/glm: %v", err)
	}
	if cat.ContextLength != 200000 || cat.MaxOutputTokens != 131072 {
		t.Fatalf("catalog limits = %d/%d; want the snapshot's 200000/131072, not the form's", cat.ContextLength, cat.MaxOutputTokens)
	}
	custom, err := f.db.ModelByAlias("or/custom")
	if err != nil {
		t.Fatalf("ModelByAlias or/custom: %v", err)
	}
	if custom.ContextLength != 32000 || custom.MaxOutputTokens != 2048 {
		t.Fatalf("manual limits on linked provider = %d/%d; want 32000/2048", custom.ContextLength, custom.MaxOutputTokens)
	}
	page = f.body(t, f.get(t, linkedExpose, session))
	if strings.Contains(page, "/admin/models/"+itoa(cat.ID)+"/limits") {
		t.Fatalf("catalog model offers a limits edit form: %s", page)
	}
	if !strings.Contains(page, "/admin/models/"+itoa(custom.ID)+"/limits") {
		t.Fatalf("manual model on linked provider lacks the limits form: %s", page)
	}
}

// TestModelsPageRendersWholePageWithReasoning guards the page as a whole: a
// template error inside one row stops rendering there, which once hid every
// later model and the entire upstream list from a real page.
func TestModelsPageRendersWholePageWithReasoning(t *testing.T) {
	f := newFixture(t)
	upstream := devServer(t)
	session, _ := setupProviders(t, f, upstream)

	p, err := f.db.CreateProvider(storage.Provider{Name: "Own", Slug: "own",
		BaseURL: upstream.URL, Kind: "openai", APIKeyEnc: []byte{1}})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}
	first, err := f.db.CreateModel(p.ID, "one", "own/one", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	if err := f.db.SetModelReasoning(first.ID, true, []string{"low", "high"}); err != nil {
		t.Fatalf("SetModelReasoning: %v", err)
	}
	if _, err := f.db.CreateModel(p.ID, "two", "own/two", nil); err != nil {
		t.Fatalf("CreateModel: %v", err)
	}

	page := f.body(t, f.get(t, "/admin/providers/"+itoa(p.ID)+"/models", session))
	for _, want := range []string{
		"own/one", "own/two", "reasoning (low, high)", "<h2>Available upstream</h2>", "</html>",
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("models page lacks %q: %s", want, page)
		}
	}
}

// TestExposeModelWithHeaders covers setting a model's headers on the expose
// form: the rows save with the alias, a reserved name refuses the exposure
// without creating it, and both expose forms offer the rows.
func TestExposeModelWithHeaders(t *testing.T) {
	f := newFixture(t)
	upstream := devServer(t)
	session, token := setupProviders(t, f, upstream)

	// The snapshot provider gives the page both expose forms: one per catalog
	// entry, plus the typed-ID card.
	resp := f.post(t, "/admin/providers", url.Values{
		"csrf_token": {token}, "dev_id": {"openrouter"}, "api_key": {"sk"},
	}, session)
	resp.Body.Close()
	providers, _ := f.db.ListProviders()
	p := providers[0]
	expose := "/admin/providers/" + itoa(p.ID) + "/models"

	resp = f.post(t, expose, url.Values{
		"csrf_token": {token}, "upstream_id": {"gw-model"}, "alias": {"gateway/model"},
		"header_name":  {"x-cmd-zdr", "x-tenant", ""},
		"header_value": {"1", "acme", ""},
	}, session)
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("expose status = %d, want 303", resp.StatusCode)
	}
	got, err := f.db.ModelByAlias("gateway/model")
	if err != nil {
		t.Fatalf("ModelByAlias: %v", err)
	}
	if len(got.ExtraHeaders) != 2 || got.ExtraHeaders["x-cmd-zdr"] != "1" || got.ExtraHeaders["x-tenant"] != "acme" {
		t.Fatalf("headers = %v, want both saved with the alias", got.ExtraHeaders)
	}

	// Goro sets the key itself, so the exposure is refused, not half-saved.
	resp = f.post(t, expose, url.Values{
		"csrf_token": {token}, "upstream_id": {"gw-model"}, "alias": {"gateway/other"},
		"header_name": {"authorization"}, "header_value": {"Bearer sk-other"},
	}, session)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("reserved header status = %d, want 400", resp.StatusCode)
	}
	if _, err := f.db.ModelByAlias("gateway/other"); err == nil {
		t.Fatal("refused exposure still created the alias")
	}

	// Each expose form carries its own rows, so headers need no second step:
	// two catalog entries and the typed-ID card on this page.
	page := f.body(t, f.get(t, expose, session))
	if n := strings.Count(page, `action="`+expose+`"`); n != 3 {
		t.Fatalf("expose forms = %d, want 3", n)
	}
	if n := strings.Count(page, `name="header_name"`); n < 3 {
		t.Fatalf("header rows = %d, want one on each expose form", n)
	}
}

// TestProviderPageShowsConfiguration covers the read-only provider page: what
// is configured, what it exposes, and where to change either.
func TestProviderPageShowsConfiguration(t *testing.T) {
	f := newFixture(t)
	upstream := devServer(t)
	session, token := setupProviders(t, f, upstream)

	resp := f.post(t, "/admin/providers", url.Values{
		"csrf_token": {token}, "name": {"Gateway"}, "slug": {"gateway"},
		"base_url": {upstream.URL}, "kind": {"openai"}, "api_key": {"sk-gw"},
	}, session)
	resp.Body.Close()
	providers, _ := f.db.ListProviders()
	p := providers[0]
	m, err := f.db.CreateModel(p.ID, "gw-model", "gateway/model", []string{"deepinfra"})
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	if err := f.db.SetModelReasoning(m.ID, true, []string{"low", "high"}); err != nil {
		t.Fatalf("SetModelReasoning: %v", err)
	}
	if err := f.db.SetModelExtraHeaders(m.ID, map[string]string{"x-cmd-zdr": "1"}); err != nil {
		t.Fatalf("SetModelExtraHeaders: %v", err)
	}

	// Traffic for this provider shows on its page; another provider's does not.
	admin, err := f.db.UserByUsername("admin")
	if err != nil {
		t.Fatalf("UserByUsername: %v", err)
	}
	cost := 0.25
	f.seedRequests(t, admin, m, 4, &cost)
	other, err := f.db.CreateProvider(storage.Provider{Name: "Elsewhere", Slug: "elsewhere",
		BaseURL: upstream.URL, Kind: "openai", APIKeyEnc: []byte{1}})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}
	elsewhere, err := f.db.CreateModel(other.ID, "elsewhere-model", "elsewhere/model", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	f.seedRequests(t, admin, elsewhere, 7, nil)

	view := "/admin/providers/" + itoa(p.ID)
	page := f.body(t, f.get(t, view, session))
	for _, want := range []string{
		"Gateway", "gateway", upstream.URL, "API key</span>set",
		"gateway/model", "reasoning (low, high)", "x-cmd-zdr: 1", "deepinfra",
		"/admin/providers/" + itoa(p.ID) + "/models", "/admin/providers/" + itoa(p.ID) + "/edit",
		`action="` + view + `/delete"`,                          // deleting lives here, behind this page
		"<svg", "Tokens by model", "32 / 8 / 0 / 20", "$1.0000", // this provider's traffic only
		"</html>", // the page must render to the end, not stop mid-row
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("provider page lacks %q: %s", want, page)
		}
	}
	assertChartGrid(t, page)
	if strings.Contains(page, "elsewhere/model") {
		t.Fatalf("provider page shows another provider's traffic: %s", page)
	}
	// The list entry leads here, so the page is reachable without the URL.
	list := f.body(t, f.get(t, "/admin/providers", session))
	if !strings.Contains(list, `href="`+view+`"`) {
		t.Fatalf("providers list does not link to the provider page: %s", list)
	}
	// The list is a way in, not a control panel: edit, models and delete all
	// live on the provider's own page.
	for _, unwanted := range []string{"/edit", "/models", "/delete"} {
		if strings.Contains(list, view+unwanted) {
			t.Fatalf("providers list still offers %q: %s", unwanted, list)
		}
	}

	resp = f.get(t, "/admin/providers/9999", session)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown provider status = %d, want 404", resp.StatusCode)
	}
}

// TestModelsPageHasUpstreamFilter covers the search hooks above the upstream
// list: a query box, a count, an empty note, and one data-model-id per
// upstream row, so client-side filtering can find rows by model ID.
func TestModelsPageHasUpstreamFilter(t *testing.T) {
	f := newFixture(t)
	upstream := devServer(t)
	session, token := setupProviders(t, f, upstream)

	resp := f.post(t, "/admin/providers", url.Values{
		"csrf_token": {token}, "dev_id": {"openrouter"}, "api_key": {"sk"},
	}, session)
	resp.Body.Close()
	providers, _ := f.db.ListProviders()

	page := f.body(t, f.get(t, "/admin/providers/"+itoa(providers[0].ID)+"/models", session))
	for _, want := range []string{
		`id="upstream-filter"`,
		`id="upstream-count"`,
		`id="upstream-empty"`,
		`data-model-id="z-ai/glm-4.6"`,
		`data-model-id="z-ai/glm-4.5"`,
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("models page lacks %q", want)
		}
	}
}

// TestValidateProviderSSRFRules pins the base-URL rules added for SSRF
// hardening: scheme allowlist, no credentials/fragment, and private or
// reserved literals refused unless the operator opted in. Loopback literals
// stay allowed (local gateways), at any setting.
func TestValidateProviderSSRFRules(t *testing.T) {
	cases := []struct {
		name         string
		baseURL      string
		allowPrivate bool
		wantErr      string // substring; "" means accepted
	}{
		{"ftp scheme", "ftp://api.example.com/v1", false, "http or https"},
		{"userinfo", "https://user:pass@api.example.com/v1", false, "credentials"},
		{"fragment", "https://api.example.com/v1#frag", false, "fragment"},
		{"rfc1918 literal", "http://192.168.1.10/v1", false, "private or reserved"},
		{"link-local metadata", "https://169.254.169.254/latest", false, "private or reserved"},
		{"ula literal", "https://[fd00::1]/v1", false, "private or reserved"},
		{"cgnat literal", "https://100.64.0.1/v1", false, "private or reserved"},
		{"private opted in", "http://192.168.1.10/v1", true, ""},
		{"loopback literal", "http://127.0.0.1:11434/v1", false, ""},
		{"localhost name", "http://localhost:11434/v1", false, ""},
		{"public https", "https://api.example.com/v1", false, ""},
	}
	for _, tc := range cases {
		got := validateProvider("n", "s", tc.baseURL, "openai", false, tc.allowPrivate)
		if tc.wantErr == "" && got != "" {
			t.Errorf("%s: validateProvider(%q) = %q, want accepted", tc.name, tc.baseURL, got)
		}
		if tc.wantErr != "" && !strings.Contains(got, tc.wantErr) {
			t.Errorf("%s: validateProvider(%q) = %q, want error containing %q", tc.name, tc.baseURL, got, tc.wantErr)
		}
	}
}
