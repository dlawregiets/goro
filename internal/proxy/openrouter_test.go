package proxy

import (
	"bytes"
	"encoding/json/v2"
	"net/http"
	"testing"

	"github.com/dlawregiets/goro/internal/storage"
)

func TestOpenRouterProviderAllowlist(t *testing.T) {
	f := newFixture(t)
	u := newUpstream(t, http.StatusOK, upstreamOK)

	sealed, err := f.p.cipher.Seal([]byte("sk-or"))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	or, err := f.db.CreateProvider(storage.Provider{Name: "OpenRouter", Slug: "openrouter", BaseURL: u.URL, Kind: "openrouter", APIKeyEnc: sealed})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}
	plain, err := f.db.CreateProvider(storage.Provider{Name: "Plain", Slug: "plain", BaseURL: u.URL, Kind: "openai", APIKeyEnc: sealed})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}

	if _, err := f.db.CreateModel(or.ID, "deepseek/deepseek-chat", "openrouter/deepseek", []string{"deepinfra"}); err != nil {
		t.Fatalf("CreateModel openrouter: %v", err)
	}
	if _, err := f.db.CreateModel(or.ID, "deepseek/deepseek-chat", "openrouter/any", nil); err != nil {
		t.Fatalf("CreateModel no allowlist: %v", err)
	}
	if _, err := f.db.CreateModel(plain.ID, "m", "plain/m", []string{"deepinfra"}); err != nil {
		t.Fatalf("CreateModel plain: %v", err)
	}

	tests := map[string]struct {
		model     string
		wantRoute bool
	}{
		"openrouter with allowlist":  {"openrouter/deepseek", true},
		"openrouter without":         {"openrouter/any", false},
		"openai kind with allowlist": {"plain/m", false},
	}
	for name, tc := range tests {
		u.gotBody = nil
		resp, err := f.post(t, "/v1/chat/completions", `{"model":"`+tc.model+`","messages":[]}`)
		if err != nil {
			t.Fatalf("%s: post: %v", name, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status = %d", name, resp.StatusCode)
		}

		var payload struct {
			Provider *struct {
				Only           []string `json:"only"`
				AllowFallbacks *bool    `json:"allow_fallbacks"`
			} `json:"provider"`
		}
		if err := json.Unmarshal(u.gotBody, &payload); err != nil {
			t.Fatalf("%s: decode upstream body: %v", name, err)
		}

		if !tc.wantRoute {
			if payload.Provider != nil {
				t.Fatalf("%s: unexpected provider routing injected: %s", name, u.gotBody)
			}
			continue
		}
		if payload.Provider == nil {
			t.Fatalf("%s: no provider routing injected: %s", name, u.gotBody)
		}
		if len(payload.Provider.Only) != 1 || payload.Provider.Only[0] != "deepinfra" {
			t.Fatalf("%s: only = %v, want [deepinfra]", name, payload.Provider.Only)
		}
		if payload.Provider.AllowFallbacks == nil || *payload.Provider.AllowFallbacks {
			t.Fatalf("%s: allow_fallbacks = %v, want false", name, payload.Provider.AllowFallbacks)
		}
	}
}

// TestClientModelFallbackStripped covers model authorization: a client can
// request an allowed alias while smuggling an unexposed OpenRouter fallback
// through the top-level models or fallbacks fields. Both must be stripped so
// the only model OpenRouter can serve is the one Goro exposed.
func TestClientModelFallbackStripped(t *testing.T) {
	f := newFixture(t)
	u := newUpstream(t, http.StatusOK, upstreamOK)

	sealed, err := f.p.cipher.Seal([]byte("sk-or"))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	or, err := f.db.CreateProvider(storage.Provider{Name: "OpenRouter", Slug: "openrouter", BaseURL: u.URL, Kind: "openrouter", APIKeyEnc: sealed})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}
	if _, err := f.db.CreateModel(or.ID, "deepseek/deepseek-chat", "openrouter/deepseek", nil); err != nil {
		t.Fatalf("CreateModel: %v", err)
	}

	resp, err := f.post(t, "/v1/chat/completions",
		`{"model":"openrouter/deepseek","messages":[],`+
			`"models":["deepseek/deepseek-chat","hidden/fallback-model"],`+
			`"fallbacks":["hidden/fallback-model"]}`)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	if bytes.Contains(u.gotBody, []byte("hidden/fallback-model")) {
		t.Fatalf("unexposed fallback model reached the upstream: %s", u.gotBody)
	}
	for _, field := range []string{`"models"`, `"fallbacks"`} {
		if bytes.Contains(u.gotBody, []byte(field)) {
			t.Fatalf("upstream body still carries %s: %s", field, u.gotBody)
		}
	}
}
