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
	prices := storage.Prices{Prompt: 1e-6, Completion: 2e-6, CacheRead: 0.1e-6}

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
	fallback := costOf(u, storage.Prices{Prompt: 1e-6})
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
