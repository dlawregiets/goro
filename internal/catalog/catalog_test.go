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
