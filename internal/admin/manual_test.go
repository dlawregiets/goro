package admin

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dlawregiets/goro/internal/storage"
)

// TestManualModelsPageCachesUpstreamList covers the cost of every model action:
// each one redirects back to the models page, so that page must not fetch the
// provider's /models list on every view.
func TestManualModelsPageCachesUpstreamList(t *testing.T) {
	var modelsCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api.json":
			_, _ = io.WriteString(w, devSnapshot)
		case "/models":
			modelsCalls.Add(1)
			_, _ = io.WriteString(w, `{"data":[{"id":"own/model","context_length":4096}]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	f := newFixture(t)
	session, token := setupProviders(t, f, srv)
	resp := f.post(t, "/admin/providers", url.Values{
		"csrf_token": {token}, "name": {"Own"}, "slug": {"own"},
		"base_url": {srv.URL}, "kind": {"openai"}, "api_key": {"sk"},
	}, session)
	resp.Body.Close()
	providers, err := f.db.ListProviders()
	if err != nil || len(providers) != 1 {
		t.Fatalf("providers = %v, %v", providers, err)
	}
	page := "/admin/providers/" + itoa(providers[0].ID) + "/models"

	// The first view does not wait on the provider: it starts the fetch and asks
	// for a reload.
	body := f.body(t, f.get(t, page, session))
	if !strings.Contains(body, "model list is loading") {
		t.Fatalf("first models page lacks the loading notice: %s", body)
	}
	if strings.Contains(body, "No models listed for this provider") {
		t.Fatalf("first models page claims the list is empty while it loads: %s", body)
	}
	f.waitForManualList(t, providers[0].ID)

	// The next view renders the fetched list instead of calling out again.
	body = f.body(t, f.get(t, page, session))
	if !strings.Contains(body, "own/model") {
		t.Fatalf("second models page lacks the cached list: %s", body)
	}
	if strings.Contains(body, "model list is loading") {
		t.Fatalf("second models page still says the list is loading: %s", body)
	}
	if got := modelsCalls.Load(); got != 1 {
		t.Fatalf("/models fetched %d times across two views, want 1", got)
	}

	// An add matches the ID against the cached list instead of fetching again.
	// The limits typed on the form win over the list's, with a warm cache too.
	resp = f.post(t, page, url.Values{
		"csrf_token": {token}, "upstream_id": {"own/model"}, "alias": {"own/alias"},
		"context_length": {"99999"}, "max_output_tokens": {"77777"},
	}, session)
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("add model status = %d, want 303", resp.StatusCode)
	}
	if got := modelsCalls.Load(); got != 1 {
		t.Fatalf("/models fetched %d times including an add, want 1", got)
	}
	m, err := f.db.ModelByAlias("own/alias")
	if err != nil {
		t.Fatalf("ModelByAlias: %v", err)
	}
	if m.ContextLength != 99999 || m.MaxOutputTokens != 77777 {
		t.Fatalf("limits = %d/%d, want the typed 99999/77777", m.ContextLength, m.MaxOutputTokens)
	}
}

// TestManualModelsPageRefreshesPrices covers an exposed manual model whose
// stored prices predate the provider's /models list: the page re-reads the
// cached list's prices, so cached reads stop billing at the prompt price, while
// the reasoning and token limits the admin edited stay put.
func TestManualModelsPageRefreshesPrices(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api.json":
			_, _ = io.WriteString(w, devSnapshot)
		case "/models":
			_, _ = io.WriteString(w, `{"data":[{"id":"own/model","limit":{"context":4096,"output":1024},
				"cost":{"text":{"input":{"price":0.6,"cache":{"read":0.06}},"output":{"price":2.2}}}}]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	f := newFixture(t)
	session, _ := setupProviders(t, f, srv)
	p := seedProvider(t, f, storage.Provider{Name: "Own", Slug: "own", BaseURL: srv.URL, Kind: "openai"})
	m := seedExposed(t, f, p.ID, "own/model", "own/alias")
	// A second alias no list entry has filled yet: unknown limits and prices
	// are not an edit, so the snapshot may set them.
	unset, err := f.db.CreateModel(p.ID, "own/model", "own/unset", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}

	page := "/admin/providers/" + itoa(p.ID) + "/models"
	f.body(t, f.get(t, page, session))
	f.waitForManualList(t, p.ID)
	f.body(t, f.get(t, page, session))

	prices, err := f.db.PricesAt(m.ID, time.Now().UTC())
	if err != nil {
		t.Fatalf("PricesAt: %v", err)
	}
	if prices.Prompt != 0.6/1e6 || prices.CacheRead != 0.06/1e6 || !prices.CacheReadKnown {
		t.Fatalf("prices = %+v, want the /models snapshot with a known cache-read price", prices)
	}
	got, err := f.db.ModelByID(m.ID)
	if err != nil {
		t.Fatalf("ModelByID: %v", err)
	}
	if got.ContextLength != 64000 || got.MaxOutputTokens != 4096 {
		t.Fatalf("limits = %d/%d, want the edited 64000/4096", got.ContextLength, got.MaxOutputTokens)
	}
	if !got.Reasoning || len(got.ReasoningEffort) != 1 || got.ReasoningEffort[0] != "low" {
		t.Fatalf("reasoning = %v, effort = %v, want the edited low", got.Reasoning, got.ReasoningEffort)
	}
	filled, err := f.db.ModelByID(unset.ID)
	if err != nil {
		t.Fatalf("ModelByID: %v", err)
	}
	if filled.ContextLength != 4096 || filled.MaxOutputTokens != 1024 {
		t.Fatalf("limits = %d/%d, want the /models 4096/1024 for an unset row", filled.ContextLength, filled.MaxOutputTokens)
	}
}

// TestManualAddBeforeTheListLands covers the common first add: the models page
// is still loading its first /models fetch when the form posts. The add neither
// waits on the provider nor starts a second fetch, and the next page view fills
// the row's prices and limits from the list.
func TestManualAddBeforeTheListLands(t *testing.T) {
	var modelsCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api.json":
			_, _ = io.WriteString(w, devSnapshot)
		case "/models":
			modelsCalls.Add(1)
			_, _ = io.WriteString(w, `{"data":[{"id":"own/model","limit":{"context":4096,"output":1024},
				"cost":{"text":{"input":{"price":0.6},"output":{"price":2.2}}}}]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	f := newFixture(t)
	session, token := setupProviders(t, f, srv)
	p := seedProvider(t, f, storage.Provider{Name: "Own", Slug: "own", BaseURL: srv.URL, Kind: "openai"})
	page := "/admin/providers/" + itoa(p.ID) + "/models"

	// The first view starts the fetch and renders while it runs.
	f.body(t, f.get(t, page, session))
	resp := f.post(t, page, url.Values{
		"csrf_token": {token}, "upstream_id": {"own/model"}, "alias": {"own/alias"},
	}, session)
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("add model status = %d, want 303", resp.StatusCode)
	}
	if got := modelsCalls.Load(); got != 1 {
		t.Fatalf("/models fetched %d times, want the page's single fetch", got)
	}

	// The list lands, and the next view snapshots it onto the new row.
	f.waitForManualList(t, p.ID)
	f.body(t, f.get(t, page, session))

	m, err := f.db.ModelByAlias("own/alias")
	if err != nil {
		t.Fatalf("ModelByAlias: %v", err)
	}
	prices, err := f.db.PricesAt(m.ID, time.Now().UTC())
	if err != nil {
		t.Fatalf("PricesAt: %v", err)
	}
	if prices.Prompt != 0.6/1e6 || prices.Completion != 2.2/1e6 || !prices.Known {
		t.Fatalf("prices = %+v, want the /models snapshot", prices)
	}
	if m.ContextLength != 4096 || m.MaxOutputTokens != 1024 {
		t.Fatalf("limits = %d/%d, want the /models 4096/1024", m.ContextLength, m.MaxOutputTokens)
	}
}

// TestManualAddNeverFetchesTheModels covers an add posted before the provider's
// models page was ever opened: it must not fetch the list (that used to stall
// the POST), and the next page view fills the prices from the list while the
// token limits the admin typed stay put.
func TestManualAddNeverFetchesTheModels(t *testing.T) {
	var modelsCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api.json":
			_, _ = io.WriteString(w, devSnapshot)
		case "/models":
			modelsCalls.Add(1)
			_, _ = io.WriteString(w, `{"data":[{"id":"own/model","limit":{"context":4096,"output":1024},
				"cost":{"text":{"input":{"price":0.6},"output":{"price":2.2}}}}]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	f := newFixture(t)
	session, token := setupProviders(t, f, srv)
	p := seedProvider(t, f, storage.Provider{Name: "Own", Slug: "own", BaseURL: srv.URL, Kind: "openai"})
	page := "/admin/providers/" + itoa(p.ID) + "/models"

	resp := f.post(t, page, url.Values{
		"csrf_token": {token}, "upstream_id": {"own/model"}, "alias": {"own/alias"},
		"context_length": {"99999"}, "max_output_tokens": {"77777"},
	}, session)
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("add model status = %d, want 303", resp.StatusCode)
	}
	if got := modelsCalls.Load(); got != 0 {
		t.Fatalf("add fetched /models %d times with no cached list, want 0", got)
	}
	m, err := f.db.ModelByAlias("own/alias")
	if err != nil {
		t.Fatalf("ModelByAlias: %v", err)
	}
	if m.ContextLength != 99999 || m.MaxOutputTokens != 77777 {
		t.Fatalf("limits = %d/%d, want the typed 99999/77777", m.ContextLength, m.MaxOutputTokens)
	}

	f.body(t, f.get(t, page, session))
	f.waitForManualList(t, p.ID)
	f.body(t, f.get(t, page, session))

	prices, err := f.db.PricesAt(m.ID, time.Now().UTC())
	if err != nil {
		t.Fatalf("PricesAt: %v", err)
	}
	if prices.Prompt != 0.6/1e6 || prices.Completion != 2.2/1e6 || !prices.Known {
		t.Fatalf("prices = %+v, want the list's prices on the next view", prices)
	}
	got, err := f.db.ModelByID(m.ID)
	if err != nil {
		t.Fatalf("ModelByID: %v", err)
	}
	if got.ContextLength != 99999 || got.MaxOutputTokens != 77777 {
		t.Fatalf("limits = %d/%d, want the typed 99999/77777 kept", got.ContextLength, got.MaxOutputTokens)
	}
}

// TestProviderEditDropsTheStaleModelList covers the /models cache across an
// edit: a new base URL drops the old host's list so the next view fetches the
// new one, and a name-only save keeps the warm list.
func TestProviderEditDropsTheStaleModelList(t *testing.T) {
	models := func(calls *atomic.Int32, payload string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api.json":
				_, _ = io.WriteString(w, devSnapshot)
			case "/models":
				calls.Add(1)
				_, _ = io.WriteString(w, payload)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}
	}
	var oldCalls, newCalls atomic.Int32
	old := httptest.NewServer(models(&oldCalls, `{"data":[{"id":"own/old",
		"cost":{"text":{"input":{"price":0.6},"output":{"price":2.2}}}}]}`))
	t.Cleanup(old.Close)
	fresh := httptest.NewServer(models(&newCalls, `{"data":[{"id":"own/new",
		"cost":{"text":{"input":{"price":5},"output":{"price":2.2}}}}]}`))
	t.Cleanup(fresh.Close)

	f := newFixture(t)
	session, token := setupProviders(t, f, old)
	p := seedProvider(t, f, storage.Provider{Name: "Own", Slug: "own", BaseURL: old.URL, Kind: "openai"})
	page := "/admin/providers/" + itoa(p.ID) + "/models"

	// Warm the list from the old base URL.
	f.body(t, f.get(t, page, session))
	f.waitForManualList(t, p.ID)
	if body := f.body(t, f.get(t, page, session)); !strings.Contains(body, "own/old") {
		t.Fatalf("warmed page lacks the old list: %s", body)
	}
	if got := oldCalls.Load(); got != 1 {
		t.Fatalf("old host fetched %d times, want 1", got)
	}

	// Pointing the provider at another host drops the cached list.
	edit := func(baseURL, name string) {
		t.Helper()
		resp := f.post(t, "/admin/providers/"+itoa(p.ID), url.Values{
			"csrf_token": {token}, "name": {name}, "slug": {"own"},
			"base_url": {baseURL}, "kind": {"openai"},
		}, session)
		resp.Body.Close()
		if resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("edit status = %d, want 303", resp.StatusCode)
		}
	}
	edit(fresh.URL, "Own")
	if body := f.body(t, f.get(t, page, session)); !strings.Contains(body, "model list is loading") {
		t.Fatalf("page after the edit still serves the old list: %s", body)
	}
	f.waitForManualList(t, p.ID)
	if body := f.body(t, f.get(t, page, session)); !strings.Contains(body, "own/new") {
		t.Fatalf("page after the edit lacks the new list: %s", body)
	}
	if got := newCalls.Load(); got != 1 {
		t.Fatalf("new host fetched %d times, want 1", got)
	}
	if got := oldCalls.Load(); got != 1 {
		t.Fatalf("old host fetched %d times after the edit, want 1", got)
	}

	// A model added now is priced from the new host's list.
	resp := f.post(t, page, url.Values{
		"csrf_token": {token}, "upstream_id": {"own/new"}, "alias": {"own/alias"},
	}, session)
	resp.Body.Close()
	m, err := f.db.ModelByAlias("own/alias")
	if err != nil {
		t.Fatalf("ModelByAlias: %v", err)
	}
	prices, err := f.db.PricesAt(m.ID, time.Now().UTC())
	if err != nil {
		t.Fatalf("PricesAt: %v", err)
	}
	if prices.Prompt != 5e-6 || !prices.Known {
		t.Fatalf("prices = %+v, want the new host's 5e-06", prices)
	}

	// A rename cannot change what /models returns, so the list stays warm.
	edit(fresh.URL, "Own renamed")
	if body := f.body(t, f.get(t, page, session)); !strings.Contains(body, "own/new") {
		t.Fatalf("rename dropped the cached list: %s", body)
	}
	if got := newCalls.Load(); got != 1 {
		t.Fatalf("new host fetched %d times after a rename, want 1", got)
	}
}

// waitForManualList waits for the page's background /models fetch to finish,
// so the next view renders the list instead of the loading notice.
func (f *fixture) waitForManualList(t *testing.T, providerID int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, _, ok := f.admin.manual.get(providerID); ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the provider's /models fetch did not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestManualListCachesFailure covers a provider that answers with an error: the
// message is shown, and a second page view does not hit it again within the
// retry floor.
func TestManualListCachesFailure(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"message":"bad key"}}`)
	}))
	t.Cleanup(srv.Close)

	var list manualList
	for range 2 {
		err := list.refresh(t.Context(), 1, srv.URL, "sk-wrong", false)
		if err == nil {
			t.Fatal("refresh of a failing provider returned no error")
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("failing /models fetched %d times, want 1 within the retry floor", got)
	}
	if _, err, ok := list.get(1); !ok || err == nil {
		t.Fatal("get returned no recorded error after a failed fetch")
	}
}
