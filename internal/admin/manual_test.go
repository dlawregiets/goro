package admin

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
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

	// The first view waits once for the list, so the page has models to pick
	// from.
	body := f.body(t, f.get(t, page, session))
	if !strings.Contains(body, "own/model") {
		t.Fatalf("first models page lacks the upstream list: %s", body)
	}
	if got := modelsCalls.Load(); got != 1 {
		t.Fatalf("first view fetched /models %d times, want 1", got)
	}

	// A later view renders the cached list instead of calling out again.
	body = f.body(t, f.get(t, page, session))
	if !strings.Contains(body, "own/model") {
		t.Fatalf("second models page lacks the cached list: %s", body)
	}
	if got := modelsCalls.Load(); got != 1 {
		t.Fatalf("/models fetched %d times across two views, want 1", got)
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
