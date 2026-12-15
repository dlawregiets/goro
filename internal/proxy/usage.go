package proxy

import (
	"encoding/json/v2"

	"github.com/dlawregiets/goro/internal/storage"
)

// usage is the token accounting of one request.
type usage struct {
	In         int
	Out        int
	CacheRead  int
	CacheWrite int
}

// usageFields covers the token fields reported by OpenAI, DeepSeek and
// OpenRouter.
type usageFields struct {
	PromptTokens         int `json:"prompt_tokens"`
	CompletionTokens     int `json:"completion_tokens"`
	PromptCacheHitTokens int `json:"prompt_cache_hit_tokens"`
	PromptTokensDetails  *struct {
		CachedTokens     int `json:"cached_tokens"`
		CacheWriteTokens int `json:"cache_write_tokens"`
	} `json:"prompt_tokens_details"`
	// OpenRouter reports cache reads here; Anthropic-style gateways report
	// cache writes here.
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	// Other OpenAI-compatible upstreams put cache reads at the top level.
	CachedTokens int `json:"cached_tokens"`
}

// usage converts the wire form to token counts, preferring the most specific
// cache-read field the upstream sent.
func (f usageFields) usage() usage {
	u := usage{In: f.PromptTokens, Out: f.CompletionTokens}
	switch {
	case f.PromptTokensDetails != nil && f.PromptTokensDetails.CachedTokens > 0:
		u.CacheRead = f.PromptTokensDetails.CachedTokens
	case f.PromptCacheHitTokens > 0:
		u.CacheRead = f.PromptCacheHitTokens
	case f.CacheReadInputTokens > 0:
		u.CacheRead = f.CacheReadInputTokens
	default:
		u.CacheRead = f.CachedTokens
	}
	if f.PromptTokensDetails != nil && f.PromptTokensDetails.CacheWriteTokens > 0 {
		u.CacheWrite = f.PromptTokensDetails.CacheWriteTokens
	} else {
		u.CacheWrite = f.CacheCreationInputTokens
	}
	return u
}

// usagePayload is the envelope of a non-streaming response body.
type usagePayload struct {
	Usage *usageFields `json:"usage"`
}

// extractUsage reads token counts from a response body or stream chunk.
func extractUsage(body []byte) (usage, bool) {
	var payload usagePayload
	if err := json.Unmarshal(body, &payload); err != nil || payload.Usage == nil {
		return usage{}, false
	}
	return payload.Usage.usage(), true
}

// costOf prices a request from a snapshot, returning nil when the pricing is
// unknown. A known all-zero price is a real $0, and a known zero cache price
// means cached tokens are free rather than billed at the prompt rate.
func costOf(u usage, p storage.Prices) *float64 {
	if !p.Known {
		return nil
	}
	cacheReadPrice := p.CacheRead
	if !p.CacheReadKnown {
		// The upstream published no cache-read price; the prompt price is the
		// stand-in for cached tokens.
		cacheReadPrice = p.Prompt
	}
	cacheWritePrice := p.CacheWrite
	if !p.CacheWriteKnown {
		// The same fallback for cache writes: charge them as fresh input rather
		// than pretending they were cheap cache reads.
		cacheWritePrice = p.Prompt
	}
	uncached := max(u.In-u.CacheRead-u.CacheWrite, 0)

	cost := float64(uncached)*p.Prompt +
		float64(u.CacheRead)*cacheReadPrice +
		float64(u.CacheWrite)*cacheWritePrice +
		float64(u.Out)*p.Completion
	return &cost
}
