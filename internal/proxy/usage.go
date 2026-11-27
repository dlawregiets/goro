package proxy

import (
	"encoding/json/v2"

	"goro/internal/storage"
)

// usage is the token accounting of one request.
type usage struct {
	In        int
	Out       int
	CacheRead int
}

// usagePayload covers the field names used by OpenAI, DeepSeek and OpenRouter.
type usagePayload struct {
	Usage *struct {
		PromptTokens         int `json:"prompt_tokens"`
		CompletionTokens     int `json:"completion_tokens"`
		PromptCacheHitTokens int `json:"prompt_cache_hit_tokens"`
		PromptTokensDetails  *struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
		// OpenRouter reports cache reads here.
		CacheReadInputTokens int `json:"cache_read_input_tokens"`
	} `json:"usage"`
}

// extractUsage reads token counts from a response body or stream chunk.
func extractUsage(body []byte) (usage, bool) {
	var payload usagePayload
	if err := json.Unmarshal(body, &payload); err != nil || payload.Usage == nil {
		return usage{}, false
	}
	u := usage{In: payload.Usage.PromptTokens, Out: payload.Usage.CompletionTokens}
	switch {
	case payload.Usage.PromptTokensDetails != nil && payload.Usage.PromptTokensDetails.CachedTokens > 0:
		u.CacheRead = payload.Usage.PromptTokensDetails.CachedTokens
	case payload.Usage.PromptCacheHitTokens > 0:
		u.CacheRead = payload.Usage.PromptCacheHitTokens
	default:
		u.CacheRead = payload.Usage.CacheReadInputTokens
	}
	return u, true
}

// costOf prices a request from a snapshot, returning nil when the upstream
// reported no pricing.
func costOf(u usage, p storage.Prices) *float64 {
	if p == (storage.Prices{}) {
		return nil
	}
	cachePrice := p.CacheRead
	if cachePrice == 0 {
		cachePrice = p.Prompt
	}
	uncached := max(u.In-u.CacheRead, 0)

	cost := float64(uncached)*p.Prompt +
		float64(u.CacheRead)*cachePrice +
		float64(u.Out)*p.Completion
	return &cost
}
