package admin

import (
	"net/url"
	"strings"
	"testing"
)

func TestFlashMapping(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "pw")
	session := f.login(t, "admin", "pw")

	cases := map[string]string{
		"provider-added":   "Provider added.",
		"provider-updated": "Provider saved.",
		"provider-deleted": "Provider deleted.",
		"unknown-code":     "",
		"":                 "",
	}
	for code, want := range cases {
		page := f.body(t, f.get(t, "/admin/providers?ok="+code, session))
		switch {
		case want == "" && strings.Contains(page, `class="flash"`):
			t.Fatalf("%q: rendered a flash for an unknown code", code)
		case want != "" && !strings.Contains(page, want):
			t.Fatalf("%q: flash %q missing from page", code, want)
		}
	}
}

func TestMutationsRedirectWithFlashCode(t *testing.T) {
	f := newFixture(t)
	upstream := catalogServer(t)
	f.admin.openRouterBase = upstream.URL
	session, token := setupProviders(t, f)

	resp := f.post(t, "/admin/providers", url.Values{
		"csrf_token": {token}, "name": {"Up"}, "slug": {"up"},
		"base_url": {upstream.URL}, "kind": {"openai"}, "api_key": {"sk"},
	}, session)
	defer resp.Body.Close()
	if got, want := resp.Header.Get("Location"), "/admin/providers?ok=provider-added"; got != want {
		t.Fatalf("Location = %q, want %q", got, want)
	}

	follow := f.body(t, f.get(t, "/admin/providers?ok=provider-added", session))
	if !strings.Contains(follow, "Provider added.") {
		t.Fatalf("flash missing after following the redirect: %s", follow)
	}
}
