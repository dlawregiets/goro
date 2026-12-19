package catalog

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dlawregiets/goro/internal/storage"
)

// devFixture is a snapshot shaped like models.dev's api.json: two usable
// providers, one without an api base URL and one on a native SDK.
const devFixture = `{
  "openrouter": {"id":"openrouter","name":"OpenRouter","api":"https://openrouter.ai/api/v1",
    "npm":"@openrouter/ai-sdk-provider",
    "models":{
      "z-ai/glm-4.6":{"id":"z-ai/glm-4.6","reasoning":true,"temperature":false,
        "reasoning_options":[{"type":"toggle"}],
        "limit":{"context":200000,"output":131072},
        "cost":{"input":0.6,"output":2.2}},
      "free/model":{"id":"free/model","limit":{"context":8000,"output":2000},
        "cost":{"input":0,"output":0,"cache_read":0}}
    }},
  "deepseek": {"id":"deepseek","name":"DeepSeek","api":"https://api.deepseek.com",
    "npm":"@ai-sdk/openai-compatible",
    "models":{
      "deepseek-chat":{"id":"deepseek-chat","reasoning":true,"temperature":true,
        "reasoning_options":[{"type":"effort","values":["low","medium","high"]}],
        "limit":{"context":128000,"output":8192},
        "cost":{"input":0.28,"output":0.42,"cache_read":0.028,"cache_write":0.35}},
      "no-price":{"id":"no-price","limit":{"context":4096,"output":1024}}
    }},
  "groq": {"id":"groq","name":"Groq","npm":"@ai-sdk/groq",
    "models":{"llama":{"id":"llama","limit":{"context":8192,"output":1024}}}},
  "native": {"id":"native","name":"Native","api":"https://example.test/v1","npm":"@ai-sdk/anthropic",
    "models":{"claude":{"id":"claude","limit":{"context":1000,"output":100}}}}
}`

// devServer serves a snapshot shaped like models.dev's api.json and counts hits.
func devServer(t *testing.T, hits *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(devFixture))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// devModelByID looks one model up in a provider's decoded list.
func devModelByID(t *testing.T, models []DevModel, id string) DevModel {
	t.Helper()
	for _, m := range models {
		if m.ID == id {
			return m
		}
	}
	t.Fatalf("model %q not in %+v", id, models)
	return DevModel{}
}

func TestDevSourceFiltersAndDecodes(t *testing.T) {
	var hits atomic.Int32
	src := NewDevSource(devServer(t, &hits).URL)
	if err := src.Refresh(t.Context()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}

	providers := src.Providers()
	if len(providers) != 2 || providers[0].Name != "DeepSeek" || providers[1].Name != "OpenRouter" {
		t.Fatalf("providers = %+v, want DeepSeek and OpenRouter sorted by name", providers)
	}
	if _, ok := src.Provider("groq"); ok {
		t.Fatal("groq has no api base URL and must be filtered out")
	}
	if _, ok := src.Provider("native"); ok {
		t.Fatal("native-SDK provider must be filtered out")
	}

	deepseek, ok := src.Provider("deepseek")
	if !ok {
		t.Fatal("deepseek missing from snapshot")
	}
	if deepseek.Kind() != "openai" {
		t.Fatalf("deepseek kind = %q, want openai", deepseek.Kind())
	}
	openrouter, ok := src.Provider("openrouter")
	if !ok {
		t.Fatal("openrouter missing from snapshot")
	}
	if openrouter.Kind() != "openrouter" || openrouter.API != "https://openrouter.ai/api/v1" {
		t.Fatalf("openrouter = %+v, want openrouter kind and its api", openrouter)
	}

	if len(deepseek.Models) != 2 || deepseek.Models[0].ID != "deepseek-chat" || deepseek.Models[1].ID != "no-price" {
		t.Fatalf("deepseek models = %+v, want sorted by id", deepseek.Models)
	}

	chat := devModelByID(t, deepseek.Models, "deepseek-chat")
	want := storage.Prices{
		Prompt: 0.28 / 1e6, Completion: 0.42 / 1e6, CacheRead: 0.028 / 1e6, CacheWrite: 0.35 / 1e6,
		Known: true, CacheReadKnown: true, CacheWriteKnown: true,
	}
	if chat.Prices != want {
		t.Fatalf("deepseek-chat prices = %+v, want %+v", chat.Prices, want)
	}
	if chat.ContextLength != 128000 || chat.MaxOutputTokens != 8192 {
		t.Fatalf("deepseek-chat limits = %d/%d", chat.ContextLength, chat.MaxOutputTokens)
	}
	if !chat.Reasoning {
		t.Fatal("deepseek-chat reasoning = false")
	}
	if chat.Temperature == nil || !*chat.Temperature {
		t.Fatal("deepseek-chat temperature = false, want true")
	}
	if !slices.Equal(chat.Effort, []string{"low", "medium", "high"}) {
		t.Fatalf("deepseek-chat effort = %v", chat.Effort)
	}

	free := devModelByID(t, openrouter.Models, "free/model")
	if !free.Prices.Known || !free.Prices.CacheReadKnown || free.Prices.CacheRead != 0 || free.Prices.CacheWriteKnown {
		t.Fatalf("free/model prices = %+v, want known free with known zero cache read and unknown cache write", free.Prices)
	}
	if free.Temperature != nil {
		t.Fatal("free/model omits temperature, want unknown")
	}

	glm := devModelByID(t, openrouter.Models, "z-ai/glm-4.6")
	if !glm.Reasoning || len(glm.Effort) != 0 {
		t.Fatalf("glm-4.6 reasoning = %v, effort = %v", glm.Reasoning, glm.Effort)
	}
	if glm.Temperature == nil || *glm.Temperature {
		t.Fatal("glm-4.6 temperature = false, want explicit false")
	}
	if glm.Prices.CacheReadKnown || glm.Prices.CacheWriteKnown {
		t.Fatalf("glm-4.6 cache prices = %+v, want unknown", glm.Prices)
	}

	noPrice := devModelByID(t, deepseek.Models, "no-price")
	if noPrice.Prices.Known {
		t.Fatalf("no-price prices = %+v, want unknown", noPrice.Prices)
	}
}

func TestDevSourceRefreshHonoursTTL(t *testing.T) {
	var hits atomic.Int32
	src := NewDevSource(devServer(t, &hits).URL)
	for range 2 {
		if err := src.Refresh(t.Context()); err != nil {
			t.Fatalf("Refresh: %v", err)
		}
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("hits = %d after two refreshes, want 1", got)
	}

	src.fetchedAt = time.Now().Add(-devTTL - time.Minute)
	if err := src.Refresh(t.Context()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("hits = %d after the TTL expired, want 2", got)
	}
}

func TestDevSourceRetryFloor(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)

	src := NewDevSource(srv.URL)
	if err := src.Refresh(t.Context()); err == nil {
		t.Fatal("Refresh accepted a 500")
	}
	if err := src.Refresh(t.Context()); err != nil {
		t.Fatalf("Refresh inside the retry floor: %v", err)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("hits = %d after two refreshes, want 1", got)
	}
	if !src.Empty() || len(src.Providers()) != 0 {
		t.Fatalf("failed snapshot served providers: %+v", src.Providers())
	}

	src.attemptedAt = time.Now().Add(-devRetry - time.Minute)
	if err := src.Refresh(t.Context()); err == nil {
		t.Fatal("Refresh did not retry after the floor")
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("hits = %d after the floor passed, want 2", got)
	}
}

func TestDevSourceKeepsOldSnapshotOnError(t *testing.T) {
	var hits atomic.Int32
	src := NewDevSource(devServer(t, &hits).URL)
	if err := src.Refresh(t.Context()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}

	dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	dead.Close()
	src.url = dead.URL
	src.fetchedAt = time.Now().Add(-devTTL - time.Minute)

	if err := src.Refresh(t.Context()); err == nil {
		t.Fatal("Refresh accepted a dead server")
	}
	providers := src.Providers()
	if len(providers) != 2 || providers[0].Name != "DeepSeek" || providers[1].Name != "OpenRouter" {
		t.Fatalf("providers = %+v, want the old snapshot kept", providers)
	}
}

// TestDevSourceZeroProviderSnapshotKeepsRetryFloor covers a successful fetch
// whose filter matched nothing: without the floor every page view would
// download the whole snapshot again.
func TestDevSourceZeroProviderSnapshotKeepsRetryFloor(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"groq":{"id":"groq","name":"Groq","npm":"@ai-sdk/groq","models":{}}}`))
	}))
	t.Cleanup(srv.Close)

	src := NewDevSource(srv.URL)
	for range 2 {
		if err := src.Refresh(t.Context()); err != nil {
			t.Fatalf("Refresh: %v", err)
		}
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("hits = %d after two refreshes of an empty snapshot, want 1", got)
	}
}
