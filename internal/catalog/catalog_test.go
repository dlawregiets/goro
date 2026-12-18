package catalog

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/dlawregiets/goro/internal/netguard"
	"github.com/dlawregiets/goro/internal/storage"
)

// TestSnippetKeepsValidUTF8 covers the error summary cut: a byte-offset cut can
// split a multi-byte character, leaving a broken rune in the UI message.
func TestSnippetKeepsValidUTF8(t *testing.T) {
	body := []byte(strings.Repeat("a", 199) + "€")
	got := snippet(body)
	if !utf8.ValidString(got) {
		t.Fatalf("snippet produced invalid UTF-8: %q", got)
	}
}

// TestListModelsReadsProviderShapes covers a manually entered provider's
// /models endpoint: the API key goes in the Authorization header, OpenRouter
// per-token pricing and token limits are read, and models.dev-shaped cost
// blocks and alternate limit names are accepted.
func TestListModelsReadsProviderShapes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/models" {
			t.Errorf("path = %q, want /api/v1/models", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer sk-test" {
			t.Errorf("Authorization = %q, want the provider key", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[
			{"id":"openrouter/model","context_length":163840,
			 "top_provider":{"max_completion_tokens":128000},
			 "pricing":{"prompt":"0.000000256","completion":"0.000000712","input_cache_read":"0.0000000256"}},
			{"id":"deepseek/model","context_window":1048576,"max_output_tokens":393216},
			{"id":"opencode/model","limit":{"context":1000000,"output":131072},
			 "cost":{"text":{"input":{"price":1.4,"cache":{"read":0.26}},"output":{"price":4.4}}}},
			{"id":"plain/model"}
		]}`))
	}))
	defer srv.Close()

	models, err := ListModels(t.Context(), srv.URL+"/api/v1", "sk-test")
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	if len(models) != 4 {
		t.Fatalf("len = %d, want 4", len(models))
	}
	byID := make(map[string]DevModel, len(models))
	for _, m := range models {
		byID[m.ID] = m
	}

	openrouter := byID["openrouter/model"]
	if openrouter.ContextLength != 163840 || openrouter.MaxOutputTokens != 128000 {
		t.Fatalf("openrouter limits = %d/%d", openrouter.ContextLength, openrouter.MaxOutputTokens)
	}
	want := storage.Prices{Prompt: 0.000000256, Completion: 0.000000712, CacheRead: 0.0000000256,
		Known: true, CacheReadKnown: true}
	if openrouter.Prices != want {
		t.Fatalf("openrouter prices = %+v, want %+v", openrouter.Prices, want)
	}
	if m := byID["deepseek/model"]; m.ContextLength != 1048576 || m.MaxOutputTokens != 393216 {
		t.Fatalf("deepseek limits = %d/%d", m.ContextLength, m.MaxOutputTokens)
	}
	if m := byID["opencode/model"]; m.ContextLength != 1000000 || m.MaxOutputTokens != 131072 {
		t.Fatalf("opencode limits = %d/%d", m.ContextLength, m.MaxOutputTokens)
	}
	cost := byID["opencode/model"].Prices
	if cost.Prompt != 1.4e-6 || cost.Completion != 4.4e-6 || cost.CacheRead != 2.6e-7 ||
		!cost.Known || !cost.CacheReadKnown {
		t.Fatalf("opencode cost prices = %+v, want a published cache-read price", cost)
	}
	if plain := byID["plain/model"].Prices; plain != (storage.Prices{}) {
		t.Fatalf("plain/model prices = %+v, want unknown", plain)
	}
}

// TestListModelsErrorsAndNoRedirect covers the provider fetch boundaries: a
// non-2xx fails, and a redirecting provider is not followed.
func TestListModelsErrorsAndNoRedirect(t *testing.T) {
	var reached atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.Store(true)
		_, _ = w.Write([]byte(`{"data":[{"id":"reached"}]}`))
	}))
	t.Cleanup(target.Close)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/models":
			w.Header().Set("Location", target.URL+"/models")
			w.WriteHeader(http.StatusFound)
		case "/bad/models":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"bad key"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	if _, err := ListModels(t.Context(), srv.URL, "sk"); err == nil || reached.Load() {
		t.Fatalf("redirect: err = %v, reached = %v, want error and no follow", err, reached.Load())
	}
	if _, err := ListModels(t.Context(), srv.URL+"/bad", "sk"); err == nil {
		t.Fatal("ListModels accepted a 401")
	}
}

func TestOpenRouterEndpoints(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if want := "/api/v1/models/deepseek/deepseek-chat/endpoints"; r.URL.Path != want {
			t.Errorf("path = %q, want %q", r.URL.Path, want)
		}
		_, _ = w.Write([]byte(`{"data":{"id":"deepseek/deepseek-chat","endpoints":[
			{"name":"DeepInfra | deepseek/deepseek-chat-v3","provider_name":"DeepInfra","tag":"deepinfra/fp4/flex",
			 "context_length":163840,"pricing":{"prompt":"0.000000256","completion":"0.000000712"},
			 "throughput_last_30m":42.5},
			{"name":"StreamLake","provider_name":"StreamLake","tag":"streamlake",
			 "context_length":128000,"pricing":{"prompt":"0.0000002574","completion":"0.0000010287"},
			 "throughput_last_30m":null}
		]}}`))
	}))
	defer srv.Close()

	endpoints, err := OpenRouterEndpointsAt(t.Context(), srv.URL+"/api/v1", "deepseek/deepseek-chat")
	if err != nil {
		t.Fatalf("OpenRouterEndpointsAt: %v", err)
	}
	if len(endpoints) != 2 {
		t.Fatalf("len = %d, want 2", len(endpoints))
	}

	first := endpoints[0]
	if first.ProviderSlug != "deepinfra" || first.ProviderName != "DeepInfra" {
		t.Fatalf("first endpoint = %+v, want slug deepinfra", first)
	}
	if first.ContextLength != 163840 {
		t.Fatalf("ContextLength = %d", first.ContextLength)
	}
	if first.Prices.Prompt != 0.000000256 || first.Prices.Completion != 0.000000712 {
		t.Fatalf("prices = %+v", first.Prices)
	}
	if first.Throughput == nil || *first.Throughput != 42.5 {
		t.Fatalf("Throughput = %v, want 42.5", first.Throughput)
	}

	if endpoints[1].ProviderSlug != "streamlake" {
		t.Fatalf("second slug = %q", endpoints[1].ProviderSlug)
	}
	if endpoints[1].Throughput != nil {
		t.Fatalf("null throughput decoded as %v, want nil", *endpoints[1].Throughput)
	}
}

func TestOpenRouterEndpointsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"message":"not found"}}`))
	}))
	defer srv.Close()

	if _, err := OpenRouterEndpointsAt(t.Context(), srv.URL, "nope/nope"); err == nil {
		t.Fatal("OpenRouterEndpointsAt accepted a 404")
	}
}

// TestEndpointPricePresence covers the distinction the cost math needs: an
// explicit "0" price is known-free, an absent field is unknown, and an endpoint
// without any pricing block is entirely unknown.
func TestEndpointPricePresence(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":{"endpoints":[
			{"tag":"a","pricing":{"prompt":"0.000001","completion":"0.000002","input_cache_read":"0","input_cache_write":"0.000003"}},
			{"tag":"b","pricing":{"prompt":"0.000001","completion":"0.000002"}},
			{"tag":"c","pricing":{"prompt":"0","completion":"0"}},
			{"tag":"d"}
		]}}`))
	}))
	defer srv.Close()

	endpoints, err := OpenRouterEndpointsAt(t.Context(), srv.URL, "m")
	if err != nil {
		t.Fatalf("OpenRouterEndpointsAt: %v", err)
	}
	if len(endpoints) != 4 {
		t.Fatalf("len = %d, want 4", len(endpoints))
	}

	if p := endpoints[0].Prices; !p.Known || !p.CacheReadKnown || !p.CacheWriteKnown || p.CacheWrite != 0.000003 {
		t.Fatalf("explicit cache prices: %+v, want known read-free and write 0.000003", p)
	}
	if p := endpoints[1].Prices; !p.Known || p.CacheReadKnown || p.CacheWriteKnown {
		t.Fatalf("missing cache fields: %+v, want known without cache-known", p)
	}
	if p := endpoints[2].Prices; !p.Known {
		t.Fatalf("all-zero published price: %+v, want known (a real free model)", p)
	}
	if p := endpoints[3].Prices; p.Known {
		t.Fatalf("no pricing block: %+v, want unknown", p)
	}
}

// TestDevSnapshotDoesNotFollowRedirects pins the egress boundary of the
// standing snapshot refresh: a redirecting models.dev must not be able to aim
// goro's snapshot fetch at another server.
func TestDevSnapshotDoesNotFollowRedirects(t *testing.T) {
	var reached atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.Store(true)
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(target.Close)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", target.URL+"/api.json")
		w.WriteHeader(http.StatusFound)
	}))
	t.Cleanup(srv.Close)

	if err := NewDevSource(srv.URL + "/api.json").Refresh(t.Context()); err == nil || reached.Load() {
		t.Fatalf("redirect followed: err = %v, target reached = %v", err, reached.Load())
	}
}

func TestEscapeModelPath(t *testing.T) {
	cases := map[string]string{
		"deepseek/deepseek-chat": "deepseek/deepseek-chat",
		"a/../b":                 "a/%2E%2E/b",
		"a/./b":                  "a/%2E/b",
		"a b/c?d":                "a%20b/c%3Fd",
	}
	for in, want := range cases {
		if got := escapeModelPath(in); got != want {
			t.Errorf("escapeModelPath(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestGetJSONRefusesPrivateLiteral pins the catalog transport wiring: a
// private-literal URL must fail closed with ErrBlocked instead of dialing.
func TestGetJSONRefusesPrivateLiteral(t *testing.T) {
	var out any
	err := getJSON(context.Background(), "http://192.168.0.1:9/api.json", "", &out)
	if !errors.Is(err, netguard.ErrBlocked) {
		t.Fatalf("getJSON private literal: err = %v, want ErrBlocked", err)
	}
}
