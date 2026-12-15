package proxy

import (
	"encoding/json/v2"
	"testing"

	"github.com/dlawregiets/goro/internal/storage"
)

func TestExtractUsage(t *testing.T) {
	tests := map[string]struct {
		body  string
		want  usage
		found bool
	}{
		"openai": {
			body:  `{"usage":{"prompt_tokens":100,"completion_tokens":40,"prompt_tokens_details":{"cached_tokens":25}}}`,
			want:  usage{In: 100, Out: 40, CacheRead: 25},
			found: true,
		},
		"deepseek cache hit": {
			body:  `{"usage":{"prompt_tokens":100,"completion_tokens":40,"prompt_cache_hit_tokens":60,"prompt_cache_miss_tokens":40}}`,
			want:  usage{In: 100, Out: 40, CacheRead: 60},
			found: true,
		},
		"top-level cached tokens": {
			body:  `{"usage":{"prompt_tokens":100,"completion_tokens":40,"cached_tokens":25}}`,
			want:  usage{In: 100, Out: 40, CacheRead: 25},
			found: true,
		},
		"openai cache write": {
			body:  `{"usage":{"prompt_tokens":100,"completion_tokens":40,"prompt_tokens_details":{"cached_tokens":25,"cache_write_tokens":15}}}`,
			want:  usage{In: 100, Out: 40, CacheRead: 25, CacheWrite: 15},
			found: true,
		},
		"anthropic cache write": {
			body:  `{"usage":{"prompt_tokens":100,"completion_tokens":40,"cache_creation_input_tokens":30}}`,
			want:  usage{In: 100, Out: 40, CacheWrite: 30},
			found: true,
		},
		"openai without caching": {
			body:  `{"usage":{"prompt_tokens":10,"completion_tokens":2}}`,
			want:  usage{In: 10, Out: 2},
			found: true,
		},
		"no usage": {
			body:  `{"choices":[{"message":{"content":"hi"}}]}`,
			found: false,
		},
		"empty": {
			body:  ``,
			found: false,
		},
	}

	for name, tc := range tests {
		got, ok := extractUsage([]byte(tc.body))
		if ok != tc.found {
			t.Fatalf("%s: found = %v, want %v", name, ok, tc.found)
		}
		if ok && got != tc.want {
			t.Fatalf("%s: usage = %+v, want %+v", name, got, tc.want)
		}
	}
}

func TestCostOf(t *testing.T) {
	u := usage{In: 1000, Out: 500, CacheRead: 400}
	prices := storage.Prices{Prompt: 1e-6, Completion: 2e-6, CacheRead: 0.1e-6, Known: true, CacheReadKnown: true}

	got := costOf(u, prices)
	if got == nil {
		t.Fatal("costOf = nil, want a cost")
	}
	// 600 uncached prompt tokens * 1e-6 + 400 cached * 0.1e-6 + 500 * 2e-6
	want := 600*1e-6 + 400*0.1e-6 + 500*2e-6
	if diff := *got - want; diff > 1e-12 || diff < -1e-12 {
		t.Fatalf("costOf = %v, want %v", *got, want)
	}

	if got := costOf(u, storage.Prices{}); got != nil {
		t.Fatalf("costOf with unknown prices = %v, want nil", *got)
	}

	// Cache-read price unknown: cache tokens fall back to the prompt price.
	fallback := costOf(u, storage.Prices{Prompt: 1e-6, Known: true})
	if fallback == nil {
		t.Fatal("costOf with prompt-only prices = nil, want a cost")
	}
	wantFallback := 1000 * 1e-6
	if diff := *fallback - wantFallback; diff > 1e-12 || diff < -1e-12 {
		t.Fatalf("costOf = %v, want %v", *fallback, wantFallback)
	}
}

func TestExtractUsageStreamChunk(t *testing.T) {
	// The usage-only final chunk of a stream carries usage the same way.
	chunk := `{"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3}}`
	got, ok := extractUsage([]byte(chunk))
	if !ok {
		t.Fatal("extractUsage did not find usage in a final chunk")
	}
	if got != (usage{In: 7, Out: 3}) {
		t.Fatalf("usage = %+v", got)
	}
	_ = json.Marshal
}

// TestCostOfCacheWrite covers the write premium: cache writes bill at the
// cache-write price, and since writes sit inside the prompt total they must
// come out of the uncached count. With no published write price the prompt
// price is the stand-in.
func TestCostOfCacheWrite(t *testing.T) {
	u := usage{In: 1000, Out: 500, CacheRead: 400, CacheWrite: 200}
	prices := storage.Prices{Prompt: 1e-6, Completion: 2e-6, CacheRead: 0.1e-6, CacheWrite: 1.25e-6,
		Known: true, CacheReadKnown: true, CacheWriteKnown: true}

	got := costOf(u, prices)
	if got == nil {
		t.Fatal("costOf = nil, want a cost")
	}
	// 400 uncached * 1e-6 + 400 * 0.1e-6 + 200 * 1.25e-6 + 500 * 2e-6
	want := 400*1e-6 + 400*0.1e-6 + 200*1.25e-6 + 500*2e-6
	if diff := *got - want; diff > 1e-12 || diff < -1e-12 {
		t.Fatalf("costOf = %v, want %v", *got, want)
	}

	// Cache-write price unknown: writes fall back to the prompt price, never the
	// cheap cache-read price.
	fallback := costOf(u, storage.Prices{Prompt: 1e-6, Completion: 2e-6, CacheRead: 0.1e-6,
		Known: true, CacheReadKnown: true})
	if fallback == nil {
		t.Fatal("costOf with unknown write price = nil, want a cost")
	}
	wantFallback := 400*1e-6 + 400*0.1e-6 + 200*1e-6 + 500*2e-6
	if diff := *fallback - wantFallback; diff > 1e-12 || diff < -1e-12 {
		t.Fatalf("costOf fallback = %v, want %v", *fallback, wantFallback)
	}
}

func TestCostOfZeroVsUnknown(t *testing.T) {
	u := usage{In: 1000, CacheRead: 400}

	// The upstream published an explicit zero cache price: cached tokens are
	// free, not billed at the prompt price.
	freeCache := costOf(u, storage.Prices{Prompt: 1e-6, Known: true, CacheReadKnown: true})
	if freeCache == nil {
		t.Fatal("explicit free cache price: costOf = nil, want a cost")
	}
	if *freeCache != 600*1e-6 {
		t.Fatalf("explicit free cache priced as %v, want only the 600 uncached tokens", *freeCache)
	}

	// A fully known zero price is a real $0, not an unknown cost.
	allFree := costOf(usage{In: 10, Out: 5}, storage.Prices{Known: true})
	if allFree == nil || *allFree != 0 {
		t.Fatalf("known-free model cost = %v, want a real $0", allFree)
	}
}
