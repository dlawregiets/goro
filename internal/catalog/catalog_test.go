package catalog

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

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

func TestListModelsOpenRouter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/models" {
			t.Errorf("path = %q, want /api/v1/models", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer sk-test" {
			t.Errorf("Authorization = %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[
			{"id":"deepseek/deepseek-chat","name":"DeepSeek V3","context_length":163840,
			 "top_provider":{"context_length":163840,"max_completion_tokens":128000},
			 "pricing":{"prompt":"0.000000256","completion":"0.000000712","input_cache_read":"0.0000000256"}},
			{"id":"free/model","context_length":8192}
		]}`))
	}))
	defer srv.Close()

	models, err := ListModels(t.Context(), srv.URL+"/api/v1", "sk-test")
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	if len(models) != 2 {
		t.Fatalf("len = %d, want 2", len(models))
	}

	got := models[0]
	if got.ID != "deepseek/deepseek-chat" || got.ContextLength != 163840 || got.MaxOutputTokens != 128000 {
		t.Fatalf("model = %+v", got)
	}
	want := storage.Prices{Prompt: 0.000000256, Completion: 0.000000712, CacheRead: 0.0000000256,
		Known: true, CacheReadKnown: true}
	if got.Prices != want {
		t.Fatalf("prices = %+v, want %+v", got.Prices, want)
	}
	if models[1].Prices != (storage.Prices{}) {
		t.Fatalf("model without pricing = %+v, want zero prices", models[1].Prices)
	}
	if models[1].MaxOutputTokens != 0 {
		t.Fatalf("model without top_provider = %d output tokens, want 0", models[1].MaxOutputTokens)
	}
}

func TestListModelsPlainOpenAI(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"gpt-x","object":"model","owned_by":"system"}]}`))
	}))
	defer srv.Close()

	models, err := ListModels(t.Context(), srv.URL, "sk-test")
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	if len(models) != 1 || models[0].ID != "gpt-x" {
		t.Fatalf("models = %+v", models)
	}
	if models[0].Prices != (storage.Prices{}) {
		t.Fatalf("prices = %+v, want zero", models[0].Prices)
	}
}

// TestListModelsModelsDevCost covers the pricing shape gateways such as
// OpenCode publish: dollars per million tokens under cost.text.
func TestListModelsModelsDevCost(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"object":"list","data":[
			{"id":"glm-5.3","object":"model","limit":{"context":1000000,"output":131072},
			 "cost":{"text":{"input":{"price":1.4,"cache":{"read":0.26}},"output":{"price":4.4}}}}
		]}`))
	}))
	defer srv.Close()

	models, err := ListModels(t.Context(), srv.URL, "")
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	want := storage.Prices{Prompt: 1.4e-6, Completion: 4.4e-6, CacheRead: 2.6e-7, Known: true}
	if len(models) != 1 || models[0].Prices != want {
		t.Fatalf("prices = %+v, want %+v", models[0].Prices, want)
	}
}

// TestListModelsDeepSeekShape covers DeepSeek, which names its limits
// context_window and max_output_tokens (per the List Models API reference).
func TestListModelsDeepSeekShape(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"object":"list","data":[
			{"id":"deepseek-flash","object":"model","owned_by":"deepseek","name":"DeepSeek-V4.1-Flash",
			 "context_window":1048576,"max_output_tokens":393216}
		]}`))
	}))
	defer srv.Close()

	models, err := ListModels(t.Context(), srv.URL, "sk-test")
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	if len(models) != 1 || models[0].ContextLength != 1048576 || models[0].MaxOutputTokens != 393216 {
		t.Fatalf("models = %+v, want 1048576/393216", models)
	}
}

// TestListModelsLimitShape covers models.dev-shaped gateways such as OpenCode,
// which report limits as limit.context and limit.output.
func TestListModelsLimitShape(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"object":"list","data":[
			{"id":"glm-5.3","object":"model","owned_by":"opencode","limit":{"context":1000000,"output":131072}}
		]}`))
	}))
	defer srv.Close()

	models, err := ListModels(t.Context(), srv.URL, "")
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	if len(models) != 1 || models[0].ContextLength != 1000000 || models[0].MaxOutputTokens != 131072 {
		t.Fatalf("models = %+v, want 1000000/131072", models)
	}
}

func TestListModelsErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"bad key"}}`))
	}))
	defer srv.Close()

	if _, err := ListModels(t.Context(), srv.URL, "bad"); err == nil {
		t.Fatal("ListModels accepted a 401")
	}

	if _, err := ListModels(t.Context(), "http://127.0.0.1:1", ""); err == nil {
		t.Fatal("ListModels accepted an unreachable base URL")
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

// TestCatalogPricePresence covers the distinction the cost math needs: an
// explicit "0" price is known-free, an absent field is unknown, and a model
// without any pricing block is entirely unknown.
func TestCatalogPricePresence(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":[
			{"id":"explicit-zero-cache","pricing":{"prompt":"0.000001","completion":"0.000002","input_cache_read":"0"}},
			{"id":"no-cache-field","pricing":{"prompt":"0.000001","completion":"0.000002"}},
			{"id":"free-model","pricing":{"prompt":"0","completion":"0"}},
			{"id":"no-pricing"}
		]}`))
	}))
	defer srv.Close()

	models, err := ListModels(t.Context(), srv.URL, "")
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	if len(models) != 4 {
		t.Fatalf("len = %d, want 4", len(models))
	}

	if p := models[0].Prices; !p.Known || !p.CacheReadKnown {
		t.Fatalf("explicit zero cache: %+v, want known and cache-known", p)
	}
	if p := models[1].Prices; !p.Known || p.CacheReadKnown {
		t.Fatalf("missing cache field: %+v, want known without cache-known", p)
	}
	if p := models[2].Prices; !p.Known {
		t.Fatalf("all-zero published price: %+v, want known (a real free model)", p)
	}
	if p := models[3].Prices; p.Known {
		t.Fatalf("no pricing block: %+v, want unknown", p)
	}
}

// TestListModelsDoesNotFollowRedirects pins the egress boundary of the standing
// catalog path: a redirecting provider must not be able to aim goro's model
// listing at another server.
func TestListModelsDoesNotFollowRedirects(t *testing.T) {
	var reached atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.Store(true)
		_, _ = w.Write([]byte(`{"data":[{"id":"reached"}]}`))
	}))
	t.Cleanup(target.Close)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", target.URL+"/models")
		w.WriteHeader(http.StatusFound)
	}))
	t.Cleanup(srv.Close)

	if _, err := ListModels(t.Context(), srv.URL, ""); err == nil || reached.Load() {
		t.Fatalf("redirect followed: err = %v, target reached = %v", err, reached.Load())
	}
}
